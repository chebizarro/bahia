package localstore

import (
	"fiatjaf.com/nostr"
	"sync"
)

// Change is a post-commit wake hint. Consumers re-read durable state; callbacks
// must not perform I/O. Subscription precedes the consumer's initial read.
// Outbox wakes describe proof/state transitions, not partial relay-round progress;
// a checkpoint waiter must not become another delivery-round driver.
type Change struct {
	Event  *nostr.Event
	Family string
	Key    string
}

type changeListeners struct {
	mu        sync.Mutex
	next      uint64
	listeners map[uint64]func(Change)
}

func (c *changeListeners) subscribe(fn func(Change)) func() {
	c.mu.Lock()
	c.next++
	id := c.next
	if c.listeners == nil {
		c.listeners = make(map[uint64]func(Change))
	}
	c.listeners[id] = fn
	c.mu.Unlock()
	return func() { c.mu.Lock(); delete(c.listeners, id); c.mu.Unlock() }
}
func (c *changeListeners) emit(change Change) {
	c.mu.Lock()
	listeners := make([]func(Change), 0, len(c.listeners))
	for _, fn := range c.listeners {
		listeners = append(listeners, fn)
	}
	c.mu.Unlock()
	for _, fn := range listeners {
		fn(change)
	}
}
func (o *Outbox) SubscribeChanges(fn func(Change)) func() { return o.shared.changes.subscribe(fn) }
func (s *Store) SubscribeChanges(fn func(Change)) func()  { return s.shared.changes.subscribe(fn) }
