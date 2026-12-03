package engine

import (
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	foipv2 "github.com/thorion3006/foip-operator/api/v2"
)

var t0 = time.Date(2026, 12, 2, 21, 0, 0, 0, time.UTC)

func spec() foipv2.FailoverAddressSpec {
	return foipv2.FailoverAddressSpec{
		Address: "192.0.2.10",
		Provider: foipv2.ProviderSpec{
			MaxRoutesPer5Min: 8, MaxRoutesPerHour: 16, MinRouteIntervalSeconds: 30, RouteTimeoutSeconds: 180,
		},
		PostRouteFailurePolicy: foipv2.HoldDualOwnership,
		VerifyTimeoutSeconds:   60,
		ReleaseDelaySeconds:    30,
	}
}

// A typical small cluster: three nodes, gateway endpoints spread over them.
func nodes() []Candidate {
	return []Candidate{
		{Name: "node-b", ServerID: 1, Verdict: Healthy, LocalEndpoints: 1, AgentReady: true},
		{Name: "node-a", ServerID: 2, Verdict: Healthy, LocalEndpoints: 1, AgentReady: true},
		{Name: "node-c", ServerID: 3, Verdict: Healthy, LocalEndpoints: 1, AgentReady: true},
	}
}

func input(st foipv2.FailoverAddressStatus, cands []Candidate, providerServer int64) Input {
	n := 0
	return Input{
		Now: t0, Spec: spec(), Status: st, Candidates: cands,
		ProviderKnown: true, ProviderServerID: providerServer, RequireEndpoints: true,
		NewID: func() string { n++; return "t" + string(rune('0'+n)) },
	}
}

func set(cands []Candidate, name string, f func(*Candidate)) []Candidate {
	for i := range cands {
		if cands[i].Name == name {
			f(&cands[i])
		}
	}
	return cands
}

func mt(t time.Time) *metav1.Time { m := metav1.NewTime(t); return &m }

func TestAdoptsProviderOwnerOnFirstReconcile(t *testing.T) {
	d := Decide(input(foipv2.FailoverAddressStatus{}, nodes(), 1))
	if d.Status.Owner != "node-b" || !slices.Equal(d.Status.Holders, []string{"node-b"}) {
		t.Fatalf("owner=%q holders=%v", d.Status.Owner, d.Status.Holders)
	}
	if d.RouteTo != 0 || d.Status.Transition != nil || d.Status.Phase != foipv2.PhaseReady {
		t.Fatalf("unexpected action %+v phase %s", d.RouteTo, d.Status.Phase)
	}
}

func TestHealthyOwnerIsKeptEvenIfOthersHaveMoreEndpoints(t *testing.T) {
	st := foipv2.FailoverAddressStatus{Owner: "node-b", Holders: []string{"node-b"}}
	cands := set(nodes(), "node-c", func(c *Candidate) { c.LocalEndpoints = 5 })
	d := Decide(input(st, cands, 1))
	if d.Status.Transition != nil || d.RouteTo != 0 {
		t.Fatal("a healthy owner must not be moved")
	}
}

func TestUnknownVerdictDoesNotMove(t *testing.T) {
	st := foipv2.FailoverAddressStatus{Owner: "node-b", Holders: []string{"node-b"}}
	cands := set(nodes(), "node-b", func(c *Candidate) { c.Verdict = Unknown })
	if d := Decide(input(st, cands, 1)); d.Status.Transition != nil {
		t.Fatal("no failover before a verdict")
	}
}

// The production incident behind v2: the owner had 0 local gateway endpoints.
// The health evaluation marks it Failed; the engine must move to a node with endpoints.
func TestOwnerWithoutEndpointsFailsOverToMostEndpoints(t *testing.T) {
	st := foipv2.FailoverAddressStatus{Owner: "node-b", Holders: []string{"node-b"}}
	cands := nodes()
	cands = set(cands, "node-b", func(c *Candidate) { c.Verdict, c.LocalEndpoints = Failed, 0 })
	cands = set(cands, "node-a", func(c *Candidate) { c.LocalEndpoints = 2 })
	d := Decide(input(st, cands, 1))
	tr := d.Status.Transition
	if tr == nil || tr.To != "node-a" || tr.From != "node-b" || tr.Reason != "OwnerFailed" {
		t.Fatalf("transition = %+v", tr)
	}
	if !slices.Equal(d.Status.Holders, []string{"node-a", "node-b"}) || d.Status.Phase != foipv2.PhasePreparing {
		t.Fatalf("holders=%v phase=%s", d.Status.Holders, d.Status.Phase)
	}
	if d.RouteTo != 0 {
		t.Fatal("must not route before the target holds the address")
	}
}

