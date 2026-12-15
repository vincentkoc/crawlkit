package mirror

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/openclaw/crawlkit/internal/pathjoin"
)

// Git decides upstreams from ordered fetch refspecs and branch.autoSetupMerge.
// Ask it in a disposable repository, so the real checkout can select the
// verified commit even if the remote-tracking ref moves during checkout.
func checkoutTracking(ctx context.Context, opts Options, ref, id string) ([]string, error) {
	settings, err := output(ctx, opts.RepoPath, opts.Git, "config", "--null", "--get-regexp",
		"^(remote\\..+\\.fetch|branch\\.autosetup(merge|rebase))$")
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) {
		return nil, fmt.Errorf("read Git tracking configuration: %w", err)
	}
	var config []string
	for entry := range strings.SplitSeq(settings, "\x00") {
		if key, value, ok := strings.Cut(entry, "\n"); ok && key != "" {
			config = append(config, "-c", key+"="+value)
		}
	}
	formats, err := output(ctx, opts.RepoPath, opts.Git, "rev-parse", "--show-object-format", "--show-ref-format")
	if err != nil {
		return nil, err
	}
	rawObjects, err := output(ctx, opts.RepoPath, opts.Git, "rev-parse", "--git-path", "objects")
	if err != nil {
		return nil, err
	}
	objects, err := absoluteDirectory(opts.RepoPath, strings.TrimSuffix(rawObjects, "\n"))
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "crawlkit-tracking-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	dir, err = absoluteDirectory("", dir)
	if err != nil {
		return nil, err
	}
	probe := func(useObjects bool, args ...string) (string, error) {
		cmd := gitCommand(ctx, opts.RepoPath, opts.Git, append([]string{"-C", dir}, args...)...)
		cmd.Env = slices.DeleteFunc(cmd.Env, func(entry string) bool {
			name, _, _ := strings.Cut(entry, "=")
			return name == "GIT_CONFIG" || strings.HasPrefix(name, "GIT_CONFIG_")
		})
		cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		if useObjects {
			cmd.Env = append(cmd.Env, "GIT_OBJECT_DIRECTORY="+objects)
		}
		out, err := gitOutput(cmd)
		if err != nil {
			return "", fmt.Errorf("resolve archive branch tracking: %w: %s", err, strings.TrimSpace(out))
		}
		return out, nil
	}
	initArgs := []string{"init", "--bare", "--template="}
	for _, format := range strings.Fields(formats) {
		switch format {
		case "sha1", "sha256":
			initArgs = append(initArgs, "--object-format="+format)
		case "files", "reftable":
			initArgs = append(initArgs, "--ref-format="+format)
		}
	}
	if _, err := probe(false, initArgs...); err != nil {
		return nil, err
	}
	if _, err := probe(true, "update-ref", ref, id); err != nil {
		return nil, err
	}
	if _, err := probe(true, append(config, "branch", "--", opts.Branch, ref)...); err != nil {
		return nil, err
	}
	// Read only the configuration written by the simulated branch creation.
	// If Git elected to leave tracking alone, checkout must preserve any
	// existing upstream configuration on the destination.
	raw, err := probe(false, "config", "--local", "--null", "--list")
	if err != nil {
		return nil, err
	}
	var tracking []string
	key := "branch." + opts.Branch + "."
	for entry := range strings.SplitSeq(raw, "\x00") {
		name, value, ok := strings.Cut(entry, "\n")
		if ok && (name == key+"remote" || name == key+"merge" || name == key+"rebase") {
			tracking = append(tracking, name[len(key):]+"="+value)
		}
	}
	return tracking, nil
}

// Git reports paths relative to its invocation directory. Preserve the
// filesystem's selection when a symlink precedes a parent component.
func absoluteDirectory(base, path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	if base != "" {
		path = base + string(filepath.Separator) + path
	}
	physical, err := pathjoin.ResolveDir(path)
	if err != nil {
		return "", err
	}
	return filepath.Abs(physical)
}

func checkoutFetched(ctx context.Context, opts Options, id string) (err error) {
	ref := "refs/remotes/origin/" + opts.Branch
	tracking, err := checkoutTracking(ctx, opts, ref, id)
	if err != nil {
		return err
	}
	// Verify the source and create the pin in a single transaction. Release
	// the transaction before checkout needs to update the local branch.
	input := "verify " + ref + "\x00" + id + "\x00"
	args := []string{"checkout", "--no-track", "-B", opts.Branch, id}
	legacy := false
	if len(tracking) > 0 {
		inherit, err := supportsTrackingInheritance(ctx, opts)
		if err != nil {
			return err
		}
		legacy = !inherit
	}
	if len(tracking) > 0 && !legacy {
		name := "crawlkit-checkout-" + rand.Text()
		pin := "refs/heads/" + name
		input += "create " + pin + "\x00" + id + "\x00"
		args = []string{"-c", "core.warnAmbiguousRefs=false"}
		for _, setting := range tracking {
			args = append(args, "-c", "branch."+name+"."+setting)
		}
		args = append(args, "checkout", "--track=inherit", "-B", opts.Branch, pin)
		// A committed reference-transaction hook can still be running when
		// cancellation reaches Git. Check for our exact pin even on errors.
		defer func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			current, lookupErr := exactRef(cleanup, opts, pin)
			if lookupErr != nil {
				err = errors.Join(err, lookupErr)
			} else if current == id {
				if releaseErr := run(cleanup, opts.RepoPath, opts.Git, "update-ref", "--no-deref", "-d", pin, id); releaseErr != nil {
					err = errors.Join(err, fmt.Errorf("release checkout ref: %w", releaseErr))
				}
			}
		}()
	}
	cmd := gitCommand(ctx, opts.RepoPath, opts.Git, "update-ref", "--stdin", "-z")
	cmd.Stdin = strings.NewReader(input)
	var diagnostic bytes.Buffer
	cmd.Stderr = &diagnostic
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("verify archive checkout: %w: %s", err, redactGitURLs(strings.TrimSpace(diagnostic.String())))
	}
	if legacy {
		return checkoutLegacy(ctx, opts, id, tracking)
	}
	return run(ctx, opts.RepoPath, opts.Git, args...)
}
