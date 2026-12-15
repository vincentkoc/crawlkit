//go:build !windows

package cache

import (
	"os"

	"github.com/openclaw/crawlkit/internal/pathjoin"
)

func makeStableDir(parent string) (string, error) {
	dir, err := os.MkdirTemp(parent, "crawlkit-stable-")
	if err != nil {
		return "", err
	}
	// MkdirTemp applies the process umask, including to the owner bits.
	stat := func() (os.FileInfo, error) { return os.Stat(dir) }
	chmod := func(mode os.FileMode) error { return os.Chmod(dir, mode) }
	if err := ensureStableMode(0o700, stat, chmod); err != nil {
		_ = os.Remove(dir)
		return "", err
	}
	resolved, err := pathjoin.AbsoluteDir(dir)
	if err != nil {
		_ = os.Remove(dir)
		return "", err
	}
	return resolved, nil
}
