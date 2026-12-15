package mirror

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

func TestCheckoutFetchedPreservesPinAndTrackingPolicy(t *testing.T) {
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
			branch := "archive-" + mode
			target := Options{RepoPath: opts.RepoPath, Branch: branch, Git: "git"}
			if err := run(ctx, opts.RepoPath, "git", "config", "branch.autoSetupMerge", mode); err != nil {
				t.Fatal(err)
			}
			if err := run(ctx, opts.RepoPath, "git", "update-ref", "refs/remotes/origin/"+branch, newer); err != nil {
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
	if err := checkoutFetched(ctx, Options{RepoPath: opts.RepoPath, Git: "git", Branch: "blocked"}, newer); err == nil {
		t.Fatal("checkout overwrote a dirty file")
	}
	pins, err := output(ctx, opts.RepoPath, "git", "for-each-ref", "--format=%(refname)", "refs/crawlkit-checkout-*")
	if err != nil || pins != "" {
		t.Fatalf("checkout refs after success and failure = %q, %v", pins, err)
	}
}
