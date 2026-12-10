package handoff

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ErrLocked means that another process held the startup lock for the
// whole wait.
var ErrLocked = errors.New("another hub holds the startup lock")

// lockPoll is the pause between two attempts to take the lock.
var lockPoll = 50 * time.Millisecond

// Lock takes the startup lock: an exclusive flock on path, which it creates
// if needed. It waits at most timeout. The lock is on the file that is at
// path when Lock returns: if another process removed or replaced the file
// while Lock waited, Lock was beaten to the race, and it starts again.
// unlock releases the lock; the file stays.
func Lock(path string, timeout time.Duration) (unlock func(), err error) {
	deadline := time.Now().Add(timeout)
	for {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return nil, err
		}
		for {
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
				break
			}
			time.Sleep(lockPoll)
		}
		if err != nil {
			holder, _ := os.ReadFile(path)
			_ = f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, fmt.Errorf("%w (%s, pid %s)", ErrLocked, path, strings.TrimSpace(string(holder)))
			}
			return nil, err
		}
		if sameFile(f, path) {
			_ = f.Truncate(0)
			_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
			return func() { _ = f.Close() }, nil // closing releases the flock
		}
		log.Printf("handoff: %s was replaced while this hub waited for it: beaten to the race, trying again", path)
		_ = f.Close()
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w (%s)", ErrLocked, path)
		}
	}
}

// sameFile reports whether f is still the file at path.
func sameFile(f *os.File, path string) bool {
	held, err := f.Stat()
	if err != nil {
		return false
	}
	onDisk, err := os.Stat(path)
	return err == nil && os.SameFile(held, onDisk)
}
