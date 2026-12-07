package platform

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLinuxSingleInstance_ConcurrentRace(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "instance.lock")
	sockPath := filepath.Join(dir, "instance.sock")

	const n = 10
	var acquired atomic.Int32
	var activated atomic.Int32
	var errCount atomic.Int32

	var first *linuxSingleInstanceLock
	var firstMu sync.Mutex

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			l := newLinuxSingleInstanceLockWithPaths(lockPath, sockPath)
			locked, err := l.TryLock("show")
			if locked {
				acquired.Add(1)
				firstMu.Lock()
				first = l
				firstMu.Unlock()
			} else if err == nil {
				activated.Add(1)
			} else {
				errCount.Add(1)
				t.Logf("secondary lock error: %v", err)
			}
		}()
	}

	close(start)
	wg.Wait()

	if first != nil {
		defer first.Unlock()
	}

	if got := acquired.Load(); got != 1 {
		t.Fatalf("acquired = %d, want strictly 1", got)
	}
	if got := errCount.Load(); got != 0 {
		t.Fatalf("unexpected secondary errors = %d (activated=%d)", got, activated.Load())
	}
	if got := activated.Load(); got != n-1 {
		t.Fatalf("activated = %d, want %d", got, n-1)
	}
}

func TestLinuxSingleInstance_EarlyCommandBufferedUntilSetOnShow(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "instance.lock")
	sockPath := filepath.Join(dir, "instance.sock")

	l1 := newLinuxSingleInstanceLockWithPaths(lockPath, sockPath)
	locked, err := l1.TryLock("show")
	if err != nil || !locked {
		t.Fatalf("primary TryLock failed: locked=%v err=%v", locked, err)
	}
	defer l1.Unlock()

	// Send activation commands before SetOnShow is registered.
	l2 := newLinuxSingleInstanceLockWithPaths(lockPath, sockPath)
	if ok, err := l2.TryLock("mailto:alice@example.com"); ok || err != nil {
		t.Fatalf("secondary TryLock = (%v, %v), want (false, nil)", ok, err)
	}

	gotCh := make(chan string, 4)
	l1.SetOnShow(func(data string) {
		gotCh <- data
	})

	select {
	case got := <-gotCh:
		if got != "mailto:alice@example.com" {
			t.Fatalf("replayed command = %q, want %q", got, "mailto:alice@example.com")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for buffered activation command")
	}

	// Subsequent command after SetOnShow should deliver immediately.
	l3 := newLinuxSingleInstanceLockWithPaths(lockPath, sockPath)
	if ok, err := l3.TryLock("show"); ok || err != nil {
		t.Fatalf("third TryLock = (%v, %v), want (false, nil)", ok, err)
	}

	select {
	case got := <-gotCh:
		if got != "show" {
			t.Fatalf("live command = %q, want %q", got, "show")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live activation command")
	}
}

func TestLinuxSingleInstance_StaleSocketCleanedAndDoubleUnlockSafe(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "instance.lock")
	sockPath := filepath.Join(dir, "instance.sock")

	// Simulate stale socket left behind after SIGKILL (no flock holder).
	if err := os.WriteFile(sockPath, []byte("stale"), 0600); err != nil {
		t.Fatalf("write stale socket file: %v", err)
	}

	l := newLinuxSingleInstanceLockWithPaths(lockPath, sockPath)
	locked, err := l.TryLock("show")
	if err != nil || !locked {
		t.Fatalf("TryLock with stale socket failed: locked=%v err=%v", locked, err)
	}

	// Double Unlock must be idempotent and never panic.
	l.Unlock()
	l.Unlock()
}
