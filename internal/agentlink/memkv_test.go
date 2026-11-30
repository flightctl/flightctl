package agentlink

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flightctl/flightctl/internal/kvstore"
)

// memKV is an in-memory stand-in for the KV store that honours the semantics
// the dispatch layer actually depends on: conditional writes really compare,
// bounded publication really rejects, appends really refuse a missing key,
// and stream reads really block until an entry arrives.
//
// A fake that returned success unconditionally would make every test here
// pass while proving nothing, since the whole mechanism under test is which
// writes are refused. Expiry is driven explicitly through expire() rather
// than by a clock, so a test states the lapse it means instead of sleeping
// for one and hoping.
type memKV struct {
	kvstore.KVStore

	mu      sync.Mutex
	values  map[string][]byte
	streams map[string][]kvstore.StreamEntry
	seq     int64
	// notify is closed and replaced on every append, so a blocked reader
	// wakes as soon as there is something to read.
	notify chan struct{}

	// failStreamRead, when set, makes the next StreamRead fail.
	failStreamRead bool
}

func newMemKV() *memKV {
	return &memKV{
		values:  map[string][]byte{},
		streams: map[string][]kvstore.StreamEntry{},
		notify:  make(chan struct{}),
	}
}

func (m *memKV) wake() {
	close(m.notify)
	m.notify = make(chan struct{})
}

// expire removes a key as its TTL lapsing would.
func (m *memKV) expire(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.values, key)
	delete(m.streams, key)
	m.wake()
}

func (m *memKV) streamLen(key string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.streams[key])
}

func (m *memKV) Set(_ context.Context, key string, value []byte, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[key] = append([]byte(nil), value...)
	return nil
}

func (m *memKV) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.values[key]
	if !ok {
		return nil, nil
	}
	return append([]byte(nil), v...), nil
}

func (m *memKV) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.values, key)
	delete(m.streams, key)
	m.wake()
	return nil
}

func (m *memKV) Exists(_ context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.values[key]; ok {
		return true, nil
	}
	_, ok := m.streams[key]
	return ok, nil
}

func (m *memKV) SetExpire(_ context.Context, _ string, _ time.Duration) error { return nil }

func (m *memKV) ExpireIfMatch(_ context.Context, key string, expected []byte, _ time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return string(m.values[key]) == string(expected), nil
}

func (m *memKV) DeleteIfMatch(_ context.Context, key string, expected []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if string(m.values[key]) != string(expected) {
		return false, nil
	}
	delete(m.values, key)
	return true, nil
}

func (m *memKV) CompareAndSwapGuarded(_ context.Context, key string, expected, next []byte, _ time.Duration, guardKey string, guardExpected []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	current, ok := m.values[key]
	if !ok || string(current) != string(expected) {
		return false, nil
	}
	if guardKey != "" {
		guard, ok := m.values[guardKey]
		if !ok || string(guard) != string(guardExpected) {
			return false, nil
		}
	}
	m.values[key] = append([]byte(nil), next...)
	return true, nil
}

func (m *memKV) appendLocked(key string, value []byte) string {
	m.seq++
	id := fmt.Sprintf("%d-0", m.seq)
	m.streams[key] = append(m.streams[key], kvstore.StreamEntry{ID: id, Value: append([]byte(nil), value...)})
	m.wake()
	return id
}

func (m *memKV) StreamAddBounded(_ context.Context, key string, value []byte, maxLen int64) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if int64(len(m.streams[key])) >= maxLen {
		return "", false, nil
	}
	return m.appendLocked(key, value), true, nil
}

func (m *memKV) StreamAddWithTTL(_ context.Context, key string, value []byte, _ time.Duration) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.appendLocked(key, value), nil
}

func (m *memKV) StreamAppendIfExists(_ context.Context, key string, value []byte, _ time.Duration) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.streams[key]; !ok {
		return "", false, nil
	}
	return m.appendLocked(key, value), true, nil
}

func (m *memKV) StreamAdd(_ context.Context, key string, value []byte) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.appendLocked(key, value), nil
}

func (m *memKV) StreamRange(_ context.Context, key string, _, _ string) ([]kvstore.StreamEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]kvstore.StreamEntry(nil), m.streams[key]...), nil
}

func (m *memKV) StreamRead(ctx context.Context, key string, lastID string, block time.Duration, _ int64) ([]kvstore.StreamEntry, error) {
	deadline := time.Now().Add(block)

	// "$" means entries added after this call begins, so it is resolved to
	// the current tail once rather than on every wakeup -- re-resolving it
	// after a wait would skip exactly the entries the wait was for.
	if lastID == "$" {
		m.mu.Lock()
		lastID = "0"
		if entries := m.streams[key]; len(entries) > 0 {
			lastID = entries[len(entries)-1].ID
		}
		m.mu.Unlock()
	}

	for {
		m.mu.Lock()
		if m.failStreamRead {
			m.mu.Unlock()
			return nil, fmt.Errorf("memkv: injected stream read failure")
		}
		var out []kvstore.StreamEntry
		for _, entry := range m.streams[key] {
			if afterID(entry.ID, lastID) {
				out = append(out, entry)
			}
		}
		wait := m.notify
		m.mu.Unlock()

		if len(out) > 0 {
			return out, nil
		}
		remaining := time.Until(deadline)
		if block <= 0 || remaining <= 0 {
			return nil, nil
		}

		timer := time.NewTimer(remaining)
		select {
		case <-wait:
			timer.Stop()
		case <-timer.C:
			return nil, nil
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}
}

// afterID reports whether an entry id sorts after the reader's cursor. "$"
// means new entries only, which for this fake means nothing already stored.
func afterID(id, cursor string) bool {
	if cursor == "$" {
		return false
	}
	return seqOf(id) > seqOf(cursor)
}

func seqOf(id string) int64 {
	n, _ := strconv.ParseInt(strings.SplitN(id, "-", 2)[0], 10, 64)
	return n
}

func (m *memKV) StreamDelete(_ context.Context, key string, ids ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	drop := map[string]bool{}
	for _, id := range ids {
		drop[id] = true
	}
	kept := m.streams[key][:0]
	for _, entry := range m.streams[key] {
		if !drop[entry.ID] {
			kept = append(kept, entry)
		}
	}
	m.streams[key] = kept
	return nil
}
