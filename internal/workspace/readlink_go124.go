//go:build !go1.25

package workspace

import (
	"os"
	"path/filepath"
)

// Readlink returns the target of the symlink name inside root. os.Root gained a
// Readlink method only in Go 1.25. Here os.Root first proves that the parent
// directory is inside, and only link text (never file content) is read by path.
func Readlink(root *os.Root, name string) (string, error) {
	if _, err := root.Stat(filepath.Dir(name)); err != nil {
		return "", err
	}
	return os.Readlink(filepath.Join(root.Name(), name))
}
