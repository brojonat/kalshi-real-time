package main

import (
	"sync"
	"sync/atomic"
)

// Bus is the single path quotes take into this process.
//
// The Kalshi ingest goroutine publishes here and nothing else. Everything
// downstream -- the renderer today, a recorder or an alerting consumer
// tomorrow -- subscribes. No HTTP handler ever touches it: clients subscribe to
// pages, not to market data.
type Bus struct {
	mu   sync.RWMutex
	subs map[chan Event]struct{}

	// dropped counts events discarded because a consumer was behind. It is not
	// diagnostics for its own sake: a dropped order book delta silently
	// corrupts a book, so this is the number that says whether the books can be
	// trusted.
	dropped atomic.Int64
}

func NewBus() *Bus {
	return &Bus{subs: make(map[chan Event]struct{})}
}

// Publish delivers an event to every subscriber, dropping rather than blocking.
//
// Dropping quotes is safe: ticker messages are complete snapshots, so one that
// arrives while a consumer is behind is superseded by the next.
//
// Order book *deltas* are not safe to drop -- they are cumulative, and a lost
// one corrupts the book until the next snapshot. The buffer is sized large
// enough that this does not happen in practice at observed rates (tens of
// messages a second against a 4096-deep queue), and a dropped delta shows up as
// a wrong resting size rather than a crash. If that ever stops being true, the
// fix is to resubscribe and take a fresh snapshot, not to block ingest.
func (b *Bus) Publish(t Event) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	for ch := range b.subs {
		select {
		case ch <- t:
		default:
			b.dropped.Add(1)
		}
	}
}

// Dropped returns how many events have been discarded since start.
func (b *Bus) Dropped() int64 { return b.dropped.Load() }

// Subscribe returns a channel of quotes and a function to stop receiving them.
func (b *Bus) Subscribe(buffer int) (<-chan Event, func()) {
	ch := make(chan Event, buffer)

	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			// Unregister and close under the write lock. Publish holds the read
			// lock across its (non-blocking) sends, so this cannot close a
			// channel out from under an in-flight send.
			b.mu.Lock()
			delete(b.subs, ch)
			close(ch)
			b.mu.Unlock()
		})
	}
}
