// Package engine decides, from observations only, who should own a failover
// address and which single provider action (if any) to take next. It has no
// I/O, so every decision is table-testable.
package engine

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	foipv2 "github.com/thorion3006/foip-operator/api/v2"
)

// Verdict is the hysteresis-filtered health of a node.
type Verdict string

const (
	Healthy Verdict = "Healthy"
	Failed  Verdict = "Failed"
	Unknown Verdict = "Unknown"
)

const (
	// PrepareTimeout bounds how long the target agent has to report holding the address.
	PrepareTimeout = 60 * time.Second
	// SkipAfterFailure is how long a target that failed to prepare or route is skipped.
	SkipAfterFailure = 5 * time.Minute
	// SkipAfterRollback is how long a target that failed traffic verification is skipped.
	SkipAfterRollback = 10 * time.Minute
	// ReasonRollback is the transition reason of a rollback after failed verification.
	ReasonRollback = "Rollback"
)

// Candidate is one eligible node as observed now.
type Candidate struct {
	Name     string
	ServerID int64
	Verdict  Verdict
	// LocalEndpoints is the number of ready endpoints of bound Services on the node.
	LocalEndpoints int
	// Holding is true when the node's agent reports holding the address.
	Holding bool
	// AgentReady is true when the node's agent heartbeat is fresh.
	AgentReady bool
	// SkippedUntil excludes the node as a target until then.
	SkippedUntil time.Time
}

// Input is everything a decision depends on.
type Input struct {
	Now  time.Time
	Spec foipv2.FailoverAddressSpec
	// Status is the persisted status. It is not modified.
	Status foipv2.FailoverAddressStatus
	// Candidates are the eligible nodes. A node missing here is not eligible.
	Candidates []Candidate
	// ProviderKnown is false when the provider could not be read.
	ProviderKnown bool
	// ProviderServerID is the provider's current server, 0 when unrouted.
	ProviderServerID int64
	// TaskFailed is true when the in-flight route task ended in an error.
	TaskFailed bool
	// TrafficOK reports traffic-probe health: nil when there are no traffic probes
	// or no verdict yet, else true or false after the thresholds.
	TrafficOK *bool
	// RequireEndpoints is true when Services are bound: a target needs a local endpoint.
	RequireEndpoints bool
	// NewID returns a new transition ID.
	NewID func() string
}

// Event is a Kubernetes event to emit.
type Event struct {
	Warning bool
	Reason  string
	Message string
}

// Skip excludes a node as a target until a time.
type Skip struct {
	Node  string
	Until time.Time
}

// Decision is the outcome of Decide.
type Decision struct {
	// Status is the next status. Only the engine-owned fields are changed.
	Status foipv2.FailoverAddressStatus
	// RouteTo is set when a route to this server must be requested now, after Status is persisted.
	RouteTo int64
	// Blocked names why a needed failover cannot proceed ("budget", "no_candidate", "provider_error", "paused").
	Blocked string
	// FailoverReason is set when a transition starts.
	FailoverReason string
	Events         []Event
	Skips          []Skip
	// RequeueAfter asks for the next decision no later than this.
	RequeueAfter time.Duration
	// Budget is the budget state when it was evaluated.
	Budget *BudgetState
}

type decider struct {
	in   Input
	d    Decision
	st   *foipv2.FailoverAddressStatus
	byID map[int64]*Candidate
	byNm map[string]*Candidate
}

// Decide computes the next status and action.
func Decide(in Input) Decision {
	x := &decider{in: in, byID: map[int64]*Candidate{}, byNm: map[string]*Candidate{}}
	x.d.Status = *in.Status.DeepCopy()
	x.st = &x.d.Status
	for i := range in.Candidates {
		c := &in.Candidates[i]
		x.byNm[c.Name] = c
		if c.ServerID != 0 {
			x.byID[c.ServerID] = c
		}
	}
	x.st.RouteHistory = PruneHistory(x.st.RouteHistory, in.Now)
	if x.st.NextRouteAllowedAt != nil && !x.st.NextRouteAllowedAt.After(in.Now) {
		x.st.NextRouteAllowedAt = nil
	}
	x.decide()
	x.finish()
	return x.d
}

