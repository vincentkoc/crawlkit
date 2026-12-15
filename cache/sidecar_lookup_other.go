//go:build !darwin && !linux

package cache

import (
	"errors"
	"os"
)

func missingSidecarEntry(dir, leaf string) bool {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer root.Close()
	_, err = root.Lstat(leaf)
	return errors.Is(err, os.ErrNotExist)
}
