//go:build go1.25

package workspace

import "os"

// Readlink returns the target of the symlink name inside root.
func Readlink(root *os.Root, name string) (string, error) { return root.Readlink(name) }
