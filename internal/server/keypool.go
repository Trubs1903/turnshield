package server

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	"github.com/local/turnshield/internal/config"
)

// keyState is the runtime health of one upstream credential.
type keyState struct {
	deadUntil time.Time // when non-zero and in the future, the key is parked
	reason    string    // last failure class, for operators
	fails     int64
	ok        int64
	lastUsed  time.Time
}

// healthBook tracks credential health for the whole process, keyed by the
// credential itself. Health must not be per tenant: the same provider key used by
// two tenants is the same account, so parking it in one pool while the other
// keeps calling it produced exactly the split the logs showed (one tenant
// "parked 1 minute", the other "healthy" for the same fingerprint).
type healthBook struct {
	mu    sync.Mutex
	state map[string]*keyState
}

func newHealthBook() *healthBook { return &healthBook{state: map[string]*keyState{}} }

func (b *healthBook) get(key string) *keyState {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == nil {
		b.state = map[string]*keyState{}
	}
	st, ok := b.state[key]
	if !ok {
		st = &keyState{}
		b.state[key] = st
	}
	return st
}

// keyPool rotates a tenant's upstream credentials and parks the ones that the
// provider rejected. Magpie pools whole plans for a single user; this pools the
// credentials of one tenant, which is what a shared service needs: a billing or
// rate-limit fault on one key must not surface to every client of that tenant.
type keyPool struct {
	mu     sync.Mutex
	keys   []string
	health *healthBook
	cursor int
}

func newKeyPool(keys []string) *keyPool {
	p := &keyPool{keys: append([]string(nil), keys...), health: newHealthBook()}
	return p
}

// withHealth binds the pool to the process-wide health book so two tenants that
// share a credential always agree about its state.
func (p *keyPool) withHealth(h *healthBook) *keyPool {
	if h != nil {
		p.health = h
	}
	return p
}

// fingerprint is a stable, non-reversible label for logs and the admin API.
// Upstream keys must never appear in a log line or a dashboard.
func fingerprint(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:4])
}

// order returns the credentials to try, healthy ones first, parked ones last so
// a request still has a chance when every key is cooling down. Rotation starts
// at a moving cursor so healthy keys share the load instead of always using the
// first one.
func (p *keyPool) order(now time.Time) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.keys) == 0 {
		return nil
	}
	start := p.cursor % len(p.keys)
	p.cursor++
	healthy := make([]string, 0, len(p.keys))
	parked := make([]string, 0, len(p.keys))
	for i := 0; i < len(p.keys); i++ {
		key := p.keys[(start+i)%len(p.keys)]
		st := p.health.get(key)
		if st != nil && !st.deadUntil.IsZero() && now.Before(st.deadUntil) {
			parked = append(parked, key)
			continue
		}
		healthy = append(healthy, key)
	}
	return append(healthy, parked...)
}

// ok clears a key's parked state after a usable reply.
func (p *keyPool) ok(key string, now time.Time) {
	st := p.health.get(key)
	p.health.mu.Lock()
	defer p.health.mu.Unlock()
	st.ok++
	st.fails = 0
	st.reason = ""
	st.deadUntil = time.Time{}
	st.lastUsed = now
}

// fail parks a key for the cooldown window. The reason is diagnostic only.
func (p *keyPool) fail(key, reason string, cooldown time.Duration, now time.Time) {
	st := p.health.get(key)
	p.health.mu.Lock()
	defer p.health.mu.Unlock()
	st.fails++
	st.reason = reason
	st.lastUsed = now
	if cooldown > 0 {
		st.deadUntil = now.Add(cooldown)
	}
}

// keyHealth is what the admin API and dashboard show per credential.
type keyHealth struct {
	Fingerprint string `json:"fingerprint"`
	Healthy     bool   `json:"healthy"`
	ParkedForMS int64  `json:"parked_for_ms,omitempty"`
	Reason      string `json:"reason,omitempty"`
	Fails       int64  `json:"fails"`
	OK          int64  `json:"ok"`
}

func (p *keyPool) snapshot(now time.Time) []keyHealth {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]keyHealth, 0, len(p.keys))
	for _, k := range p.keys {
		st := p.health.get(k)
		h := keyHealth{Fingerprint: fingerprint(k), Healthy: true}
		if st != nil {
			h.Fails, h.OK = st.fails, st.ok
			if !st.deadUntil.IsZero() && now.Before(st.deadUntil) {
				h.Healthy = false
				h.ParkedForMS = st.deadUntil.Sub(now).Milliseconds()
				h.Reason = st.reason
			}
		}
		out = append(out, h)
	}
	return out
}

// poolFor returns the pool of a tenant, creating it on first use so a hot
// reload that adds credentials does not need extra bookkeeping.
func (s *Server) poolFor(tenant *config.Tenant) *keyPool {
	s.poolsMu.Lock()
	defer s.poolsMu.Unlock()
	if s.pools == nil {
		s.pools = map[string]*keyPool{}
	}
	keys := tenant.UpstreamKeys
	if len(keys) == 0 && tenant.UpstreamKey != "" {
		// Configs built without Load (tests, embedded use) carry only the single
		// key form; the pool still has to work for them.
		keys = []string{tenant.UpstreamKey}
	}
	if pool, ok := s.pools[tenant.Name]; ok && len(pool.keys) == len(keys) {
		// Same key count: reuse the live health state across reloads.
		return pool
	}
	pool := newKeyPool(keys).withHealth(s.health)
	s.pools[tenant.Name] = pool
	return pool
}