func (x *decider) now() metav1.Time { return metav1.NewTime(x.in.Now) }

func (x *decider) event(warning bool, reason, format string, args ...any) {
	x.d.Events = append(x.d.Events, Event{Warning: warning, Reason: reason, Message: fmt.Sprintf(format, args...)})
}

func (x *decider) requeue(d time.Duration) {
	if d <= 0 {
		d = time.Second
	}
	if x.d.RequeueAfter == 0 || d < x.d.RequeueAfter {
		x.d.RequeueAfter = d
	}
}

// providerNode maps the provider's server to an eligible node name ("" if none).
func (x *decider) providerNode() string {
	if c, ok := x.byID[x.in.ProviderServerID]; ok && x.in.ProviderServerID != 0 {
		return c.Name
	}
	return ""
}

func (x *decider) decide() {
	if x.in.Spec.Paused {
		x.paused()
		return
	}
	if x.st.Transition != nil {
		x.transition()
		return
	}
	x.steady()
}

func (x *decider) paused() {
	if x.st.Transition != nil {
		x.event(false, "TransitionCanceled", "Paused: canceled transition %s to %s", x.st.Transition.ID, x.st.Transition.To)
		x.st.Transition = nil
	}
	x.st.Phase = foipv2.PhasePaused
	x.d.Blocked = ""
	x.st.ReleaseAt = nil
	if !x.in.ProviderKnown {
		return
	}
	owner := x.providerNode()
	if owner != x.st.Owner {
		x.event(false, "OwnerChanged", "Paused: following the provider owner %q", owner)
	}
	x.st.Owner = owner
	x.st.Holders = nonEmpty(owner)
}

// steady handles the state without an in-flight transition.
func (x *decider) steady() {
	x.release()
	if !x.in.ProviderKnown {
		// Without the provider's view nothing is moved. Report what is known.
		if x.ownerFailed() {
			x.d.Blocked = "provider_error"
			x.st.Phase = foipv2.PhaseDegraded
		}
		x.requeue(10 * time.Second)
		return
	}
	if pn := x.providerNode(); pn != x.st.Owner {
		x.adopt(pn)
	}
	if !x.ownerFailed() {
		x.st.Phase = foipv2.PhaseReady
		if len(x.st.Holders) > 1 && x.st.ReleaseAt == nil {
			// Held dual after a failed verification: degraded until traffic recovers.
			x.st.Phase = foipv2.PhaseDegraded
		}
		if len(x.in.Spec.TrafficProbes) > 0 && x.in.TrafficOK != nil && !*x.in.TrafficOK {
			// The public path fails (for example after an accepted failed
			// verification): report it, but do not move a working owner for it.
			x.st.Phase = foipv2.PhaseDegraded
		}
		if x.st.Owner == "" {
			x.st.Phase = foipv2.PhasePending
		}
		return
	}
	x.startFailover()
}

// release drops non-owner holders once the release time passed, or arms the
// release when traffic recovered after a held dual ownership.
func (x *decider) release() {
	if len(x.st.Holders) > 1 && x.st.ReleaseAt == nil && x.in.TrafficOK != nil && *x.in.TrafficOK {
		x.st.ReleaseAt = ptrTime(x.in.Now.Add(seconds(x.in.Spec.ReleaseDelaySeconds)))
	}
	if x.st.ReleaseAt == nil {
		return
	}
	if x.in.Now.Before(x.st.ReleaseAt.Time) {
		x.requeue(x.st.ReleaseAt.Sub(x.in.Now))
		return
	}
	x.st.ReleaseAt = nil
	x.st.Holders = nonEmpty(x.st.Owner)
}