func TestNeverTargetsNodeWithoutEndpoints(t *testing.T) {
	st := foipv2.FailoverAddressStatus{Owner: "node-b", Holders: []string{"node-b"}}
	cands := nodes()
	for _, n := range []string{"node-b", "node-a", "node-c"} {
		cands = set(cands, n, func(c *Candidate) { c.LocalEndpoints = 0 })
	}
	cands = set(cands, "node-b", func(c *Candidate) { c.Verdict = Failed })
	d := Decide(input(st, cands, 1))
	if d.Status.Transition != nil || d.Blocked != "no_candidate" || d.Status.Phase != foipv2.PhaseDegraded {
		t.Fatalf("blocked=%q phase=%s transition=%+v", d.Blocked, d.Status.Phase, d.Status.Transition)
	}
	if !slices.Equal(d.Status.Holders, []string{"node-b"}) {
		t.Fatalf("holders must stay on the failed owner, got %v", d.Status.Holders)
	}
}

func TestSkipsUnreadyAgentsAndSkippedNodes(t *testing.T) {
	st := foipv2.FailoverAddressStatus{Owner: "node-b", Holders: []string{"node-b"}}
	cands := nodes()
	cands = set(cands, "node-b", func(c *Candidate) { c.Verdict = Failed })
	cands = set(cands, "node-a", func(c *Candidate) { c.AgentReady = false })
	cands = set(cands, "node-c", func(c *Candidate) { c.SkippedUntil = t0.Add(time.Minute) })
	if d := Decide(input(st, cands, 1)); d.Blocked != "no_candidate" {
		t.Fatalf("blocked=%q", d.Blocked)
	}
}

func preparing(holding bool) (foipv2.FailoverAddressStatus, []Candidate) {
	st := foipv2.FailoverAddressStatus{
		Owner: "node-b", Holders: []string{"node-a", "node-b"},
		Transition: &foipv2.Transition{ID: "t1", From: "node-b", To: "node-a", Reason: "OwnerFailed", StartedAt: metav1.NewTime(t0.Add(-5 * time.Second))},
	}
	cands := set(nodes(), "node-b", func(c *Candidate) { c.Verdict = Failed })
	cands = set(cands, "node-a", func(c *Candidate) { c.Holding = holding })
	return st, cands
}

func TestPreparingWaitsForTargetAgent(t *testing.T) {
	st, cands := preparing(false)
	d := Decide(input(st, cands, 1))
	if d.RouteTo != 0 || d.Status.Phase != foipv2.PhasePreparing {
		t.Fatalf("route=%d phase=%s", d.RouteTo, d.Status.Phase)
	}
}

func TestPrepareTimeoutAbortsAndSkips(t *testing.T) {
	st, cands := preparing(false)
	st.Transition.StartedAt = metav1.NewTime(t0.Add(-2 * time.Minute))
	d := Decide(input(st, cands, 1))
	if d.Status.Transition != nil || len(d.Skips) != 1 || d.Skips[0].Node != "node-a" {
		t.Fatalf("transition=%+v skips=%v", d.Status.Transition, d.Skips)
	}
	if !slices.Equal(d.Status.Holders, []string{"node-b"}) {
		t.Fatalf("holders=%v", d.Status.Holders)
	}
}

func TestRoutesOnceTargetHoldsAndRecordsBudgetFirst(t *testing.T) {
	st, cands := preparing(true)
	d := Decide(input(st, cands, 1))
	if d.RouteTo != 2 || d.Status.Phase != foipv2.PhaseRouting {
		t.Fatalf("route=%d phase=%s", d.RouteTo, d.Status.Phase)
	}
	if len(d.Status.RouteHistory) != 1 || d.Status.Transition.RouteRequestedAt == nil {
		t.Fatal("route attempt must be persisted with the decision")
	}
}

