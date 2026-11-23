package auth

import (
	"context"
	"errors"
	"runtime"
	"sync"

	"golang.org/x/crypto/bcrypt"
)

// Passwords hashes with bcrypt, a few at a time.
//
// bcrypt burns a core for a fifth of a second by design. Goroutines make it easy
// to start a thousand at once, and then a login storm starves every booking on
// the same machine. The semaphore keeps half the cores free for everything else.
type Passwords struct {
	cost  int
	slots chan struct{}
	dummy func() []byte
}

func NewPasswords(cost int) *Passwords {
	return &Passwords{
		cost:  cost,
		slots: make(chan struct{}, max(1, runtime.GOMAXPROCS(0)/2)),
		dummy: sync.OnceValue(func() []byte {
			hash, _ := bcrypt.GenerateFromPassword([]byte("timing-equaliser"), cost)
			return hash
		}),
	}
}

func (p *Passwords) withSlot(ctx context.Context, work func() error) error {
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
		return work()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Passwords) Hash(ctx context.Context, password string) (hash string, err error) {
	err = p.withSlot(ctx, func() error {
		raw, err := bcrypt.GenerateFromPassword([]byte(password), p.cost)
		hash = string(raw)
		return err
	})
	return hash, err
}

// Matches compares a password with a hash. With no hash it does the same work
// against a dummy, so timing doesn't reveal whether an account exists.
func (p *Passwords) Matches(ctx context.Context, hash *string, password string) (matches bool, err error) {
	stored := p.dummy()
	if hash != nil {
		stored = []byte(*hash)
	}
	err = p.withSlot(ctx, func() error {
		err := bcrypt.CompareHashAndPassword(stored, []byte(password))
		if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
			return nil
		}
		matches = err == nil && hash != nil
		return err
	})
	return matches, err
}