// adopt accepts the provider's owner, which changed without a transition of ours.
func (x *decider) adopt(pn string) {
	prev := x.st.Owner
	switch {
	case pn == "":
		if prev != "" || x.in.ProviderServerID != 0 {
			x.event(true, "ProviderOwnerUnknown", "Provider routes the address to server %d, which is not an eligible node", x.in.ProviderServerID)
		}
		x.st.Owner = ""
		return
	case prev == "":
		x.event(false, "OwnerAdopted", "Adopted %s, the provider's current owner", pn)
		x.st.Holders = union(x.st.Holders, pn)
	default:
		x.event(true, "ExternalRouteAdopted", "Provider owner changed from %s to %s outside the operator; adopted it", prev, pn)
		x.st.Holders = union(x.st.Holders, pn)
		x.st.ReleaseAt = ptrTime(x.in.Now.Add(seconds(x.in.Spec.ReleaseDelaySeconds)))
		x.requeue(seconds(x.in.Spec.ReleaseDelaySeconds))
	}
	x.st.Owner = pn
}

func (x *decider) ownerFailed() bool {
	if x.st.Owner == "" {
		return true
	}
	c, ok := x.byNm[x.st.Owner]
	return !ok || c.Verdict == Failed
}

// target picks the best Healthy node other than exclude.
func (x *decider) target(exclude string) *Candidate {
	var best []*Candidate
	for i := range x.in.Candidates {
		c := &x.in.Candidates[i]
		if c.Name == exclude || c.Verdict != Healthy || !c.AgentReady || c.ServerID == 0 {
			continue
		}
		if x.in.Now.Before(c.SkippedUntil) {
			continue
		}
		if x.in.RequireEndpoints && c.LocalEndpoints <= 0 {
			continue
		}
		best = append(best, c)
	}
	if len(best) == 0 {
		return nil
	}
	slices.SortFunc(best, func(a, b *Candidate) int {
		if n := cmp.Compare(b.LocalEndpoints, a.LocalEndpoints); n != 0 {
			return n
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return best[0]
}

func (x *decider) startFailover() {
	t := x.target(x.st.Owner)
	reason := "OwnerFailed"
	if x.st.Owner == "" {
		reason = "NoOwner"
	}
	if t == nil {
		x.d.Blocked = "no_candidate"
		x.st.Phase = foipv2.PhaseDegraded
		if x.st.Owner == "" {
			x.st.Phase = foipv2.PhasePending
		}
		x.requeue(10 * time.Second)
		return
	}
	id := x.in.NewID()
	x.st.Transition = &foipv2.Transition{ID: id, From: x.st.Owner, To: t.Name, Reason: reason, StartedAt: x.now()}
	x.st.Holders = union(x.st.Holders, t.Name)
	x.st.ReleaseAt = nil
	x.st.Phase = foipv2.PhasePreparing
	x.d.FailoverReason = reason
	if x.st.Owner == "" {
		x.event(true, "FailoverStarted", "Transition %s: routing to %s (no owner)", id, t.Name)
	} else {
		x.event(true, "FailoverStarted", "Transition %s: owner %s failed, moving to %s", id, x.st.Owner, t.Name)
	}
	x.requeue(time.Second)
}

func (x *decider) abort(reason, msg string) {
	t := x.st.Transition
	x.event(true, reason, "Transition %s to %s aborted: %s", t.ID, t.To, msg)
	x.d.Skips = append(x.d.Skips, Skip{Node: t.To, Until: x.in.Now.Add(SkipAfterFailure)})
	x.st.Transition = nil
	x.st.Holders = nonEmpty(x.st.Owner)
	x.st.ReleaseAt = nil
	x.st.Phase = foipv2.PhaseDegraded
	x.requeue(time.Second)
}

func (x *decider) transition() {
	t := x.st.Transition
	switch {
	case t.RoutedAt != nil:
		x.verifying()
	case t.RouteRequestedAt != nil:
		x.routing()
	default:
		x.preparing()
	}
}

func (x *decider) preparing() {
	t := x.st.Transition
	x.st.Phase = foipv2.PhasePreparing
	x.st.Holders = union(x.st.Holders, t.To)
	target, ok := x.byNm[t.To]
	if !ok || target.Verdict == Failed {
		x.abort("TransitionAborted", "target is no longer eligible or healthy")
		return
	}
	if x.in.ProviderKnown && x.providerNode() == t.To {
		// Already routed (for example by a restart after the request): verify.
		x.routed()
		return
	}
	if x.in.ProviderKnown && x.in.ProviderServerID != 0 && x.providerNode() != t.From {
		// Someone else routed it elsewhere while we prepared: adopt theirs.
		x.event(true, "TransitionSuperseded", "Transition %s superseded: provider now routes to server %d", t.ID, x.in.ProviderServerID)
		x.st.Transition = nil
		x.st.Holders = nonEmpty(x.st.Owner)
		x.steady()
		return
	}
	if !target.Holding {
		if x.in.Now.Sub(t.StartedAt.Time) > PrepareTimeout {
			x.abort("PrepareTimeout", "the target agent did not report holding the address")
			return
		}
		x.requeue(2 * time.Second)
		return
	}
	if target.Verdict != Healthy {
		// After a restart verdicts start Unknown. Never route before fresh checks
		// confirmed the target, rollback targets included.
		if x.in.Now.Sub(t.StartedAt.Time) > PrepareTimeout {
			x.abort("PrepareTimeout", "the target did not become healthy")
			return
		}
		x.requeue(2 * time.Second)
		return
	}
	if !x.in.ProviderKnown {
		x.d.Blocked = "provider_error"
		x.requeue(10 * time.Second)
		return
	}
	b := Budget{
		Per5Min:     int(x.in.Spec.Provider.MaxRoutesPer5Min),
		PerHour:     int(x.in.Spec.Provider.MaxRoutesPerHour),
		MinInterval: seconds(x.in.Spec.Provider.MinRouteIntervalSeconds),
	}
	bs := b.Check(x.st.RouteHistory, x.st.NextRouteAllowedAt, x.in.Now)
	x.d.Budget = &bs
	if !bs.Allowed {
		x.d.Blocked = "budget"
		x.requeue(bs.NextAt.Sub(x.in.Now))
		return
	}
	// Record the attempt before the call so a crash cannot lose budget accounting.
	x.st.RouteHistory = append(x.st.RouteHistory, x.now())
	t.RouteRequestedAt = ptrTime(x.in.Now)
	x.st.Phase = foipv2.PhaseRouting
	x.d.RouteTo = target.ServerID
	x.requeue(5 * time.Second)
}

func (x *decider) routing() {
	t := x.st.Transition
	x.st.Phase = foipv2.PhaseRouting
	if !x.in.ProviderKnown {
		x.requeue(10 * time.Second)
		return
	}
	switch pn := x.providerNode(); {
	case pn == t.To:
		x.routed()
		return
	case x.in.ProviderServerID != 0 && pn != t.From:
		// Someone else routed it while ours was in flight: adopt theirs.
		x.event(true, "TransitionSuperseded", "Transition %s superseded: provider now routes to server %d", t.ID, x.in.ProviderServerID)
		x.st.Transition = nil
		x.st.Holders = nonEmpty(x.st.Owner)
		x.steady()
		return
	}
	if x.in.TaskFailed {
		x.abort("RouteFailed", "the provider task failed")
		return
	}
	if x.in.Now.Sub(t.RouteRequestedAt.Time) > seconds(x.in.Spec.Provider.RouteTimeoutSeconds) {
		x.abort("RouteTimeout", "the provider did not report the new owner in time")
		return
	}
	x.requeue(10 * time.Second)
}

func (x *decider) routed() {
	t := x.st.Transition
	t.RoutedAt = ptrTime(x.in.Now)
	x.st.Owner = t.To
	x.st.Holders = union(nonEmpty(t.From), t.To)
	x.event(false, "Routed", "Transition %s: provider routes the address to %s", t.ID, t.To)
	if len(x.in.Spec.TrafficProbes) > 0 {
		// Input.TrafficOK was measured before the provider confirmed the route.
		// Verification needs fresh rounds against the new route.
		x.st.Phase = foipv2.PhaseVerifying
		x.requeue(2 * time.Second)
		return
	}
	x.verifying()
}

func (x *decider) verifying() {
	t := x.st.Transition
	if x.in.ProviderKnown && x.in.ProviderServerID != 0 && x.providerNode() != t.To {
		// The provider routes elsewhere since our route was confirmed: someone else
		// moved it. Adopt theirs; never roll back or hold over their route.
		x.event(true, "TransitionSuperseded", "Transition %s superseded: provider now routes to server %d", t.ID, x.in.ProviderServerID)
		x.st.Transition = nil
		x.steady()
		return
	}
	x.st.Phase = foipv2.PhaseVerifying
	x.st.Owner = t.To
	if x.in.TrafficOK == nil && len(x.in.Spec.TrafficProbes) > 0 && x.in.Now.Sub(t.RoutedAt.Time) <= seconds(x.in.Spec.VerifyTimeoutSeconds) {
		x.requeue(2 * time.Second)
		return
	}
	if len(x.in.Spec.TrafficProbes) == 0 || (x.in.TrafficOK != nil && *x.in.TrafficOK) {
		x.commit(true)
		return
	}
	if x.in.Now.Sub(t.RoutedAt.Time) <= seconds(x.in.Spec.VerifyTimeoutSeconds) {
		x.requeue(2 * time.Second)
		return
	}
	switch x.in.Spec.PostRouteFailurePolicy {
	case foipv2.Accept:
		x.event(true, "VerificationFailed", "Transition %s: traffic probes failed; accepted %s as owner", t.ID, t.To)
		x.commit(false)
	case foipv2.Rollback:
		// A failed rollback never starts another rollback, and a skipped node is
		// never a rollback target: both would bounce the route until the budget ran out.
		from, ok := x.byNm[t.From]
		if ok && t.From != "" && t.Reason != ReasonRollback && from.Verdict != Failed && from.AgentReady &&
			!from.SkippedUntil.After(x.in.Now) {
			x.event(true, "VerificationFailed", "Transition %s: traffic probes failed; rolling back to %s", t.ID, t.From)
			x.d.Skips = append(x.d.Skips, Skip{Node: t.To, Until: x.in.Now.Add(SkipAfterRollback)})
			id := x.in.NewID()
			x.st.Transition = &foipv2.Transition{ID: id, From: t.To, To: t.From, Reason: ReasonRollback, StartedAt: x.now()}
			x.d.FailoverReason = ReasonRollback
			x.preparing()
			return
		}
		fallthrough
	default:
		x.event(true, "VerificationFailed", "Transition %s: traffic probes failed; holding the address on %s and %s", t.ID, t.To, t.From)
		x.st.Transition = nil
		x.st.ReleaseAt = nil
		x.st.Phase = foipv2.PhaseDegraded
	}
}

func (x *decider) commit(ok bool) {
	t := x.st.Transition
	if ok {
		x.event(false, "FailoverCompleted", "Transition %s: %s owns the address", t.ID, t.To)
	}
	x.st.Transition = nil
	x.st.Owner = t.To
	delay := seconds(x.in.Spec.ReleaseDelaySeconds)
	if !ok {
		delay = 0
	}
	if len(x.st.Holders) > 1 {
		x.st.ReleaseAt = ptrTime(x.in.Now.Add(delay))
		x.requeue(delay)
	}
	x.st.Phase = foipv2.PhaseReady
	if !ok {
		x.st.Phase = foipv2.PhaseDegraded
	}
}

// finish sets the engine-owned conditions.
func (x *decider) finish() {
	ownerHealthy := metav1.ConditionUnknown
	reason, msg := "NoVerdict", "Not enough health checks yet"
	if x.st.Owner == "" {
		ownerHealthy, reason, msg = metav1.ConditionFalse, "NoOwner", "No node owns the address"
	} else if c, ok := x.byNm[x.st.Owner]; !ok {
		ownerHealthy, reason, msg = metav1.ConditionFalse, "NotEligible", "The owner is not an eligible node"
	} else if c.Verdict == Healthy {
		ownerHealthy, reason, msg = metav1.ConditionTrue, "Healthy", "The owner passes its health checks"
	} else if c.Verdict == Failed {
		ownerHealthy, reason, msg = metav1.ConditionFalse, "Failed", "The owner fails its health checks"
	}
	setCondition(x.st, foipv2.ConditionOwnerHealthy, ownerHealthy, reason, msg, x.in.Now)

	switch x.d.Blocked {
	case "budget":
		setCondition(x.st, foipv2.ConditionRouteBudgetAvailable, metav1.ConditionFalse, "Exhausted",
			fmt.Sprintf("Next route allowed at %s", x.d.Budget.NextAt.UTC().Format(time.RFC3339)), x.in.Now)
	default:
		setCondition(x.st, foipv2.ConditionRouteBudgetAvailable, metav1.ConditionTrue, "Available", "Routes can be requested", x.in.Now)
	}

	ready, rReason, rMsg := metav1.ConditionFalse, string(x.st.Phase), ""
	switch x.st.Phase {
	case foipv2.PhaseReady:
		ready, rMsg = metav1.ConditionTrue, fmt.Sprintf("%s owns the address", x.st.Owner)
	case foipv2.PhasePaused:
		ready, rMsg = metav1.ConditionTrue, "Paused; following the provider owner"
	case foipv2.PhaseDegraded:
		rMsg = "See the events and the OwnerHealthy and PublicPathHealthy conditions"
		if x.d.Blocked != "" {
			rMsg = "Failover blocked: " + x.d.Blocked
		}
	default:
		rMsg = "Transition in progress"
		if x.st.Phase == foipv2.PhasePending {
			rMsg = "Waiting for an owner"
		}
	}
	setCondition(x.st, foipv2.ConditionReady, ready, rReason, rMsg, x.in.Now)
}

func setCondition(st *foipv2.FailoverAddressStatus, typ string, status metav1.ConditionStatus, reason, msg string, now time.Time) {
	SetCondition(&st.Conditions, typ, status, reason, msg, now)
}

// SetCondition sets a condition, keeping LastTransitionTime when the status does not change.
func SetCondition(conds *[]metav1.Condition, typ string, status metav1.ConditionStatus, reason, msg string, now time.Time) {
	for i := range *conds {
		c := &(*conds)[i]
		if c.Type != typ {
			continue
		}
		if c.Status != status {
			c.LastTransitionTime = metav1.NewTime(now)
		}
		c.Status, c.Reason, c.Message = status, reason, msg
		return
	}
	*conds = append(*conds, metav1.Condition{Type: typ, Status: status, Reason: reason, Message: msg, LastTransitionTime: metav1.NewTime(now)})
}

func seconds(s int32) time.Duration { return time.Duration(s) * time.Second }

func ptrTime(t time.Time) *metav1.Time {
	m := metav1.NewTime(t)
	return &m
}

func nonEmpty(names ...string) []string {
	var out []string
	for _, n := range names {
		if n != "" {
			out = append(out, n)
		}
	}
	return out
}

func union(list []string, names ...string) []string {
	out := slices.Clone(list)
	for _, n := range names {
		if n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}
