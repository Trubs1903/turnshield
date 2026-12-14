package server

import (
	"sort"
	"sync"
)

// latencyWindow keeps the most recent samples of one timing phase per tenant so
// the dashboard and /admin/stats can report p50/p95 instead of a bare average.
// A bounded ring keeps memory flat no matter how long the process runs.
type latencyWindow struct {
	mu      sync.Mutex
	samples []int64
	next    int
	max     int
}

const defaultWindowSize = 200

func newLatencyWindow(size int) *latencyWindow {
	if size <= 0 {
		size = defaultWindowSize
	}
	return &latencyWindow{samples: make([]int64, 0, size), max: size}
}

// Add records one sample in milliseconds.
func (w *latencyWindow) Add(ms int64) {
	if w == nil {
		return
	}
	if ms < 0 {
		ms = 0
	}
	w.mu.Lock()
	if len(w.samples) < w.max {
		w.samples = append(w.samples, ms)
	} else {
		w.samples[w.next] = ms
		w.next = (w.next + 1) % w.max
	}
	w.mu.Unlock()
}

// LatencySummary is the JSON shape shown by /admin/stats and the dashboard.
type LatencySummary struct {
	Samples int64 `json:"samples"`
	P50     int64 `json:"p50_ms"`
	P95     int64 `json:"p95_ms"`
	Max     int64 `json:"max_ms"`
}

// Summary computes p50, p95 and the maximum over the current window.
func (w *latencyWindow) Summary() LatencySummary {
	if w == nil {
		return LatencySummary{}
	}
	w.mu.Lock()
	values := make([]int64, len(w.samples))
	copy(values, w.samples)
	w.mu.Unlock()
	if len(values) == 0 {
		return LatencySummary{}
	}
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	return LatencySummary{
		Samples: int64(len(values)),
		P50:     percentile(values, 0.50),
		P95:     percentile(values, 0.95),
		Max:     values[len(values)-1],
	}
}

// percentile uses the nearest-rank method, which is what operators expect from a
// p95 over a small sample: an actual observed value, never an interpolation.
func percentile(sorted []int64, q float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(q*float64(len(sorted)) + 0.999999)
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}
