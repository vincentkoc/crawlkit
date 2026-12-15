//go:build darwin || linux

package cache

import (
	"errors"
	"os"
	"path/filepath"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// Confirm absence using the leaf alone. ENAMETOOLONG on a full pathname
// can also describe a real sidecar reachable through a shorter prefix.
func absentLongSidecar(path string, lookupErr error) bool {
	if !errors.Is(lookupErr, unix.ENAMETOOLONG) {
		return false
	}
	dir, leaf := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	// A search descriptor does not require directory listing permission.
	fd, err := unix.Open(dir, directorySearchFlag|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err == unix.EINVAL || err == unix.ENOTSUP {
		fd, err = unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	}
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	var info unix.Stat_t
	err = unix.Fstatat(fd, leaf, &info, unix.AT_SYMLINK_NOFOLLOW)
	if err != unix.ENAMETOOLONG {
		return errors.Is(err, os.ErrNotExist)
	}
	// A shorter Unicode spelling may still name a live WAL on a
	// normalization-insensitive filesystem. Preserve the lookup error.
	for i := range len(leaf) {
		if leaf[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}
