package outbox

import (
	"testing"
	"time"
)

func TestBackoff(t *testing.T) {
	for attempt, ceiling := range map[int]time.Duration{
		1: 2 * time.Second, 2: 4 * time.Second, 5: 32 * time.Second,
		10: 15 * time.Minute, 24: 15 * time.Minute, 500: 15 * time.Minute,
	} {
		seen := map[time.Duration]bool{}
		for range 200 {
			d := backoff(attempt)
			if d < ceiling/2 || d > ceiling {
				t.Fatalf("attempt %d waits %s, want between %s and %s", attempt, d, ceiling/2, ceiling)
			}
			seen[d] = true
		}
		if len(seen) < 100 {
			t.Errorf("attempt %d: only %d different waits, so retries would arrive in waves", attempt, len(seen))
		}
	}
}

func TestRetriesOutlastAnOutage(t *testing.T) {
	shortest := func(attempts int) (total time.Duration) {
		for i := 1; i < attempts; i++ {
			total += min(backoffMax, backoffBase<<min(i-1, 10)) / 2
		}
		return total
	}
	if d := shortest(defaultAttempts); d < 20*time.Minute {
		t.Errorf("emails give up after as little as %s", d)
	}
	if d := shortest(RefundAttempts); d < 90*time.Minute {
		t.Errorf("refunds give up after as little as %s", d)
	}
}