func TestBudgetExhaustedBlocks(t *testing.T) {
	st, cands := preparing(true)
	for i := range 8 {
		st.RouteHistory = append(st.RouteHistory, metav1.NewTime(t0.Add(-time.Duration(4*60-i)*time.Second)))
	}
	d := Decide(input(st, cands, 1))
	if d.RouteTo != 0 || d.Blocked != "budget" {
		t.Fatalf("route=%d blocked=%q", d.RouteTo, d.Blocked)
	}
	// The oldest attempt (4 min ago) leaves the 5 min window in 1 min.
	if d.RequeueAfter != time.Minute {
		t.Fatalf("requeue=%s", d.RequeueAfter)
	}
	c := findCond(d.Status.Conditions, foipv2.ConditionRouteBudgetAvailable)
	if c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("condition=%+v", c)
	}
}

func TestProviderRetryAfterBlocks(t *testing.T) {
	st, cands := preparing(true)
	st.NextRouteAllowedAt = mt(t0.Add(40 * time.Second))
	if d := Decide(input(st, cands, 1)); d.RouteTo != 0 || d.RequeueAfter != 40*time.Second {
		t.Fatalf("route=%d requeue=%s", d.RouteTo, d.RequeueAfter)
	}
}

func routingStatus() (foipv2.FailoverAddressStatus, []Candidate) {
	st, cands := preparing(true)
	st.Phase = foipv2.PhaseRouting
	st.Transition.RouteRequestedAt = mt(t0.Add(-10 * time.Second))
	st.RouteHistory = []metav1.Time{metav1.NewTime(t0.Add(-10 * time.Second))}
	return st, cands
}

func TestRoutedWithoutTrafficProbesCommits(t *testing.T) {
	st, cands := routingStatus()
	d := Decide(input(st, cands, 2))
	if d.Status.Owner != "node-a" || d.Status.Transition != nil || d.Status.Phase != foipv2.PhaseReady {
		t.Fatalf("owner=%q transition=%+v phase=%s", d.Status.Owner, d.Status.Transition, d.Status.Phase)
	}
	if d.Status.ReleaseAt == nil || !d.Status.ReleaseAt.Equal(mt(t0.Add(30*time.Second))) {
		t.Fatalf("releaseAt=%v", d.Status.ReleaseAt)
	}
	if !slices.Equal(d.Status.Holders, []string{"node-a", "node-b"}) {
		t.Fatalf("old owner must keep the address to drain, holders=%v", d.Status.Holders)
	}
}

func TestReleaseAfterDelay(t *testing.T) {
	st := foipv2.FailoverAddressStatus{Owner: "node-a", Holders: []string{"node-a", "node-b"}, ReleaseAt: mt(t0.Add(-time.Second))}
	d := Decide(input(st, nodes(), 2))
	if !slices.Equal(d.Status.Holders, []string{"node-a"}) || d.Status.ReleaseAt != nil {
		t.Fatalf("holders=%v", d.Status.Holders)
	}
}

func TestRoutingWaitsThenTimesOut(t *testing.T) {
	st, cands := routingStatus()
	if d := Decide(input(st, cands, 1)); d.Status.Transition == nil || d.Status.Phase != foipv2.PhaseRouting {
		t.Fatal("must keep waiting for the provider")
	}
	st.Transition.RouteRequestedAt = mt(t0.Add(-4 * time.Minute))
	d := Decide(input(st, cands, 1))
	if d.Status.Transition != nil || d.Status.Owner != "node-b" || d.Status.Phase != foipv2.PhaseDegraded {
		t.Fatalf("transition=%+v owner=%q", d.Status.Transition, d.Status.Owner)
	}
}

func TestRoutingTaskFailureAborts(t *testing.T) {
	st, cands := routingStatus()
	in := input(st, cands, 1)
	in.TaskFailed = true
	if d := Decide(in); d.Status.Transition != nil || len(d.Skips) != 1 {
		t.Fatal("failed task must abort and skip the target")
	}
}

