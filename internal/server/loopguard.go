package server

import (
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// allowLocalRequest is the local loop guard. XingChi refuses a request that
// arrives byte-identical in quick succession (request_loop_detected), so sending
// the same payload a fourth time inside the window only confirms the pattern the
// relay is looking for. When the tenant opts in, identical payloads are counted
// and the request is refused locally with a Retry-After instead of burning the
// account. It is off by default (LoopGuardRequests == 0) because legitimate
// clients can repeat a small identical request.
func (s *Server) allowLocalRequest(tenantName string, threshold int, window time.Duration, payload []byte, now time.Time) (bool, time.Duration) {
	if threshold <= 0 {
		return true, 0
	}
	if threshold > 10000 {
		threshold = 10000
	}
	if window <= 0 {
		window = 10 * time.Second
	}
	sum := sha256.Sum256(payload)
	fp := hex.EncodeToString(sum[:12])
	s.loopMu.Lock()
	defer s.loopMu.Unlock()
	if s.loopSeen == nil {
		s.loopSeen = map[string]map[string][]time.Time{}
	}
	byTenant := s.loopSeen[tenantName]
	if byTenant == nil {
		byTenant = map[string][]time.Time{}
		s.loopSeen[tenantName] = byTenant
	}
	if _, tracked := byTenant[fp]; !tracked && len(byTenant) >= 1024 {
		// A flood of distinct payloads must not grow the table without bound;
		// untracked one-off payloads cannot be loops anyway.
		return true, 0
	}
	cutoff := now.Add(-window)
	prev := byTenant[fp]
	stamps := make([]time.Time, 0, len(prev)+1)
	for _, ts := range prev {
		if ts.After(cutoff) {
			stamps = append(stamps, ts)
		}
	}
	if len(stamps) >= threshold {
		// Keep the collected stamps so the refusal does not reset the window.
		byTenant[fp] = stamps
		retry := window
		if len(stamps) > 0 {
			if wait := stamps[len(stamps)-1].Add(window).Sub(now); wait > 0 && wait < retry {
				retry = wait
			}
		}
		return false, retry
	}
	stamps = append(stamps, now)
	byTenant[fp] = stamps
	// Bound the per-tenant map: drop fingerprints whose newest stamp is outside
	// the window once it grows past a few hundred entries.
	if len(byTenant) > 256 {
		for key, list := range byTenant {
			if len(list) == 0 || !list[len(list)-1].After(cutoff) {
				delete(byTenant, key)
			}
		}
	}
	return true, 0
}
