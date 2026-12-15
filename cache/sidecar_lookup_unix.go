//go:build darwin || linux

package cache

import (
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// fstatat resolves just the leaf. A search descriptor does not require
// directory-list permission. Older kernels may support only the read open.
func inspectSidecarEntry(dir, leaf string) (bool, error) {
	fd, err := unix.Open(dir, directorySearchFlag|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err == unix.EINVAL || err == unix.ENOTSUP {
		fd, err = unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	}
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)
	var info unix.Stat_t
	err = unix.Fstatat(fd, leaf, &info, unix.AT_SYMLINK_NOFOLLOW)
	if err == unix.ENAMETOOLONG {
		// A shorter Unicode spelling may still name a live WAL on a
		// normalization-insensitive filesystem. Preserve the lookup error.
		for i := range len(leaf) {
			if leaf[i] >= utf8.RuneSelf {
				return false, err
			}
		}
	}
	return true, err
}
