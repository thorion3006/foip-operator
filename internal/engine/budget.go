package engine

import (
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Budget is the route rate budget of one FailoverAddress.
type Budget struct {
	Per5Min     int
	PerHour     int
	MinInterval time.Duration
}

// BudgetState is the outcome of a budget check.
type BudgetState struct {
	// Allowed is true when a route may be requested now.
	Allowed bool
	// NextAt is the earliest time a route may be requested (zero when Allowed).
	NextAt time.Time
	// Remaining5Min and RemainingHour are what is left in each window now.
	Remaining5Min int
	RemainingHour int
}

// PruneHistory drops route attempts older than one hour and returns them sorted as given.
func PruneHistory(history []metav1.Time, now time.Time) []metav1.Time {
	out := make([]metav1.Time, 0, len(history))
	for _, t := range history {
		if now.Sub(t.Time) < time.Hour {
			out = append(out, t)
		}
	}
	return out
}

// Check evaluates the budget against the route history and a provider-imposed earliest time.
func (b Budget) Check(history []metav1.Time, notBefore *metav1.Time, now time.Time) BudgetState {
	var in5, in60 []time.Time
	var last time.Time
	for _, h := range history {
		t := h.Time
		if now.Sub(t) < time.Hour {
			in60 = append(in60, t)
		}
		if now.Sub(t) < 5*time.Minute {
			in5 = append(in5, t)
		}
		if t.After(last) {
			last = t
		}
	}
	st := BudgetState{Remaining5Min: max(b.Per5Min-len(in5), 0), RemainingHour: max(b.PerHour-len(in60), 0)}
	next := now
	if notBefore != nil && notBefore.After(next) {
		next = notBefore.Time
	}
	if !last.IsZero() && last.Add(b.MinInterval).After(next) {
		next = last.Add(b.MinInterval)
	}
	// When a window is full, the oldest attempts in it must age out first.
	if len(in5) >= b.Per5Min && b.Per5Min > 0 {
		if t := oldestNeeded(in5, b.Per5Min).Add(5 * time.Minute); t.After(next) {
			next = t
		}
	}
	if len(in60) >= b.PerHour && b.PerHour > 0 {
		if t := oldestNeeded(in60, b.PerHour).Add(time.Hour); t.After(next) {
			next = t
		}
	}
	if !next.After(now) {
		st.Allowed = true
		return st
	}
	st.NextAt = next
	return st
}

// oldestNeeded returns the attempt that must leave the window so that one slot frees up.
func oldestNeeded(ts []time.Time, limit int) time.Time {
	sorted := slices.Clone(ts)
	slices.SortFunc(sorted, func(a, b time.Time) int { return a.Compare(b) })
	return sorted[len(sorted)-limit]
}
