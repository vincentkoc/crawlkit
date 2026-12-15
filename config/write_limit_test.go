//go:build unix

package config

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestWriteTOMLPreservesConfigWhenWriteRefused(t *testing.T) {
	const run = "-test.run=^TestWriteTOMLPreservesConfigWhenWriteRefused$"
	if len(os.Args) == 4 && os.Args[1] == run && os.Args[2] == "--" {
		path := os.Args[3]
		// Restrict only the child so setup and other tests can still write.
		var limit unix.Rlimit
		if err := unix.Getrlimit(unix.RLIMIT_FSIZE, &limit); err != nil {
			t.Fatal(err)
		}
		limit.Cur = 0
		signal.Ignore(unix.SIGXFSZ)
		if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &limit); err != nil {
			t.Fatal(err)
		}
		if err := WriteTOML(path, map[string]bool{"enabled": false}, 0o600); !errors.Is(err, unix.EFBIG) {
			t.Fatalf("write error = %v, want EFBIG", err)
		}
		return
	}

	path := filepath.Join(t.TempDir(), "settings.toml")
	const original = "enabled = true\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], run, "--", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("limited writer: %v\n%s", err, out)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != original {
		t.Fatalf("config after refused write = %q, %v", data, err)
	}
}
