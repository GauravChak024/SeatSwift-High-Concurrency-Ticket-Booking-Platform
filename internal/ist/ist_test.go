package ist

import (
	"testing"
	"time"
)

func TestDateNearMidnightUTC(t *testing.T) {
	// 19:00 UTC is already half past midnight the next day in India.
	at := time.Date(2026, 1, 31, 19, 0, 0, 0, time.UTC)
	if got := Date(at); got != "2026-02-01" {
		t.Errorf("Date = %s, want 2026-02-01", got)
	}
}

func TestShowTime(t *testing.T) {
	at := time.Date(2026, 11, 5, 14, 30, 0, 0, time.UTC)
	if got := ShowTime(at); got != "05 Nov 2026, 08:00 pm" {
		t.Errorf("ShowTime = %q", got)
	}
}