func TestRestartAfterRouteRequestDoesNotRouteTwice(t *testing.T) {
	// Crash after the PATCH but before the task ID was saved: provider already reports the target.
	st, cands := routingStatus()
	st.Transition.RouteRequestedAt = nil
	st.RouteHistory = nil
	d := Decide(input(st, cands, 2))
	if d.RouteTo != 0 || d.Status.Owner != "node-a" {
		t.Fatalf("route=%d owner=%q", d.RouteTo, d.Status.Owner)
	}
}

func TestOutOfBandRouteIsAdopted(t *testing.T) {
	st := foipv2.FailoverAddressStatus{Owner: "node-b", Holders: []string{"node-b"}}
	d := Decide(input(st, nodes(), 3))
	if d.Status.Owner != "node-c" || !slices.Equal(d.Status.Holders, []string{"node-b", "node-c"}) || d.Status.ReleaseAt == nil {
		t.Fatalf("owner=%q holders=%v", d.Status.Owner, d.Status.Holders)
	}
	if d.Events[0].Reason != "ExternalRouteAdopted" {
		t.Fatalf("events=%v", d.Events)
	}
}

func TestRouteToForeignServerFailsOver(t *testing.T) {
	st := foipv2.FailoverAddressStatus{Owner: "node-b", Holders: []string{"node-b"}}
	d := Decide(input(st, nodes(), 99))
	if d.Status.Transition == nil || d.Status.Transition.Reason != "NoOwner" {
		t.Fatalf("transition=%+v", d.Status.Transition)
	}
}

func TestSupersededTransitionAdoptsProvider(t *testing.T) {
	st, cands := routingStatus()
	d := Decide(input(st, cands, 3))
	if d.Status.Transition != nil || d.Status.Owner != "node-c" {
		t.Fatalf("transition=%+v owner=%q", d.Status.Transition, d.Status.Owner)
	}
}

func TestPausedFollowsProvider(t *testing.T) {
	st, cands := routingStatus()
	in := input(st, cands, 3)
	in.Spec.Paused = true
	d := Decide(in)
	if d.Status.Transition != nil || d.Status.Owner != "node-c" || d.RouteTo != 0 || d.Status.Phase != foipv2.PhasePaused {
		t.Fatalf("%+v", d.Status)
	}
	if !slices.Equal(d.Status.Holders, []string{"node-c"}) {
		t.Fatalf("holders=%v", d.Status.Holders)
	}
}

func TestProviderUnknownChangesNothing(t *testing.T) {
	st := foipv2.FailoverAddressStatus{Owner: "node-b", Holders: []string{"node-b"}}
	cands := set(nodes(), "node-b", func(c *Candidate) { c.Verdict = Failed })
	in := input(st, cands, 0)
	in.ProviderKnown = false
	d := Decide(in)
	if d.Status.Transition != nil || d.Blocked != "provider_error" {
		t.Fatalf("blocked=%q", d.Blocked)
	}
}

func verifyingStatus(policy foipv2.PostRouteFailurePolicy, routedAgo time.Duration) Input {
	st, cands := routingStatus()
	st.Owner = "node-a"
	st.Transition.RoutedAt = mt(t0.Add(-routedAgo))
	in := input(st, cands, 2)
	in.Spec.TrafficProbes = []foipv2.Probe{{Name: "edge"}}
	in.Spec.PostRouteFailurePolicy = policy
	return in
}

func TestVerifyingWaitsForTraffic(t *testing.T) {
	in := verifyingStatus(foipv2.HoldDualOwnership, 10*time.Second)
	in.TrafficOK = new(false)
	if d := Decide(in); d.Status.Phase != foipv2.PhaseVerifying {
		t.Fatalf("phase=%s", d.Status.Phase)
	}
	in.TrafficOK = new(true)
	if d := Decide(in); d.Status.Phase != foipv2.PhaseReady || d.Status.Transition != nil {
		t.Fatalf("phase=%s", d.Status.Phase)
	}
}

func TestVerificationFailureHoldsDual(t *testing.T) {
	in := verifyingStatus(foipv2.HoldDualOwnership, 2*time.Minute)
	in.TrafficOK = new(false)
	d := Decide(in)
	if d.Status.Phase != foipv2.PhaseDegraded || len(d.Status.Holders) != 2 || d.Status.ReleaseAt != nil {
		t.Fatalf("%+v", d.Status)
	}
	// Traffic recovers later: release is armed.
	in2 := input(d.Status, in.Candidates, 2)
	in2.Spec.TrafficProbes = in.Spec.TrafficProbes
	in2.TrafficOK = new(true)
	d2 := Decide(in2)
	if d2.Status.ReleaseAt == nil || d2.Status.Phase != foipv2.PhaseReady {
		t.Fatalf("%+v", d2.Status)
	}
}

