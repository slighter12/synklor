package workspace

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// ErrLocked reports that another process owns the run.
var ErrLocked = errors.New("run is locked by another process")

// Lock is an exclusive per-run lock. The kernel releases the flock when the
// owner dies, so a crash never leaves a stale lock; the PID in the file only
// tells people who holds it.
type Lock struct{ f *os.File }

// AcquireLock takes the lock at path without waiting.
func AcquireLock(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		defer f.Close()
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("lock: %w", err)
		}
		pid, readErr := io.ReadAll(io.LimitReader(f, 32))
		if readErr != nil {
			return nil, errors.Join(ErrLocked, readErr)
		}
		return nil, fmt.Errorf("%w (pid %s, %s)", ErrLocked, strings.TrimSpace(string(pid)), path)
	}
	if err := f.Truncate(0); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if _, err := f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return &Lock{f: f}, nil
}

// Release drops the lock. The file stays: unlinking it would let two processes
// lock different inodes of the same path.
func (l *Lock) Release() error { return l.f.Close() }
