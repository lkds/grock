package driver

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ResolveWithinRoot turns p into an absolute path and verifies (after
// resolving symlinks where possible) that it stays inside root. An empty root
// disables the containment check.
func ResolveWithinRoot(root, p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("driver: empty path")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("driver: resolve path %q: %w", p, err)
	}
	real := abs
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		real = resolved
	}
	if root == "" {
		return real, nil
	}
	realRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("driver: resolve root %q: %w", root, err)
	}
	if resolved, err := filepath.EvalSymlinks(realRoot); err == nil {
		realRoot = resolved
	}
	if !isWithin(realRoot, real) {
		return "", fmt.Errorf("%w: %s is outside %s", ErrOutsideAllowedRoot, real, realRoot)
	}
	return real, nil
}

// IsWithinRoot reports whether p resolves inside root. An empty root permits
// everything.
func IsWithinRoot(root, p string) bool {
	_, err := ResolveWithinRoot(root, p)
	return err == nil
}

func isWithin(root, p string) bool {
	if p == root {
		return true
	}
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// EnsureDir verifies that p exists and is a directory.
func EnsureDir(p string) error {
	st, err := os.Stat(p)
	if err != nil {
		return fmt.Errorf("driver: stat %q: %w", p, err)
	}
	if !st.IsDir() {
		return fmt.Errorf("driver: %q is not a directory", p)
	}
	return nil
}
