// Package breaker is a small circuit breaker. When a dependency keeps failing,
// callers are refused at once instead of each waiting out a timeout.
package breaker

import (
	"sync"
	"time"
)

type State int

const (
	Closed   State = iota // Normal: calls go through.
	Open                  // Failing: calls are refused until the cooldown ends.
	HalfOpen              // One call is testing whether the dependency is back.
)

func (s State) String() string {
	return [...]string{"closed", "open", "half-open"}[s]
}

// Outcome is what a call says about the dependency's health.
type Outcome int

const (
	Success Outcome = iota
	Failure
	// Inconclusive is for calls that say nothing either way, such as one the
	// caller cancelled.
	Inconclusive
)

type Breaker struct {
	threshold int
	cooldown  time.Duration
	onChange  func(State)

	mu       sync.Mutex
	state    State
	failures int
	openedAt time.Time
	probing  bool
	// generation changes with the state. A slow call that began before a change
	// must not be counted against what came after it.
	generation uint64
}

// New returns a breaker that opens after threshold failures in a row. onChange
// may be nil, and runs with the lock held, so it must not call back in.
func New(threshold int, cooldown time.Duration, onChange func(State)) *Breaker {
	if onChange == nil {
		onChange = func(State) {}
	}
	return &Breaker{threshold: threshold, cooldown: cooldown, onChange: onChange}
}

// Allow asks to make a call. When ok is true, done must be called exactly once.
func (b *Breaker) Allow() (done func(Outcome), ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.state == Open && time.Since(b.openedAt) >= b.cooldown {
		b.setState(HalfOpen)
	}

	switch b.state {
	case Open:
		return nil, false
	case HalfOpen:
		// Only one probe: a recovering dependency shouldn't meet the full crowd.
		if b.probing {
			return nil, false
		}
		b.probing = true
	}

	generation := b.generation
	return func(outcome Outcome) { b.record(generation, outcome) }, true
}

func (b *Breaker) record(generation uint64, outcome Outcome) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if generation != b.generation {
		return
	}
	b.probing = false

	switch outcome {
	case Success:
		b.failures = 0
		if b.state == HalfOpen {
			b.setState(Closed)
		}
	case Failure:
		b.failures++
		if b.state == HalfOpen || b.failures >= b.threshold {
			b.openedAt = time.Now()
			b.setState(Open)
		}
	}
}

func (b *Breaker) setState(next State) {
	if b.state == next {
		return
	}
	b.state = next
	b.failures = 0
	b.probing = false
	b.generation++
	b.onChange(next)
}

func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}
