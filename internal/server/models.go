package server

import (
	"strings"
	"time"

	"github.com/local/turnshield/internal/config"
)

// modelParkedKey scopes a parked model to its tenant: the relay roster is a
// per-account-group fact, so one tenant learning a model is gone must not hide
// it from another group that still serves it.
func modelParkedKey(tenant, model string) string { return tenant + "|" + model }

// modelParked reports whether a model the relay refused as unknown should be
// skipped right now.
func (s *Server) modelParked(tenant, model string, now time.Time) bool {
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	until, ok := s.modelParkedUntil[modelParkedKey(tenant, model)]
	return ok && now.Before(until)
}

// parkModel remembers that the relay refused a model as unknown, so the next
// requests try the next fallback model straight away instead of paying the 404
// again. The entry expires after the tenant's park window.
func (s *Server) parkModel(tenant, model string, d time.Duration, now time.Time) {
	if d <= 0 {
		d = 5 * time.Minute
	}
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	if s.modelParkedUntil == nil {
		s.modelParkedUntil = map[string]time.Time{}
	}
	if len(s.modelParkedUntil) >= 512 {
		for k, until := range s.modelParkedUntil {
			if !now.Before(until) {
				delete(s.modelParkedUntil, k)
			}
		}
	}
	// Client-chosen model names must not grow this map without bound.
	if len(s.modelParkedUntil) >= 1024 {
		return
	}
	s.modelParkedUntil[modelParkedKey(tenant, model)] = now.Add(d)
}

// clearParkedModel forgets a parked model after it served a request.
func (s *Server) clearParkedModel(tenant, model string) {
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	delete(s.modelParkedUntil, modelParkedKey(tenant, model))
}

// modelChainFor returns the ordered models to try for this request, skipping
// models the relay recently refused as unknown. When every candidate is parked
// the full chain is returned so a request still has a chance after the roster
// comes back.
func (s *Server) modelChainFor(tenant *config.Tenant, requested string, now time.Time) []string {
	full := tenant.ModelChain(requested)
	if len(full) == 0 {
		return full
	}
	live := make([]string, 0, len(full))
	for _, m := range full {
		if !s.modelParked(tenant.Name, m, now) {
			live = append(live, m)
		}
	}
	if len(live) == 0 {
		return full
	}
	return live
}

// modelMissingBody reports whether an upstream error says the requested model is
// not served by this account. XingChi words it as model_not_found and
// "Model X is not supported by any configured account in this group".
func modelMissingBody(body []byte) bool {
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "model_not_found") ||
		strings.Contains(lower, "not supported by any configured account") ||
		strings.Contains(lower, "model not found")
}
