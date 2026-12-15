package backup

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/openclaw/crawlkit/internal/pathjoin"
)

type backupEntry struct {
	path string
	info os.FileInfo
}

func storedLeaf(entry backupEntry) (string, error) {
	if name, ok := pathjoin.StoredEntryName(entry.path); ok {
		return name, nil
	}
	dir, leaf := filepath.Split(entry.path)
	names, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, name := range names {
		if name.Name() == leaf {
			return leaf, nil
		}
	}
	// On a folding filesystem an alias need not be present in the listing.
	// Without a native stored name, only a unique inode match resolves it.
	var found string
	for _, name := range names {
		info, err := name.Info()
		if err != nil {
			return "", err
		}
		if os.SameFile(info, entry.info) {
			if found != "" {
				return "", fmt.Errorf("ambiguous backup directory entry: %s", entry.path)
			}
			found = name.Name()
		}
	}
	if found == "" {
		return "", fmt.Errorf("backup directory entry disappeared: %s", entry.path)
	}
	return found, nil
}
