package handoff

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// flock locks belong to an open file description, so two Lock calls of
// one process exclude each other like two processes do.

func TestLockExcludesAndNamesHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ctl.lock")
	unlock, err := Lock(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Lock(path, 100*time.Millisecond)
	if !errors.Is(err, ErrLocked) || !strings.Contains(err.Error(), "pid "+strconv.Itoa(os.Getpid())) {
		t.Fatalf("second lock: %v, want ErrLocked naming pid %d", err, os.Getpid())
	}

	got := make(chan error, 1)
	go func() {
		u, err := Lock(path, 5*time.Second)
		if err == nil {
			u()
		}
		got <- err
	}()
	time.Sleep(100 * time.Millisecond)
	unlock()
	if err := <-got; err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file after release: %v", err)
	}
}

// A waiter whose file is removed and replaced, and locked by a third
// process, was beaten to the race: it must not believe it holds the lock.
func TestLockBeatenToTheRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ctl.lock")
	first, err := Lock(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	waiter := make(chan func(), 1)
	go func() {
		u, err := Lock(path, 10*time.Second)
		if err != nil {
			t.Error(err)
		}
		waiter <- u
	}()
	time.Sleep(100 * time.Millisecond) // the waiter holds the old file open

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	third, err := Lock(path, time.Second) // a new file, at once
	if err != nil {
		t.Fatalf("lock on the new file: %v", err)
	}
	first() // the waiter gets the old file's lock, which protects nothing
	select {
	case <-waiter:
		t.Fatal("the waiter took the lock while the third holder has it")
	case <-time.After(300 * time.Millisecond):
	}
	third()
	select {
	case u := <-waiter:
		if u != nil {
			u()
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter never took the lock on the new file")
	}
}
