package cache

import "golang.org/x/sys/unix"

// Darwin defines O_SEARCH as O_EXEC | O_DIRECTORY in <sys/fcntl.h>.
const directorySearchFlag = 0x40000000

func exceedsLocalNameLimit(fd int, leaf string) bool {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return false
	}
	switch unix.ByteSliceToString(fs.Fstypename[:]) {
	case "apfs", "hfs":
		// _PC_NAME_MAX from Darwin's sys/unistd.h.
		limit, err := unix.Fpathconf(fd, 4)
		return err == nil && limit > 0 && len(leaf) > limit && unshortenableASCII(leaf)
	default:
		return false
	}
}
