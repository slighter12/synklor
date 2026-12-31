package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// Fingerprint returns the SHA-256 of the whole tree at path: every file's name,
// executable bit and content, and every symlink's target. The top-level .git
// entry and empty directories, which git does not track, are left out.
func Fingerprint(path string) (string, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return "", fmt.Errorf("fingerprint: %w", err)
	}
	defer root.Close()

	sum := sha256.New()
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == ".git" {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		content := sha256.New()
		kind := "file"
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			kind = "link"
			target, err := Readlink(root, name)
			if err != nil {
				return err
			}
			if _, err := io.WriteString(content, target); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if info.Mode()&0o100 != 0 {
				kind = "exec"
			}
			f, err := root.Open(name)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(content, f)
			if err := f.Close(); err != nil {
				return err
			}
			if copyErr != nil {
				return copyErr
			}
		default:
			return fmt.Errorf("%s: unsupported file type %s", name, info.Mode().Type())
		}
		// %q keeps entries unambiguous for names containing separators.
		_, err = fmt.Fprintf(sum, "%s %q %x\n", kind, name, content.Sum(nil))
		return err
	})
	if err != nil {
		return "", fmt.Errorf("fingerprint: %w", err)
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}
