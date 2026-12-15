//go:build !windows

package cache

import "os"

func makeStableDir(parent string) (string, error) {
	dir, err := os.MkdirTemp(parent, "crawlkit-stable-")
	if err != nil {
		return "", err
	}
	// MkdirTemp applies the process umask, including to the owner bits.
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.Remove(dir)
		return "", err
	}
	return dir, nil
}
