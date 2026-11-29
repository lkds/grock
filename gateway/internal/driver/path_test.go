package driver

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveWithinRoot(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "work")
	if err := os.Mkdir(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()

	got, err := ResolveWithinRoot(root, inside)
	if err != nil {
		t.Fatalf("inside error = %v", err)
	}
	if got != inside {
		t.Errorf("got %q, want %q", got, inside)
	}
	if _, err := ResolveWithinRoot(root, outside); !errors.Is(err, ErrOutsideAllowedRoot) {
		t.Errorf("outside error = %v", err)
	}
	if _, err := ResolveWithinRoot(root, filepath.Join(root, "..", "escape")); !errors.Is(err, ErrOutsideAllowedRoot) {
		t.Errorf("escape error = %v", err)
	}
	if _, err := ResolveWithinRoot("", inside); err != nil {
		t.Errorf("empty root error = %v", err)
	}
	if _, err := ResolveWithinRoot(root, ""); err == nil {
		t.Error("empty path expected error")
	}
}

func TestResolveWithinRootSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, err := ResolveWithinRoot(root, link); !errors.Is(err, ErrOutsideAllowedRoot) {
		t.Errorf("symlink escape error = %v", err)
	}
}

func TestEnsureDir(t *testing.T) {
	dir := t.TempDir()
	if err := EnsureDir(dir); err != nil {
		t.Errorf("EnsureDir(%q) error = %v", dir, err)
	}
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(file); err == nil {
		t.Error("EnsureDir(file) expected error")
	}
}
