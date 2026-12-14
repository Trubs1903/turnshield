package server

import (
	"sync"
	"time"
)

// bucket is a token bucket used for per-tenant request limiting.
type bucket struct {
	mu       sync.Mutex
	capacity float64
	refill   float64 // tokens per second
	tokens   float64
	last     time.Time
}

func newBucket(rpm int) *bucket {
	if rpm <= 0 {
		return nil
	}
	return &bucket{
		capacity: float64(rpm),
		refill:   float64(rpm) / 60.0,
		tokens:   float64(rpm),
		last:     time.Now(),
	}
}

// allow consumes one token and reports whether the request may proceed.
func (b *bucket) allow() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	b.tokens += now.Sub(b.last).Seconds() * b.refill
	if b.tokens > b.capacity {
		b.tokens = b.capacity
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// limiter holds the per-tenant admission state.
type limiter struct {
	rate     *bucket
	inFlight chan struct{}
}

func newLimiter(rpm, maxInFlight int) *limiter {
	l := &limiter{rate: newBucket(rpm)}
	if maxInFlight > 0 {
		l.inFlight = make(chan struct{}, maxInFlight)
	}
	return l
}

// acquire reserves a slot; the returned func must always be called.
func (l *limiter) acquire() (func(), bool) {
	if !l.rate.allow() {
		return nil, false
	}
	if l.inFlight == nil {
		return func() {}, true
	}
	select {
	case l.inFlight <- struct{}{}:
		return func() { <-l.inFlight }, true
	default:
		return nil, false
	}
}
