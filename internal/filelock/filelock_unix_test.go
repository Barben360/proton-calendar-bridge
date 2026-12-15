//go:build unix

package filelock_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/filelock"
)

// A program being started holds a copy of every open file until its exec:
// unlock must release the lock all the same, or the next TryLock of this
// process finds its own lock held (pcb starts macOS's keychain tools while it
// opens and serves a state).
func TestUnlockReleasesALockAChildStillHasOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	unlock, ok, err := filelock.TryLock(path)
	if err != nil || !ok {
		t.Fatalf("TryLock = %v, %v", ok, err)
	}
	want, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// The child's copy: a duplicate of the lock's own descriptor.
	dup := -1
	for fd := 3; fd < 1024 && dup < 0; fd++ {
		var st syscall.Stat_t
		if syscall.Fstat(fd, &st) == nil && st.Ino == want.Sys().(*syscall.Stat_t).Ino && st.Dev == want.Sys().(*syscall.Stat_t).Dev {
			if dup, err = syscall.Dup(fd); err != nil {
				t.Fatal(err)
			}
		}
	}
	if dup < 0 {
		t.Fatal("the lock's descriptor was not found")
	}
	defer func() { _ = syscall.Close(dup) }()
	if _, ok, _ := filelock.TryLock(path); ok {
		t.Fatal("a held lock was taken")
	}
	unlock()
	again, ok, err := filelock.TryLock(path)
	if err != nil || !ok {
		t.Fatalf("TryLock after unlock = %v, %v; want the lock", ok, err)
	}
	again()
}
