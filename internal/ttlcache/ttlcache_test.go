package ttlcache

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestEntriesExpire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New[string, int](time.Second, 100)
		c.Set("a", 1)

		time.Sleep(999 * time.Millisecond)
		if v, ok := c.Get("a"); !ok || v != 1 {
			t.Fatalf("got %d, %v before expiry", v, ok)
		}
		time.Sleep(time.Millisecond)
		if _, ok := c.Get("a"); ok {
			t.Fatal("served an expired entry")
		}
	})
}

func TestStaysBounded(t *testing.T) {
	const limit = 320
	c := New[int, int](time.Hour, limit)
	for i := range 50_000 {
		c.Set(i, i)
	}
	if n := c.Len(); n > limit {
		t.Errorf("%d entries, limit is %d", n, limit)
	}
	if v, ok := c.Get(49_999); !ok || v != 49_999 {
		t.Error("the newest entry was evicted")
	}
}

func TestConcurrentUse(t *testing.T) {
	c := New[int, int](time.Millisecond, 64)
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Go(func() {
			for i := range 2000 {
				key := (g + i) % 100
				c.Set(key, key)
				if v, ok := c.Get(key); ok && v != key {
					t.Errorf("key %d holds %d", key, v)
				}
				c.Delete(key)
			}
		})
	}
	wg.Wait()
}

func BenchmarkGetParallel(b *testing.B) {
	c := New[int, int](time.Hour, 10_000)
	for i := range 1000 {
		c.Set(i, i)
	}
	b.RunParallel(func(pb *testing.PB) {
		for i := 0; pb.Next(); i++ {
			c.Get(i % 1000)
		}
	})
}
