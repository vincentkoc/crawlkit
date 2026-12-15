package mirror

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeTestCommit(t *testing.T, ctx context.Context, opts Options, name, contents, message string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(opts.RepoPath, name), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	if committed, err := Commit(ctx, opts, message); err != nil || !committed {
		t.Fatalf("commit %q = %v, %v", message, committed, err)
	}
}

func TestPullCurrentExplicitRemotePreservesLocalHistory(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	if err := run(ctx, "", "git", "init", "--bare", remote); err != nil {
		t.Fatal(err)
	}
	seed := Options{RepoPath: filepath.Join(root, "seed"), Remote: remote, Branch: "main"}
	if err := EnsureRepo(ctx, seed); err != nil {
		t.Fatal(err)
	}
	writeTestCommit(t, ctx, seed, "base", "base", "base")
	if err := Push(ctx, seed); err != nil {
		t.Fatal(err)
	}
	opts := Options{RepoPath: filepath.Join(root, "local"), Remote: remote, Branch: "main"}
	if err := PullCurrent(ctx, opts); err != nil {
		t.Fatal(err)
	}
	writeTestCommit(t, ctx, seed, "remote", "new remote", "new remote")
	if err := Push(ctx, seed); err != nil {
		t.Fatal(err)
	}
	if err := PullCurrent(ctx, opts); err != nil {
		t.Fatalf("fast-forward: %v", err)
	}
	if _, err := os.Stat(filepath.Join(opts.RepoPath, "remote")); err != nil {
		t.Fatal("remote update not pulled")
	}
	writeTestCommit(t, ctx, opts, "local", "unpublished", "unpublished")
	before, err := output(ctx, opts.RepoPath, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := PullCurrent(ctx, opts); err != nil {
		t.Fatalf("ahead pull: %v", err)
	}
	after, err := output(ctx, opts.RepoPath, "git", "rev-parse", "HEAD")
	if err != nil || after != before {
		t.Fatalf("ahead HEAD changed: %q -> %q, %v", before, after, err)
	}
	writeTestCommit(t, ctx, seed, "diverged", "divergent remote", "divergent remote")
	if err := Push(ctx, seed); err != nil {
		t.Fatal(err)
	}
	if err := PullCurrent(ctx, opts); err == nil {
		t.Fatal("divergent pull should fail")
	}
	after, err = output(ctx, opts.RepoPath, "git", "rev-parse", "HEAD")
	if err != nil || after != before {
		t.Fatalf("divergent HEAD changed: %q -> %q, %v", before, after, err)
	}
	data, err := os.ReadFile(filepath.Join(opts.RepoPath, "local"))
	if err != nil || strings.TrimSpace(string(data)) != "unpublished" {
		t.Fatalf("local work lost: %q, %v", data, err)
	}
}

func TestPullUsesOnlyTheExactRemoteTrackingRef(t *testing.T) {
	ctx := t.Context()
	for _, present := range []bool{false, true} {
		t.Run(fmt.Sprintf("present=%t", present), func(t *testing.T) {
			dir := t.TempDir()
			remote := filepath.Join(dir, "origin.git")
			if err := run(ctx, "", "git", "init", "--bare", remote); err != nil {
				t.Fatal(err)
			}
			opts := Options{RepoPath: filepath.Join(dir, "archive"), Remote: remote, Branch: "main"}
			if err := EnsureRepo(ctx, opts); err != nil {
				t.Fatal(err)
			}
			writeTestCommit(t, ctx, opts, "item", "old", "old")
			if err := run(ctx, opts.RepoPath, "git", "tag", "refs/remotes/origin/saved"); err != nil {
				t.Fatal(err)
			}
			writeTestCommit(t, ctx, opts, "item", "fetched", "fetched")
			fetched, err := ResolveCommit(ctx, opts, "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			if present {
				if err := run(ctx, opts.RepoPath, "git", "push", "origin", "HEAD:refs/heads/saved"); err != nil {
					t.Fatal(err)
				}
			}
			writeTestCommit(t, ctx, opts, "item", "local", "local")
			want, err := ResolveCommit(ctx, opts, "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			opts.Branch = "saved"
			if err := Pull(ctx, opts); err != nil {
				t.Fatal(err)
			}
			if present {
				want = fetched
				merge, err := output(ctx, opts.RepoPath, "git", "config", "--get", "branch.saved.merge")
				if err != nil || strings.TrimSpace(merge) != "refs/heads/saved" {
					t.Fatalf("upstream merge = %q, %v", merge, err)
				}
			}
			got, err := ResolveCommit(ctx, opts, "HEAD")
			if err != nil || got != want {
				t.Fatalf("checked out %q, %v; want %q", got, err, want)
			}
		})
	}
}

func requireTrackingMode(t *testing.T, mode string) {
	t.Helper()
	if mode == "simple" || mode == "inherit" {
		// These policies appeared after basic automatic tracking.
		repo := t.TempDir()
		if err := run(t.Context(), repo, "git", "init", "--bare"); err != nil {
			t.Fatal(err)
		}
		out, err := output(t.Context(), repo, "git", "-c", "branch.autoSetupMerge="+mode, "branch", "--list")
		if err != nil && strings.Contains(out, "bad boolean config value") {
			t.Skipf("installed Git does not support branch.autoSetupMerge=%s", mode)
		}
		if err != nil {
			t.Fatalf("read native tracking policy: %v: %s", err, out)
		}
	}
}

func TestCheckoutFetchedVerifiesCommitAndPreservesTrackingPolicy(t *testing.T) {
	ctx := t.Context()
	opts := Options{RepoPath: t.TempDir(), Branch: "main"}
	if err := EnsureRepo(ctx, opts); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, opts.RepoPath, "git", "remote", "add", "origin", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	writeTestCommit(t, ctx, opts, "data", "captured", "captured")
	pinned, err := ResolveCommit(ctx, opts, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeTestCommit(t, ctx, opts, "data", "newer", "newer")
	newer, err := ResolveCommit(ctx, opts, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"true", "false", "simple", "inherit"} {
		t.Run(mode, func(t *testing.T) {
			requireTrackingMode(t, mode)
			branch := "archive-" + mode
			target := Options{RepoPath: opts.RepoPath, Branch: branch, Git: "git"}
			if err := run(ctx, opts.RepoPath, "git", "config", "branch.autoSetupMerge", mode); err != nil {
				t.Fatal(err)
			}
			if err := run(ctx, opts.RepoPath, "git", "update-ref", "refs/remotes/origin/"+branch, newer); err != nil {
				t.Fatal(err)
			}
			if err := checkoutFetched(ctx, target, pinned); err == nil {
				t.Fatal("accepted a remote ref that moved since fetch")
			}
			if err := run(ctx, opts.RepoPath, "git", "update-ref", "refs/remotes/origin/"+branch, pinned, newer); err != nil {
				t.Fatal(err)
			}
			if err := checkoutFetched(ctx, target, pinned); err != nil {
				t.Fatal(err)
			}
			got, err := ResolveCommit(ctx, opts, "HEAD")
			if err != nil || got != pinned {
				t.Fatalf("checkout = %q, %v; want captured %q", got, err, pinned)
			}
			upstream, err := output(ctx, opts.RepoPath, "git", "for-each-ref", "--format=%(upstream)", "refs/heads/"+branch)
			want := ""
			if mode == "simple" || mode == "true" {
				want = "refs/remotes/origin/" + branch
			}
			if err != nil || strings.TrimSpace(upstream) != want {
				t.Fatalf("upstream = %q, %v; want %q", upstream, err, want)
			}
		})
	}
	if err := os.WriteFile(filepath.Join(opts.RepoPath, "data"), []byte("dirty"), 0o600); err != nil {
		t.Fatal(err)
	}
	const blocked = "refs/remotes/origin/blocked"
	if err := run(ctx, opts.RepoPath, "git", "update-ref", blocked, newer); err != nil {
		t.Fatal(err)
	}
	if err := checkoutFetched(ctx, Options{RepoPath: opts.RepoPath, Git: "git", Branch: "blocked"}, newer); err == nil {
		t.Fatal("checkout overwrote a dirty file")
	}
	if err := run(ctx, opts.RepoPath, "git", "update-ref", "-d", blocked, newer); err != nil {
		t.Fatalf("failed checkout did not release the remote ref: %v", err)
	}
}

func TestCheckoutFetchedTracksRenamedFetchSource(t *testing.T) {
	ctx := t.Context()
	opts := Options{RepoPath: t.TempDir(), Git: "git", Branch: "main"}
	if err := EnsureRepo(ctx, opts); err != nil {
		t.Fatal(err)
	}
	writeTestCommit(t, ctx, opts, "data", "one", "seed")
	id, err := ResolveCommit(ctx, opts, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, opts.RepoPath, "git", "remote", "add", "origin", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ mode, pattern, branch, want string }{
		{"true", "+refs/heads/main:refs/remotes/origin/archive", "archive", "refs/heads/main"},
		{"simple", "+refs/heads/main:refs/remotes/origin/short", "short", ""},
		{"true", "+refs/heads/source/*:refs/remotes/origin/copy-*", "copy-news", "refs/heads/source/news"},
	} {
		t.Run(tc.branch, func(t *testing.T) {
			requireTrackingMode(t, tc.mode)
			target := opts
			target.Branch = tc.branch
			for _, args := range [][]string{
				{"config", "--replace-all", "remote.origin.fetch", tc.pattern},
				{"config", "branch.autoSetupMerge", tc.mode},
				{"update-ref", "refs/remotes/origin/" + tc.branch, id},
			} {
				if err := run(ctx, opts.RepoPath, "git", args...); err != nil {
					t.Fatal(err)
				}
			}
			if err := checkoutFetched(ctx, target, id); err != nil {
				t.Fatal(err)
			}
			got, err := output(ctx, opts.RepoPath, "git", "config", "--default=", "--get", "branch."+tc.branch+".merge")
			if err != nil || strings.TrimSpace(got) != tc.want {
				t.Fatalf("upstream source = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestCanceledCheckoutReleasesCommittedPin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX reference-transaction hook")
	}
	opts := Options{RepoPath: t.TempDir(), Git: "git", Branch: "archive"}
	if err := EnsureRepo(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	if supported, err := supportsTrackingInheritance(t.Context(), opts); err != nil {
		t.Fatal(err)
	} else if !supported {
		t.Skip("this Git uses checkout without a temporary branch")
	}
	writeTestCommit(t, t.Context(), opts, "item", "fetched", "fetched")
	id, err := ResolveCommit(t.Context(), opts, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"remote", "add", "origin", t.TempDir()},
		{"update-ref", "refs/remotes/origin/archive", id},
	} {
		if err := run(t.Context(), opts.RepoPath, opts.Git, args...); err != nil {
			t.Fatal(err)
		}
	}
	hooks := t.TempDir()
	if err := run(t.Context(), opts.RepoPath, opts.Git, "config", "core.hooksPath", hooks); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHECKOUT_FIXTURE", hooks)
	hook := `#!/bin/sh
if test "$1" = committed && grep -q 'refs/heads/crawlkit-checkout-' && test ! -f "$CHECKOUT_FIXTURE/release"; then
	touch "$CHECKOUT_FIXTURE/ready"
	while test ! -f "$CHECKOUT_FIXTURE/release"; do sleep .05; done
fi
`
	if err := os.WriteFile(filepath.Join(hooks, "reference-transaction"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- checkoutFetched(ctx, opts, id) }()
	release := func() { _ = os.WriteFile(filepath.Join(hooks, "release"), nil, 0o600) }
	defer release()
	for {
		if _, err := os.Stat(filepath.Join(hooks, "ready")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("checkout returned before the pin hook: %v", err)
		case <-ctx.Done():
			t.Fatal("checkout did not enter the committed pin hook")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	release()
	if err := <-done; err == nil {
		t.Fatal("checkout ignored cancellation")
	}
	refs, err := output(t.Context(), opts.RepoPath, opts.Git, "for-each-ref", "--format=%(refname)", "refs/heads/crawlkit-checkout-*")
	if err != nil || refs != "" {
		t.Fatalf("temporary refs after cancellation = %q, %v", refs, err)
	}
}

func TestPullWithLongReftableBranch(t *testing.T) {
	ctx := t.Context()
	opts := Options{RepoPath: t.TempDir(), Git: "git", Branch: strings.Repeat("a", 260)}
	out, err := output(ctx, opts.RepoPath, opts.Git, "init", "--ref-format=reftable", "-b", "seed")
	if err != nil {
		if strings.Contains(out, "unknown option") || strings.Contains(out, "unknown ref storage format") {
			t.Skip("installed Git does not support reftable")
		}
		t.Fatalf("init reftable: %v: %s", err, out)
	}
	writeTestCommit(t, ctx, opts, "item", "fetched", "fetched")
	id, err := ResolveCommit(ctx, opts, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeTestCommit(t, ctx, opts, "item", "later", "later")
	opts.Remote = opts.RepoPath
	ref := "refs/remotes/origin/" + opts.Branch
	for _, args := range [][]string{
		{"branch", "source", id},
		{"remote", "add", "origin", opts.Remote},
		{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/source:" + ref},
		{"tag", ref},
	} {
		if err := run(ctx, opts.RepoPath, opts.Git, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := Pull(ctx, opts); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveCommit(ctx, opts, "HEAD")
	if err != nil || got != id {
		t.Fatalf("checked out %q, %v; want %q", got, err, id)
	}
	merge, err := output(ctx, opts.RepoPath, opts.Git, "config", "--get", "branch."+opts.Branch+".merge")
	if err != nil || strings.TrimSpace(merge) != "refs/heads/source" {
		t.Fatalf("upstream merge = %q, %v", merge, err)
	}
}

func TestCheckoutFetchedMatchesNativeTrackingConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		specs      []string
		second     bool
	}{
		{"simple-renamed", "simple", []string{"+refs/heads/main:refs/remotes/origin/archive"}, false},
		{"always-renamed", "always", []string{"+refs/heads/main:refs/remotes/origin/archive"}, false},
		{"native-inherit", "inherit", []string{"+refs/heads/*:refs/remotes/origin/*"}, false},
		{"exclude-source", "true", []string{"+refs/heads/*:refs/remotes/origin/*", "^refs/heads/archive"}, false},
		{"exclude-pattern", "true", []string{"+refs/heads/*:refs/remotes/origin/*", "^refs/heads/ar*"}, false},
		{"two-sources", "true", []string{"+refs/heads/first:refs/remotes/origin/archive", "+refs/heads/second:refs/remotes/origin/archive"}, false},
		{"two-remotes", "true", []string{"+refs/heads/*:refs/remotes/origin/*"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireTrackingMode(t, tc.mode)
			type result struct {
				ok       bool
				upstream string
			}
			exercise := func(native bool) result {
				t.Helper()
				ctx := t.Context()
				opts := Options{RepoPath: t.TempDir(), Git: "git", Branch: "seed"}
				if err := EnsureRepo(ctx, opts); err != nil {
					t.Fatal(err)
				}
				writeTestCommit(t, ctx, opts, "data", "one", "seed")
				id, err := ResolveCommit(ctx, opts, "HEAD")
				if err != nil {
					t.Fatal(err)
				}
				git := func(args ...string) {
					t.Helper()
					if err := run(ctx, opts.RepoPath, opts.Git, args...); err != nil {
						t.Fatal(err)
					}
				}
				opts.Branch = "archive"
				git("branch", "archive", id)
				git("config", "branch.archive.remote", "prior")
				git("config", "branch.archive.merge", "refs/heads/prior")
				git("config", "branch.autoSetupMerge", tc.mode)
				git("config", "branch.autoSetupRebase", "remote")
				git("config", "remote.origin.url", ".")
				for _, spec := range tc.specs {
					git("config", "--add", "remote.origin.fetch", spec)
				}
				if tc.second {
					git("config", "remote.other.url", ".")
					git("config", "remote.other.fetch", "+refs/heads/*:refs/remotes/origin/*")
				}
				const ref = "refs/remotes/origin/archive"
				git("update-ref", ref, id)
				if native {
					err = run(ctx, opts.RepoPath, opts.Git, "checkout", "-B", opts.Branch, ref)
				} else {
					err = checkoutFetched(ctx, opts, id)
				}
				config, readErr := output(ctx, opts.RepoPath, opts.Git, "config", "--null", "--get-regexp", "^branch\\.archive\\.")
				if readErr != nil {
					t.Fatal(readErr)
				}
				return result{err == nil, config}
			}
			if want, got := exercise(true), exercise(false); got != want {
				t.Fatalf("tracking result = %+v; native Git produced %+v", got, want)
			}
		})
	}
}

func TestPullWithRelativeTemporaryDirectory(t *testing.T) {
	base := t.TempDir()
	opts := Options{RepoPath: filepath.Join(base, "mirror"), Git: "git", Branch: "source"}
	if err := EnsureRepo(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	writeTestCommit(t, t.Context(), opts, "data", "one", "seed")
	opts.Remote = opts.RepoPath
	opts.Branch = "archive"
	t.Chdir(base)
	if err := os.Mkdir("tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, "tmp")
	}
	for _, args := range [][]string{
		{"remote", "add", "origin", opts.Remote},
		{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/source:refs/remotes/origin/archive"},
	} {
		if err := run(t.Context(), opts.RepoPath, opts.Git, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := Pull(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyCheckoutRestoresTrackingAfterRefusal(t *testing.T) {
	ctx := t.Context()
	opts := Options{RepoPath: t.TempDir(), Git: "git", Branch: "seed"}
	if err := EnsureRepo(ctx, opts); err != nil {
		t.Fatal(err)
	}
	writeTestCommit(t, ctx, opts, "item", "old", "old")
	id, err := ResolveCommit(ctx, opts, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeTestCommit(t, ctx, opts, "item", "later", "later")
	opts.Branch = "archive"
	for _, args := range [][]string{
		{"branch", opts.Branch},
		{"config", "branch.archive.remote", "other"},
		{"config", "--add", "branch.archive.merge", "refs/heads/one"},
		{"config", "--add", "branch.archive.merge", "refs/heads/two"},
	} {
		if err := run(ctx, opts.RepoPath, opts.Git, args...); err != nil {
			t.Fatal(err)
		}
	}
	settings := []string{"remote=origin", "merge=refs/heads/main", "rebase=true"}
	if err := os.WriteFile(filepath.Join(opts.RepoPath, "item"), []byte("dirty"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkoutLegacy(ctx, opts, id, settings); err == nil {
		t.Fatal("checkout accepted a conflicting dirty path")
	}
	got, err := output(ctx, opts.RepoPath, opts.Git, "config", "--local", "--null", "--get-regexp", "^branch\\.archive\\.")
	want := "branch.archive.remote\nother\x00branch.archive.merge\nrefs/heads/one\x00branch.archive.merge\nrefs/heads/two\x00"
	if err != nil || got != want {
		t.Fatalf("after refusal branch config = %q, %v; want %q", got, err, want)
	}
	if err := run(ctx, opts.RepoPath, opts.Git, "checkout", "--", "item"); err != nil {
		t.Fatal(err)
	}
	if err := checkoutLegacy(ctx, opts, id, settings); err != nil {
		t.Fatal(err)
	}
	got, err = ResolveCommit(ctx, opts, "HEAD")
	if err != nil || got != id {
		t.Fatalf("retried checkout = %q, %v; want %q", got, err, id)
	}
	t.Run("post-checkout failure", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("uses a POSIX hook")
		}
		hooks := t.TempDir()
		for _, args := range [][]string{
			{"checkout", "seed"},
			{"config", "branch.archive.remote", "prior"},
			{"config", "core.hooksPath", hooks},
		} {
			if err := run(ctx, opts.RepoPath, opts.Git, args...); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(hooks, "post-checkout"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := checkoutLegacy(ctx, opts, id, settings); err == nil {
			t.Fatal("post-checkout hook failure was lost")
		}
		value, err := output(ctx, opts.RepoPath, opts.Git, "config", "--get", "branch.archive.remote")
		if err != nil || strings.TrimSpace(value) != "origin" {
			t.Fatalf("installed branch tracking = %q, %v", value, err)
		}
	})
}
