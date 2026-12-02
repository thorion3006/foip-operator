package controller

import (
	"context"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	foipv2 "github.com/thorion3006/foip-operator/api/v2"
	"github.com/thorion3006/foip-operator/internal/engine"
	"github.com/thorion3006/foip-operator/internal/health"
	"github.com/thorion3006/foip-operator/internal/metrics"
)

// HealthLoop checks every eligible node of every FailoverAddress once per
// health interval and asks for a reconcile when a verdict changes. It runs on
// the leader only, next to the reconciler that consumes its verdicts.
type HealthLoop struct {
	Client  client.Reader
	Tracker *health.Tracker
	Prober  health.Prober
	// Trigger receives a FailoverAddress to reconcile.
	Trigger chan<- event.GenericEvent
	// Tick is the scheduling resolution (default 1s).
	Tick time.Duration
	Now  func() time.Time

	mu      sync.Mutex
	nextRun map[string]time.Time
}

// NeedLeaderElection implements manager.LeaderElectionRunnable.
func (h *HealthLoop) NeedLeaderElection() bool { return true }

// Start implements manager.Runnable.
func (h *HealthLoop) Start(ctx context.Context) error {
	tick := h.Tick
	if tick <= 0 {
		tick = time.Second
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			h.RunDue(ctx)
		}
	}
}

func (h *HealthLoop) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// RunDue checks every FailoverAddress whose interval elapsed.
func (h *HealthLoop) RunDue(ctx context.Context) {
	var list foipv2.FailoverAddressList
	if err := h.Client.List(ctx, &list); err != nil {
		logf.FromContext(ctx).Error(err, "Could not list FailoverAddresses")
		return
	}
	now := h.now()
	h.mu.Lock()
	if h.nextRun == nil {
		h.nextRun = map[string]time.Time{}
	}
	var due []*foipv2.FailoverAddress
	live := map[string]bool{}
	for i := range list.Items {
		fa := &list.Items[i]
		live[fa.Name] = true
		if fa.DeletionTimestamp != nil || now.Before(h.nextRun[fa.Name]) {
			continue
		}
		h.nextRun[fa.Name] = now.Add(time.Duration(max(fa.Spec.Health.IntervalSeconds, 1)) * time.Second)
		due = append(due, fa)
	}
	for name := range h.nextRun {
		if !live[name] {
			delete(h.nextRun, name)
			h.Tracker.Forget(name)
		}
	}
	h.mu.Unlock()

	var wg sync.WaitGroup
	for _, fa := range due {
		wg.Go(func() {
			if h.Check(ctx, fa) {
				select {
				case h.Trigger <- event.GenericEvent{Object: fa}:
				case <-ctx.Done():
				}
			}
		})
	}
	wg.Wait()
}

// Check runs one round of checks for fa and reports whether any verdict changed.
func (h *HealthLoop) Check(ctx context.Context, fa *foipv2.FailoverAddress) bool {
	log := logf.FromContext(ctx).WithValues("failoverAddress", fa.Name)
	now := h.now()
	v, err := observe(ctx, h.Client, fa, now)
	if err != nil {
		log.Error(err, "Could not observe nodes")
		return false
	}
	th := health.Thresholds{Success: int(fa.Spec.Health.SuccessThreshold), Failure: int(fa.Spec.Health.FailureThreshold)}
	results := make([]string, len(v.Nodes))
	var wg sync.WaitGroup
	for i, nv := range v.Nodes {
		wg.Go(func() { results[i] = h.checkNode(ctx, fa, nv, v.Services) })
	}
	trafficOK, trafficReason := true, ""
	if len(fa.Spec.TrafficProbes) > 0 {
		wg.Go(func() {
			for _, p := range fa.Spec.TrafficProbes {
				if err := h.Prober.Probe(ctx, p, fa.Spec.Address); err != nil {
					trafficOK, trafficReason = false, p.Name+": "+err.Error()
					return
				}
			}
		})
	}
	wg.Wait()

	changed := false
	keep := map[string]bool{}
	for i, nv := range v.Nodes {
		keep[nv.Node.Name] = true
		if h.Tracker.RecordNode(fa.Name, nv.Node.Name, results[i] == "", results[i], th, now) {
			changed = true
			verdict, _ := h.Tracker.NodeVerdict(fa.Name, nv.Node.Name)
			log.Info("Node verdict changed", "node", nv.Node.Name, "verdict", verdict, "reason", results[i])
		}
		verdict, _ := h.Tracker.NodeVerdict(fa.Name, nv.Node.Name)
		metrics.NodeHealthy.WithLabelValues(fa.Name, nv.Node.Name).Set(verdictValue(verdict))
	}
	h.Tracker.RetainNodes(fa.Name, keep)
	if fa.Status.Owner != "" && !keep[fa.Status.Owner] {
		// The owner stopped being eligible (deleted, annotation removed): decide now.
		changed = true
	}
	if len(fa.Spec.TrafficProbes) > 0 {
		if h.Tracker.RecordTraffic(fa.Name, trafficOK, trafficReason, th, now) {
			changed = true
			log.Info("Traffic verdict changed", "ok", trafficOK, "reason", trafficReason)
		}
		metrics.PublicProbeSuccess.WithLabelValues(fa.Name).Set(boolValue(trafficOK))
	}
	// During a transition every round matters.
	return changed || fa.Status.Transition != nil
}

// checkNode returns "" when the node passes, or the first failing check.
func (h *HealthLoop) checkNode(ctx context.Context, fa *foipv2.FailoverAddress, nv nodeView, services []*corev1.Service) string {
	if r := staticCheck(nv, services); r != "" {
		return r
	}
	if nv.IP == "" {
		if len(fa.Spec.Health.NodeProbes) > 0 || len(services) > 0 {
			return "NoNodeAddress"
		}
		return ""
	}
	if fa.Spec.Health.ServiceHealthCheck == nil || *fa.Spec.Health.ServiceHealthCheck {
		for _, s := range services {
			if s.Spec.ExternalTrafficPolicy != corev1.ServiceExternalTrafficPolicyLocal || s.Spec.HealthCheckNodePort == 0 {
				continue
			}
			if err := health.HealthCheckNodePort(ctx, h.Prober, nv.IP, s.Spec.HealthCheckNodePort); err != nil {
				return "HealthCheckNodePort " + serviceKey(s) + ": " + err.Error()
			}
		}
	}
	for _, p := range fa.Spec.Health.NodeProbes {
		if err := h.Prober.Probe(ctx, p, nv.IP); err != nil {
			return "Probe " + p.Name + ": " + err.Error()
		}
	}
	return ""
}

func verdictValue(v engine.Verdict) float64 {
	switch v {
	case engine.Healthy:
		return 1
	case engine.Failed:
		return 0
	default:
		return -1
	}
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
