package workspace

import (
	"path/filepath"
	"syscall"
	"testing"
)

// A forked child holds a duplicate of the descriptor until it calls exec.
func TestReleaseWithDuplicatedDescriptor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "synklor.lock")
	l, err := AcquireLock(path)
	if err != nil {
		t.Fatal(err)
	}
	dup, err := syscall.Dup(int(l.f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := syscall.Close(dup); err != nil {
			t.Error(err)
		}
	}()
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	again, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("the lock survived its release: %v", err)
	}
	if err := again.Release(); err != nil {
		t.Fatal(err)
	}
}
