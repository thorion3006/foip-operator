// Package metrics defines the operator's Prometheus metrics. Labels are object
// names, never IP addresses, to keep cardinality bounded.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// addressLabel is the FailoverAddress name label.
const addressLabel = "failoveraddress"

var (
	OwnerInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "foip_owner_info", Help: "1 for the node that currently owns the failover address.",
	}, []string{addressLabel, "node"})
	OwnerLocalEndpoints = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "foip_owner_local_endpoints", Help: "Ready local endpoints of the bound Services on the owner (-1 when no Services are bound).",
	}, []string{addressLabel})
	NodeHealthy = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "foip_node_healthy", Help: "Node verdict per failover address: 1 Healthy, 0 Failed, -1 Unknown.",
	}, []string{addressLabel, "node"})
	PublicProbeSuccess = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "foip_public_probe_success", Help: "1 when the last traffic-probe round through the failover address passed.",
	}, []string{addressLabel})
	Failovers = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "foip_failovers_total", Help: "Route transitions started, by reason.",
	}, []string{addressLabel, "reason"})
	FailoverBlocked = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "foip_failover_blocked_total", Help: "Reconciles where a needed failover could not proceed, by reason.",
	}, []string{addressLabel, "reason"})
	RouteBudgetRemaining = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "foip_route_budget_remaining", Help: "Route requests left in the window.",
	}, []string{addressLabel, "window"})
	ProviderRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "foip_provider_requests_total", Help: "Provider API requests by operation and result.",
	}, []string{"operation", "result"})
	ProviderTokenLastSuccess = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "foip_provider_token_last_success_timestamp_seconds", Help: "Unix time of the last successful token refresh per credentials Secret.",
	}, []string{"secret"})
	AgentAddressOperations = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "foip_agent_address_operations_total", Help: "Agent address changes by operation and result.",
	}, []string{"operation", "result"})
	AgentHeartbeat = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "foip_agent_heartbeat_timestamp_seconds", Help: "Unix time of the agent's last successful heartbeat.",
	})
)

// RegisterController registers the controller metrics.
func RegisterController() {
	crmetrics.Registry.MustRegister(OwnerInfo, OwnerLocalEndpoints, NodeHealthy, PublicProbeSuccess,
		Failovers, FailoverBlocked, RouteBudgetRemaining, ProviderRequests, ProviderTokenLastSuccess)
}

// RegisterAgent registers the agent metrics.
func RegisterAgent() {
	crmetrics.Registry.MustRegister(AgentAddressOperations, AgentHeartbeat)
}

// Forget drops all series of a deleted FailoverAddress.
func Forget(name string) {
	l := prometheus.Labels{addressLabel: name}
	for _, v := range []*prometheus.GaugeVec{OwnerInfo, OwnerLocalEndpoints, NodeHealthy, PublicProbeSuccess, RouteBudgetRemaining} {
		v.DeletePartialMatch(l)
	}
	Failovers.DeletePartialMatch(l)
	FailoverBlocked.DeletePartialMatch(l)
}
