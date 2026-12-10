package connector

import (
	"context"
	"sync"
	"time"
)

// memoryLimiter is a per-process fixed-window counter: the floor under the
// Redis one (and the whole limit when Redis is off or in tests).
type memoryLimiter struct {
	mu    sync.Mutex
	now   func() time.Time
	count map[string]int
	start map[string]time.Time
}

func newMemoryLimiter() *memoryLimiter {
	return &memoryLimiter{now: time.Now, count: map[string]int{}, start: map[string]time.Time{}}
}

func (m *memoryLimiter) AllowWindow(_ context.Context, key string, limit int, window time.Duration) (bool, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if t, ok := m.start[key]; !ok || now.Sub(t) >= window {
		m.start[key], m.count[key] = now, 0
		// Drop finished windows so the map stays small.
		for k, t := range m.start {
			if now.Sub(t) >= window {
				delete(m.start, k)
				delete(m.count, k)
			}
		}
		m.start[key] = now
	}
	m.count[key]++
	if m.count[key] > limit {
		return false, int((window - now.Sub(m.start[key])) / time.Second)
	}
	return true, 0
}

// bothLimiters allows only when both agree.
type bothLimiters struct{ a, b WindowLimiter }

func (l bothLimiters) AllowWindow(ctx context.Context, key string, limit int, window time.Duration) (bool, int) {
	if ok, r := l.a.AllowWindow(ctx, key, limit, window); !ok {
		return false, r
	}
	return l.b.AllowWindow(ctx, key, limit, window)
}
