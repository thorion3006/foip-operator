package health

import (
	"sync"
	"time"

	"github.com/thorion3006/foip-operator/internal/engine"
)

// Thresholds are the hysteresis settings of one FailoverAddress.
type Thresholds struct {
	Success int
	Failure int
}

type counter struct {
	successes int
	failures  int
	verdict   engine.Verdict
	reason    string
	checkedAt time.Time
	// since is when the first round of this counter started.
	since time.Time
}

// record updates the counter and returns true when the verdict changed.
func (c *counter) record(ok bool, reason string, th Thresholds, now time.Time) bool {
	c.checkedAt = now
	before := c.verdict
	if ok {
		c.successes++
		c.failures = 0
		c.reason = ""
		if c.successes >= max(th.Success, 1) {
			c.verdict = engine.Healthy
		}
	} else {
		c.failures++
		c.successes = 0
		c.reason = reason
		if c.failures >= max(th.Failure, 1) {
			c.verdict = engine.Failed
		}
	}
	if c.verdict == "" {
		c.verdict = engine.Unknown
	}
	return before != c.verdict && before != ""
}

// Tracker keeps verdicts in memory. Verdicts are deliberately not persisted:
// after a leader change nothing is moved until fresh checks produced a verdict.
type Tracker struct {
	mu      sync.Mutex
	nodes   map[string]map[string]*counter // address -> node -> counter
	traffic map[string]*counter            // address -> counter
	skips   map[string]map[string]time.Time
}

// NewTracker returns an empty tracker.
func NewTracker() *Tracker {
	return &Tracker{nodes: map[string]map[string]*counter{}, traffic: map[string]*counter{}, skips: map[string]map[string]time.Time{}}
}

// RecordNode records one node check and reports whether the verdict changed.
func (t *Tracker) RecordNode(address, node string, ok bool, reason string, th Thresholds, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	m := t.nodes[address]
	if m == nil {
		m = map[string]*counter{}
		t.nodes[address] = m
	}
	c := m[node]
	if c == nil {
		c = &counter{}
		m[node] = c
	}
	return c.record(ok, reason, th, now)
}

// NodeVerdict returns the verdict and last failure reason of a node.
func (t *Tracker) NodeVerdict(address, node string) (engine.Verdict, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c := t.nodes[address][node]; c != nil {
		return c.verdict, c.reason
	}
	return engine.Unknown, ""
}

// RetainNodes drops counters of nodes that are no longer eligible.
func (t *Tracker) RetainNodes(address string, keep map[string]bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for n := range t.nodes[address] {
		if !keep[n] {
			delete(t.nodes[address], n)
		}
	}
}

// RecordTraffic records one traffic-probe round and reports whether the verdict changed.
func (t *Tracker) RecordTraffic(address string, ok bool, reason string, th Thresholds, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.traffic[address]
	if c == nil {
		c = &counter{since: now}
		t.traffic[address] = c
	}
	return c.record(ok, reason, th, now)
}

// TrafficOK returns nil until there is a verdict.
func (t *Tracker) TrafficOK(address string) (*bool, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.traffic[address]
	if c == nil || c.verdict == engine.Unknown || c.verdict == "" {
		return nil, ""
	}
	ok := c.verdict == engine.Healthy
	return &ok, c.reason
}

// TrafficOKSince is TrafficOK, but only counts rounds that started after since.
// A verdict built partly from older rounds is dropped, so the next rounds start
// a fresh count. Verification after a route uses it, so rounds that ran against
// the old route can never confirm the new one.
func (t *Tracker) TrafficOKSince(address string, since time.Time) (*bool, string) {
	t.mu.Lock()
	c := t.traffic[address]
	if c != nil && !c.since.After(since) {
		delete(t.traffic, address)
	}
	t.mu.Unlock()
	return t.TrafficOK(address)
}

// ResetTraffic clears the traffic verdict, so verification after a route starts fresh.
func (t *Tracker) ResetTraffic(address string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.traffic, address)
}

// Skip excludes a node as a target until a time.
func (t *Tracker) Skip(address, node string, until time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.skips[address] == nil {
		t.skips[address] = map[string]time.Time{}
	}
	t.skips[address][node] = until
}

// SkippedUntil returns the time until which a node is skipped.
func (t *Tracker) SkippedUntil(address, node string) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.skips[address][node]
}

// Forget drops all state of an address.
func (t *Tracker) Forget(address string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.nodes, address)
	delete(t.traffic, address)
	delete(t.skips, address)
}