func TestVerificationFailureRollsBack(t *testing.T) {
	in := verifyingStatus(foipv2.Rollback, 2*time.Minute)
	in.Status.RouteHistory = []metav1.Time{metav1.NewTime(t0.Add(-2 * time.Minute))}
	in.TrafficOK = new(false)
	in.Candidates = set(in.Candidates, "node-b", func(c *Candidate) { c.Verdict, c.Holding = Healthy, true })
	d := Decide(in)
	tr := d.Status.Transition
	if tr == nil || tr.To != "node-b" || tr.Reason != "Rollback" || d.RouteTo != 1 {
		t.Fatalf("transition=%+v route=%d", tr, d.RouteTo)
	}
	if len(d.Skips) != 1 || d.Skips[0].Node != "node-a" {
		t.Fatalf("skips=%v", d.Skips)
	}
}

func TestVerificationFailureAccept(t *testing.T) {
	in := verifyingStatus(foipv2.Accept, 2*time.Minute)
	in.TrafficOK = new(false)
	d := Decide(in)
	if d.Status.Transition != nil || d.Status.Phase != foipv2.PhaseDegraded || d.Status.ReleaseAt == nil {
		t.Fatalf("%+v", d.Status)
	}
}

func TestNoOwnerRoutesToBestNode(t *testing.T) {
	d := Decide(input(foipv2.FailoverAddressStatus{}, nodes(), 0))
	if d.Status.Transition == nil || d.Status.Transition.To != "node-a" {
		t.Fatalf("transition=%+v", d.Status.Transition)
	}
}

func findCond(cs []metav1.Condition, typ string) *metav1.Condition {
	for i := range cs {
		if cs[i].Type == typ {
			return &cs[i]
		}
	}
	return nil
}

func TestBudgetWindows(t *testing.T) {
	b := Budget{Per5Min: 2, PerHour: 3, MinInterval: 30 * time.Second}
	h := func(ago ...time.Duration) []metav1.Time {
		out := make([]metav1.Time, 0, len(ago))
		for _, a := range ago {
			out = append(out, metav1.NewTime(t0.Add(-a)))
		}
		return out
	}
	cases := []struct {
		name    string
		history []metav1.Time
		allowed bool
		next    time.Duration
	}{
		{"empty", nil, true, 0},
		{"min interval", h(10 * time.Second), false, 20 * time.Second},
		{"5m full", h(time.Minute, 2*time.Minute), false, 3 * time.Minute},
		{"hour full", h(10*time.Minute, 20*time.Minute, 50*time.Minute), false, 10 * time.Minute},
		{"old attempts ignored", h(2 * time.Hour), true, 0},
	}
	for _, c := range cases {
		s := b.Check(c.history, nil, t0)
		if s.Allowed != c.allowed || (!c.allowed && s.NextAt.Sub(t0) != c.next) {
			t.Errorf("%s: allowed=%v next=%s", c.name, s.Allowed, s.NextAt.Sub(t0))
		}
	}
}

// A traffic verdict measured before the provider confirmed the route must not
// commit the transition: verification needs fresh rounds against the new route.
func TestRoutedWithTrafficProbesWaitsForFreshVerdict(t *testing.T) {
	st, cands := routingStatus()
	in := input(st, cands, 2)
	in.Spec.TrafficProbes = []foipv2.Probe{{Name: "edge"}}
	in.TrafficOK = new(true)
	d := Decide(in)
	if d.Status.Transition == nil || d.Status.Transition.RoutedAt == nil || d.Status.Phase != foipv2.PhaseVerifying {
		t.Fatalf("transition=%+v phase=%s", d.Status.Transition, d.Status.Phase)
	}
	if !slices.Equal(d.Status.Holders, []string{"node-a", "node-b"}) || d.Status.ReleaseAt != nil {
		t.Fatalf("holders=%v releaseAt=%v", d.Status.Holders, d.Status.ReleaseAt)
	}
}

