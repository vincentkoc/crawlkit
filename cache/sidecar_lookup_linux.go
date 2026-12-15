package cache

import "golang.org/x/sys/unix"

const directorySearchFlag = unix.O_PATH

func exceedsLocalNameLimit(fd int, leaf string) bool {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return false
	}
	switch uint32(fs.Type) {
	case unix.EXT4_SUPER_MAGIC, unix.TMPFS_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.F2FS_SUPER_MAGIC:
		return fs.Namelen > 0 && int64(len(leaf)) > int64(fs.Namelen) && unshortenableASCII(leaf)
	default:
		return false
	}
}
