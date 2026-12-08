package web

import (
	"sync"
	"time"
)

// sharedCache keeps a computed value per key for a while, and lets one request compute it
// while the others for the same key wait for its answer
type sharedCache[T any] struct {
	mu      sync.Mutex
	entries map[string]*cacheEntry[T]
}

type cacheEntry[T any] struct {
	done chan struct{} // closed when data and err are set
	at   time.Time
	data T
	err  error
}

// get returns the value of key, computing it when there is none younger than ttl. An error
// is returned to the requests waiting for it and not kept.
func (c *sharedCache[T]) get(key string, now time.Time, ttl time.Duration, compute func() (T, error)) (T, error) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]*cacheEntry[T]{}
	}
	e, ok := c.entries[key]
	if ok {
		select {
		case <-e.done:
			if now.Sub(e.at) >= ttl || e.err != nil {
				ok = false
			}
		default: // still being computed: wait for it
		}
	}
	if !ok {
		e = &cacheEntry[T]{done: make(chan struct{}), at: now}
		c.entries[key] = e
		c.mu.Unlock()
		e.data, e.err = compute()
		close(e.done)
		return e.data, e.err
	}
	c.mu.Unlock()
	<-e.done
	return e.data, e.err
}