// After a controller restart verdicts start Unknown: a holding target must not
// be routed to before fresh checks confirmed it.
func TestPreparingWaitsForHealthyVerdict(t *testing.T) {
	st, cands := preparing(true)
	cands = set(cands, "node-a", func(c *Candidate) { c.Verdict = Unknown })
	d := Decide(input(st, cands, 1))
	if d.RouteTo != 0 || d.Status.Phase != foipv2.PhasePreparing || d.Status.Transition == nil {
		t.Fatalf("route=%d phase=%s", d.RouteTo, d.Status.Phase)
	}
	st.Transition.StartedAt = metav1.NewTime(t0.Add(-2 * time.Minute))
	if d := Decide(input(st, cands, 1)); d.RouteTo != 0 || d.Status.Transition != nil {
		t.Fatalf("want PrepareTimeout abort, route=%d transition=%+v", d.RouteTo, d.Status.Transition)
	}
}

// An out-of-band route during verification is adopted, not rolled back over.
func TestVerifyingAdoptsOutOfBandRoute(t *testing.T) {
	in := verifyingStatus(foipv2.Rollback, 2*time.Minute)
	in.TrafficOK = new(false)
	in.ProviderServerID = 3 // node-c
	d := Decide(in)
	if d.RouteTo != 0 || d.Status.Transition != nil || d.Status.Owner != "node-c" {
		t.Fatalf("route=%d transition=%+v owner=%q", d.RouteTo, d.Status.Transition, d.Status.Owner)
	}
	if !slices.Contains(d.Status.Holders, "node-c") {
		t.Fatalf("holders=%v", d.Status.Holders)
	}
}

// A failed rollback, or a rollback to a skipped node, holds dual ownership
// instead of bouncing the route between the two nodes.
func TestRollbackDoesNotPingPong(t *testing.T) {
	for name, mod := range map[string]func(*Input){
		"rollback of a rollback": func(in *Input) { in.Status.Transition.Reason = "Rollback" },
		"skipped rollback target": func(in *Input) {
			in.Candidates = set(in.Candidates, "node-b", func(c *Candidate) { c.SkippedUntil = t0.Add(time.Minute) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := verifyingStatus(foipv2.Rollback, 2*time.Minute)
			in.TrafficOK = new(false)
			in.Candidates = set(in.Candidates, "node-b", func(c *Candidate) { c.Verdict, c.Holding = Healthy, true })
			mod(&in)
			d := Decide(in)
			if d.RouteTo != 0 || d.Status.Transition != nil || d.Status.Phase != foipv2.PhaseDegraded {
				t.Fatalf("route=%d transition=%+v phase=%s", d.RouteTo, d.Status.Transition, d.Status.Phase)
			}
		})
	}
}

// After an accepted failed verification the public path still fails: the
// address stays Degraded (Ready=False) and is not moved again.
func TestFailingTrafficKeepsDegradedWithoutRouting(t *testing.T) {
	st := foipv2.FailoverAddressStatus{Owner: "node-a", Holders: []string{"node-a"}}
	in := input(st, nodes(), 2)
	in.Spec.TrafficProbes = []foipv2.Probe{{Name: "edge"}}
	in.TrafficOK = new(false)
	d := Decide(in)
	if d.RouteTo != 0 || d.Status.Transition != nil || d.Status.Phase != foipv2.PhaseDegraded {
		t.Fatalf("route=%d transition=%+v phase=%s", d.RouteTo, d.Status.Transition, d.Status.Phase)
	}
	if c := findCond(d.Status.Conditions, foipv2.ConditionReady); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("ready=%+v", c)
	}
}

// A manual route elsewhere while a transition prepares is adopted, not overwritten.
func TestPreparingAdoptsOutOfBandRoute(t *testing.T) {
	st, cands := preparing(true)
	d := Decide(input(st, cands, 3)) // provider now routes to node-c
	if d.RouteTo != 0 || d.Status.Transition != nil || d.Status.Owner != "node-c" {
		t.Fatalf("route=%d transition=%+v owner=%q", d.RouteTo, d.Status.Transition, d.Status.Owner)
	}
}
