package mirror

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// Older Git releases cannot inherit the tracking configuration from the pin.
// Save local values before applying Git's probed settings. A refused checkout
// restores them without overwriting edits made in the meantime.
func checkoutLegacy(ctx context.Context, opts Options, id string, tracking []string) (err error) {
	type edit struct {
		key, value string
		prior      []string
	}
	var edits []edit
	attempted := false
	values := func(ctx context.Context, key string) ([]string, error) {
		raw, err := output(ctx, opts.RepoPath, opts.Git, "config", "--local", "--null", "--get-all", key)
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00"), nil
	}
	write := func(ctx context.Context, args ...string) error {
		return run(ctx, opts.RepoPath, opts.Git, append([]string{"config", "--local"}, args...)...)
	}
	defer func() {
		if err == nil || len(edits) == 0 {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		// A post-checkout hook may fail after Git has switched branches. Keep
		// the new tracking settings if the requested checkout is visible.
		if attempted {
			ref := "refs/heads/" + opts.Branch
			head, headErr := output(cleanup, opts.RepoPath, opts.Git, "symbolic-ref", "--quiet", "HEAD")
			if headErr == nil && strings.TrimSuffix(head, "\n") == ref {
				if current, lookupErr := exactRef(cleanup, opts, ref); lookupErr == nil && current == id {
					return
				}
			}
		}
		for _, change := range slices.Backward(edits) {
			current, readErr := values(cleanup, change.key)
			if readErr != nil {
				err = errors.Join(err, readErr)
				continue
			}
			if !slices.Equal(current, []string{change.value}) {
				continue
			}
			if len(change.prior) == 0 {
				err = errors.Join(err, write(cleanup, "--unset-all", change.key))
			} else {
				restoreErr := write(cleanup, "--replace-all", change.key, change.prior[0])
				for _, previous := range change.prior[1:] {
					if restoreErr != nil {
						break
					}
					restoreErr = write(cleanup, "--add", change.key, previous)
				}
				err = errors.Join(err, restoreErr)
			}
		}
	}()
	for _, setting := range tracking {
		field, value, _ := strings.Cut(setting, "=")
		key := "branch." + opts.Branch + "." + field
		prior, err := values(ctx, key)
		if err != nil {
			return err
		}
		if !slices.Equal(prior, []string{value}) {
			edits = append(edits, edit{key, value, prior})
			if err := write(ctx, "--replace-all", key, value); err != nil {
				return err
			}
		}
	}
	attempted = true
	return run(ctx, opts.RepoPath, opts.Git, "checkout", "--no-track", "-B", opts.Branch, id)
}

func supportsTrackingInheritance(ctx context.Context, opts Options) (bool, error) {
	version, err := output(ctx, opts.RepoPath, opts.Git, "version")
	if err != nil {
		return false, err
	}
	var major, minor int
	if _, err := fmt.Sscanf(version, "git version %d.%d", &major, &minor); err != nil {
		return false, fmt.Errorf("read Git version: %w", err)
	}
	return major > 2 || (major == 2 && minor >= 35), nil
}
