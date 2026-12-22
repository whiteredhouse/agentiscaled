package sandbox

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Every command join lets in is one close takes; none is let in after.
func TestLifecycleTakesEveryJoinedCommand(t *testing.T) {
	for range 200 {
		var l lifecycle
		var joined []int
		var taken []int
		var after atomic.Int32
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := l.join(func() error {
					joined = append(joined, i)
					return nil
				})
				if err != nil && !errors.Is(err, errClosed) {
					t.Errorf("join: %v", err)
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			l.close(func() { taken = append(taken, joined...) }, func() {})
			if l.join(func() error { after.Add(1); return nil }) == nil {
				t.Error("a closed run let a command join")
			}
		}()
		wg.Wait()
		if len(taken) != len(joined) {
			t.Fatalf("close took %d of %d joined commands", len(taken), len(joined))
		}
		if after.Load() != 0 {
			t.Fatal("a command joined after close")
		}
	}
}

// A close made while the first runs returns only once the first is done,
// and does no work of its own; a later one returns at once.
func TestLifecycleClosesOnce(t *testing.T) {
	var l lifecycle
	release := make(chan struct{})
	var works atomic.Int32
	var finished atomic.Bool
	go l.close(nil, func() {
		works.Add(1)
		<-release
		finished.Store(true)
	})
	for {
		l.mu.Lock()
		s := l.state
		l.mu.Unlock()
		if s == runClosing {
			break
		}
		time.Sleep(time.Millisecond)
	}
	second := make(chan struct{})
	go func() {
		l.close(nil, func() { works.Add(1) })
		if !finished.Load() {
			t.Error("the second close returned before the first finished")
		}
		close(second)
	}()
	select {
	case <-second:
		t.Fatal("the second close didn't wait")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-second
	l.close(nil, func() { works.Add(1) })
	if n := works.Load(); n != 1 {
		t.Fatalf("close did its work %d times", n)
	}
	if err := l.join(func() error { return nil }); !errors.Is(err, errClosed) {
		t.Fatalf("join after close: %v", err)
	}
}

// A close whose work panics still ends the run, so that no other close
// waits forever.
func TestLifecycleClosedAfterAPanic(t *testing.T) {
	var l lifecycle
	func() {
		defer func() { _ = recover() }()
		l.close(nil, func() { panic("work") })
	}()
	done := make(chan struct{})
	go func() { l.close(nil, func() {}); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a close after a panicking one didn't return")
	}
}

// A join whose add fails adds nothing and leaves the run open.
func TestLifecycleJoinError(t *testing.T) {
	var l lifecycle
	bad := errors.New("bad")
	if err := l.join(func() error { return bad }); err != bad {
		t.Fatalf("join: %v", err)
	}
	if err := l.join(func() error { return nil }); err != nil {
		t.Fatalf("join after a failed one: %v", err)
	}
}
