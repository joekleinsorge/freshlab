package main

import (
	"sync"
	"time"
)

// memo caches lookups that the page repeats on every refresh. A success is
// kept for good: it is keyed by a commit or image digest, which never changes
// meaning. A failure is kept briefly so a rate-limited or offline upstream is
// not hit again on every poll.
type memo[V any] struct {
	mu      sync.Mutex
	entries map[string]*memoEntry[V]
	failTTL time.Duration
	now     func() time.Time
}

type memoEntry[V any] struct {
	ready   chan struct{}
	val     V
	err     error
	expires time.Time
}

func newMemo[V any](failTTL time.Duration) *memo[V] {
	return &memo[V]{entries: map[string]*memoEntry[V]{}, failTTL: failTTL, now: time.Now}
}

// get runs fetch at most once per key at a time; concurrent callers share the
// result.
func (m *memo[V]) get(key string, fetch func() (V, error)) (V, error) {
	m.mu.Lock()
	e, ok := m.entries[key]
	if ok && e.err != nil && !m.now().Before(e.expires) {
		select {
		case <-e.ready:
			ok = false
		default:
		}
	}
	if !ok {
		e = &memoEntry[V]{ready: make(chan struct{})}
		m.entries[key] = e
		m.mu.Unlock()
		e.val, e.err = fetch()
		if e.err != nil {
			e.expires = m.now().Add(m.failTTL)
		}
		close(e.ready)
	} else {
		m.mu.Unlock()
		<-e.ready
	}
	return e.val, e.err
}
