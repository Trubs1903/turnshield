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
	// affinity pins a conversation to the credential that last served it. A
	// provider prompt cache lives per account/credential, so rotating keys inside
	// one session splits the cache and lowers the hit rate that keeps the account
	// out of the low-cache pause. The map is bounded and entries expire.
	affinity map[string]affinityEntry
}

const (
	affinityTTL = time.Hour
	affinityMax = 4096
)

type affinityEntry struct {
	key     string
	expires time.Time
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
// a request still has a chance when every key is cooling down. Configured order
// is kept between requests: proactive multi-key rotation is what providers flag
// as credential cycling, so the primary stays primary until it actually fails.
func (p *keyPool) order(now time.Time) []string {
	return p.orderFor("", now)
}

// orderFor is order with session affinity: when affinity names a conversation
// whose credential is still healthy, that credential goes first so the
// provider-side prompt cache for the conversation keeps hitting. A parked or
// missing credential falls back to configured order, with parked keys last.
func (p *keyPool) orderFor(affinity string, now time.Time) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.keys) == 0 {
		return nil
	}
	healthy := make([]string, 0, len(p.keys))
	parked := make([]string, 0, len(p.keys))
	for i := 0; i < len(p.keys); i++ {
		key := p.keys[i]
		if p.health.parked(key, now) {
			parked = append(parked, key)
			continue
		}
		healthy = append(healthy, key)
	}
	if affinity != "" && len(healthy) > 1 {
		if entry, ok := p.affinity[affinity]; ok && now.Before(entry.expires) {
			for i, key := range healthy {
				if key == entry.key {
					copy(healthy[1:i+1], healthy[0:i])
					healthy[0] = key
					break
				}
			}
		}
	}
	return append(healthy, parked...)
}

// remember pins affinity to the credential that just served a request. The map
// stays bounded: expired entries are dropped first, then the oldest arbitrary
// entry if it is still full (map iteration order is random, which is fine for
// an eviction cache whose entries all have the same TTL).
func (p *keyPool) remember(affinity, key string, now time.Time) {
	if affinity == "" || key == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.affinity == nil {
		p.affinity = map[string]affinityEntry{}
	}
	if len(p.affinity) >= affinityMax {
		for k, e := range p.affinity {
			if !now.Before(e.expires) {
				delete(p.affinity, k)
			}
		}
		if len(p.affinity) >= affinityMax {
			for k := range p.affinity {
				delete(p.affinity, k)
				break
			}
		}
	}
	p.affinity[affinity] = affinityEntry{key: key, expires: now.Add(affinityTTL)}
}

// stickyKey reports the credential currently pinned for affinity, for tests and
// diagnostics.
func (p *keyPool) stickyKey(affinity string, now time.Time) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.affinity[affinity]
	if !ok || !now.Before(entry.expires) {
		return ""
	}
	return entry.key
}

// parked reports whether the credential is inside its cooldown window. It takes
// the health lock so health reads never race with ok/fail from another request.
func (b *healthBook) parked(key string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.state[key]
	return st != nil && !st.deadUntil.IsZero() && now.Before(st.deadUntil)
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
		out = append(out, p.health.snapshotOne(k, now))
	}
	return out
}

func (b *healthBook) snapshotOne(key string, now time.Time) keyHealth {
	b.mu.Lock()
	defer b.mu.Unlock()
	h := keyHealth{Fingerprint: fingerprint(key), Healthy: true}
	if st := b.state[key]; st != nil {
		h.Fails, h.OK = st.fails, st.ok
		if !st.deadUntil.IsZero() && now.Before(st.deadUntil) {
			h.Healthy = false
			h.ParkedForMS = st.deadUntil.Sub(now).Milliseconds()
			h.Reason = st.reason
		}
	}
	return h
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
	if pool, ok := s.pools[tenant.Name]; ok && sameKeys(pool.keys, keys) {
		// Same credentials: reuse the live health state across reloads. Comparing
		// only the count kept stale keys alive when a reload swapped a key for
		// another one of the same count.
		return pool
	}
	pool := newKeyPool(keys).withHealth(s.health)
	s.pools[tenant.Name] = pool
	return pool
}

// sameKeys reports whether two credential lists hold the same keys in the same
// order. Pools are rebuilt when a reload changes the list, while the shared
// health book keeps per-credential state.
func sameKeys(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
