// Package metrics exposes a small Prometheus-compatible registry. It avoids
// external dependencies so the shield runs as a single static binary.
package metrics

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type counter struct{ v atomic.Int64 }

func (c *counter) Add(n int64)  { c.v.Add(n) }
func (c *counter) Value() int64 { return c.v.Load() }

type Registry struct {
	mu       sync.RWMutex
	counters map[string]*counter
	histos   map[string]*Histogram
	gauges   map[string]*atomic.Int64
	start    time.Time
}

func New() *Registry {
	return &Registry{
		counters: map[string]*counter{},
		histos:   map[string]*Histogram{},
		gauges:   map[string]*atomic.Int64{},
		start:    time.Now(),
	}
}

type Histogram struct {
	mu       sync.Mutex
	bounds   []float64
	counts   []int64
	sum      float64
	observed int64
}

func (r *Registry) Histogram(name string, bounds []float64) *Histogram {
	r.mu.Lock()
	defer r.mu.Unlock()
	if h, ok := r.histos[name]; ok {
		return h
	}
	h := &Histogram{bounds: bounds, counts: make([]int64, len(bounds)+1)}
	r.histos[name] = h
	return h
}

func (h *Histogram) Observe(v float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sum += v
	h.observed++
	for i, bound := range h.bounds {
		if v <= bound {
			h.counts[i]++
			return
		}
	}
	h.counts[len(h.bounds)]++
}

// Counter returns (creating if needed) a labelled counter.
func (r *Registry) Counter(name string, labels map[string]string) *counter {
	key := name + labelString(labels)
	r.mu.RLock()
	c, ok := r.counters[key]
	r.mu.RUnlock()
	if ok {
		return c
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.counters[key]; ok {
		return c
	}
	c = &counter{}
	r.counters[key] = c
	return c
}

// Gauge returns (creating if needed) a gauge.
func (r *Registry) Gauge(name string, labels map[string]string) *atomic.Int64 {
	key := name + labelString(labels)
	r.mu.RLock()
	g, ok := r.gauges[key]
	r.mu.RUnlock()
	if ok {
		return g
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if g, ok := r.gauges[key]; ok {
		return g
	}
	g = &atomic.Int64{}
	r.gauges[key] = g
	return g
}

func labelString(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("{")
	for i, k := range keys {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(k)
		b.WriteString(`="`)
		b.WriteString(strings.ReplaceAll(labels[k], `"`, `\"`))
		b.WriteString(`"`)
	}
	b.WriteString("}")
	return b.String()
}

// WriteTo renders the registry in Prometheus text exposition format.
func (r *Registry) WriteTo(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	r.mu.RLock()
	defer r.mu.RUnlock()

	names := make([]string, 0, len(r.counters))
	for name := range r.counters {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(w, "# TYPE %s counter\n%s %d\n", baseName(name), name, r.counters[name].Value())
	}

	for name, g := range r.gauges {
		fmt.Fprintf(w, "# TYPE %s gauge\n%s %d\n", baseName(name), name, g.Load())
	}

	for name, h := range r.histos {
		h.mu.Lock()
		fmt.Fprintf(w, "# TYPE %s histogram\n", baseName(name))
		cumulative := int64(0)
		for i, bound := range h.bounds {
			cumulative += h.counts[i]
			fmt.Fprintf(w, "%s_bucket%s %d\n", baseName(name), labelString(map[string]string{"le": fmt.Sprintf("%g", bound)}), cumulative)
		}
		cumulative += h.counts[len(h.bounds)]
		fmt.Fprintf(w, "%s_bucket%s %d\n", baseName(name), labelString(map[string]string{"le": "+Inf"}), cumulative)
		fmt.Fprintf(w, "%s_sum%s %g\n", baseName(name), "", h.sum)
		fmt.Fprintf(w, "%s_count%s %d\n", baseName(name), "", h.observed)
		h.mu.Unlock()
	}

	fmt.Fprintf(w, "# TYPE turnshield_uptime_seconds gauge\nturnshield_uptime_seconds %d\n", int64(time.Since(r.start).Seconds()))
}

func baseName(name string) string {
	if i := strings.Index(name, "{"); i >= 0 {
		return name[:i]
	}
	return name
}
