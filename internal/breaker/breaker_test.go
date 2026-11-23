package breaker

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func call(t *testing.T, b *Breaker, outcome Outcome) {
	t.Helper()
	done, ok := b.Allow()
	if !ok {
		t.Fatalf("refused while %s", b.State())
	}
	done(outcome)
}

// synctest runs these on a fake clock, so a five second cooldown costs nothing.
func TestLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(3, 5*time.Second, nil)

		call(t, b, Failure)
		call(t, b, Failure)
		call(t, b, Success) // Resets the count: only failures in a row matter.
		call(t, b, Failure)
		call(t, b, Failure)
		if b.State() != Closed {
			t.Fatalf("opened early: %s", b.State())
		}
		call(t, b, Failure)

		if _, ok := b.Allow(); ok || b.State() != Open {
			t.Fatalf("still letting calls through: %s", b.State())
		}

		time.Sleep(5 * time.Second)
		call(t, b, Failure)
		if b.State() != Open {
			t.Fatalf("a failed probe should reopen it: %s", b.State())
		}

		time.Sleep(5 * time.Second)
		call(t, b, Success)
		if b.State() != Closed {
			t.Fatalf("a good probe should close it: %s", b.State())
		}
	})
}

func TestHalfOpenLetsOneProbeThrough(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(1, time.Second, nil)
		call(t, b, Failure)
		time.Sleep(time.Second)

		var allowed atomic.Int32
		var wg sync.WaitGroup
		for range 100 {
			wg.Go(func() {
				if done, ok := b.Allow(); ok {
					allowed.Add(1)
					time.Sleep(10 * time.Millisecond)
					done(Success)
				}
			})
		}
		wg.Wait()
		if n := allowed.Load(); n != 1 {
			t.Errorf("%d probes, want 1", n)
		}
	})
}

func TestLateResultsFromAnOlderStateAreIgnored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(1, time.Second, nil)
		slow, _ := b.Allow()
		call(t, b, Failure)

		time.Sleep(time.Second)
		call(t, b, Success)
		slow(Failure) // Began before the outage was even noticed.

		if b.State() != Closed {
			t.Errorf("a stale failure changed the state to %s", b.State())
		}
	})
}

func TestAnInconclusiveProbeGivesUpItsTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(1, time.Second, nil)
		call(t, b, Failure)
		time.Sleep(time.Second)

		call(t, b, Inconclusive)
		call(t, b, Success)
		if b.State() != Closed {
			t.Errorf("state = %s", b.State())
		}
	})
}
