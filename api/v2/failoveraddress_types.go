package v2

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// ServerIDAnnotation on a Node holds its netcup server ID. Only annotated nodes are eligible.
	ServerIDAnnotation = "foip.noshoes.xyz/server-id"
	// MACAnnotation on a Node selects the interface that holds failover addresses.
	// Without it the agent uses the interface of the default route.
	MACAnnotation = "foip.noshoes.xyz/primary-mac"
	// AddressAnnotation on a Service binds it to a FailoverAddress by name.
	AddressAnnotation = "foip.noshoes.xyz/address"
	// LoadBalancerClass is the Service loadBalancerClass this operator implements.
	LoadBalancerClass = "foip.noshoes.xyz/netcup"
	// Finalizer releases the address on every node before a FailoverAddress is deleted.
	Finalizer = "foip.noshoes.xyz/release"
)

// PostRouteFailurePolicy decides what happens when traffic probes fail after a route.
// +kubebuilder:validation:Enum=HoldDualOwnership;Rollback;Accept
type PostRouteFailurePolicy string

const (
	// HoldDualOwnership keeps the address on the old and the new owner and reports Degraded
	// until traffic probes pass.
	HoldDualOwnership PostRouteFailurePolicy = "HoldDualOwnership"
	// Rollback routes back to the previous owner if it is Healthy and the budget allows.
	Rollback PostRouteFailurePolicy = "Rollback"
	// Accept releases the old owner and reports Degraded.
	Accept PostRouteFailurePolicy = "Accept"
)

// Phase is the summarized state of a FailoverAddress.
// +kubebuilder:validation:Enum=Pending;Ready;Preparing;Routing;Verifying;Degraded;Paused
type Phase string

const (
	PhasePending   Phase = "Pending"
	PhaseReady     Phase = "Ready"
	PhasePreparing Phase = "Preparing"
	PhaseRouting   Phase = "Routing"
	PhaseVerifying Phase = "Verifying"
	PhaseDegraded  Phase = "Degraded"
	PhasePaused    Phase = "Paused"
)

// Condition types.
const (
	ConditionReady                = "Ready"
	ConditionOwnerHealthy         = "OwnerHealthy"
	ConditionProviderSynced       = "ProviderSynced"
	ConditionPublicPathHealthy    = "PublicPathHealthy"
	ConditionRouteBudgetAvailable = "RouteBudgetAvailable"
	ConditionEndpointCoverage     = "EndpointCoverage"
)

// NetcupProvider configures the netcup SCP REST API.
type NetcupProvider struct {
	// CredentialsSecret names a Secret in the operator namespace with the keys
	// userId and refreshToken (see cmd/netcup-auth).
	// +kubebuilder:validation:MinLength=1
	CredentialsSecret string `json:"credentialsSecret"`
}

// ProviderSpec configures the routing provider and its rate budget.
type ProviderSpec struct {
	// +required
	Netcup NetcupProvider `json:"netcup"`

	// MaxRoutesPer5Min caps route requests in any 5 minute window. netcup allows 10 per account.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	// +kubebuilder:default=8
	// +optional
	MaxRoutesPer5Min int32 `json:"maxRoutesPer5Min,omitempty"`

	// MaxRoutesPerHour caps route requests in any 60 minute window. netcup allows 20 per account.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=20
	// +kubebuilder:default=16
	// +optional
	MaxRoutesPerHour int32 `json:"maxRoutesPerHour,omitempty"`

	// MinRouteIntervalSeconds is the minimum time between two route requests for this address.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=30
	// +optional
	MinRouteIntervalSeconds int32 `json:"minRouteIntervalSeconds,omitempty"`

	// SyncSeconds is how often the provider owner is re-read in steady state.
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:default=60
	// +optional
	SyncSeconds int32 `json:"syncSeconds,omitempty"`

	// RouteTimeoutSeconds bounds how long a route may take to show up at the provider.
	// +kubebuilder:validation:Minimum=30
	// +kubebuilder:default=180
	// +optional
	RouteTimeoutSeconds int32 `json:"routeTimeoutSeconds,omitempty"`
}

// ServiceReference names a Service.
type ServiceReference struct {
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// HTTPProbe performs an HTTP(S) GET.
type HTTPProbe struct {
	// +kubebuilder:validation:Enum=HTTP;HTTPS
	// +kubebuilder:default=HTTP
	// +optional
	Scheme string `json:"scheme,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// +kubebuilder:default="/"
	// +optional
	Path string `json:"path,omitempty"`
	// Host sets the Host header. For HTTPS it is also the SNI and verified name unless ServerName is set.
	// +optional
	Host string `json:"host,omitempty"`
	// ServerName overrides the TLS SNI and the verified certificate name.
	// +optional
	ServerName string `json:"serverName,omitempty"`
	// +optional
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`
	// ExpectedStatusMin and ExpectedStatusMax bound the accepted status codes (default 200-399).
	// +kubebuilder:validation:Minimum=100
	// +kubebuilder:validation:Maximum=599
	// +optional
	ExpectedStatusMin int32 `json:"expectedStatusMin,omitempty"`
	// +kubebuilder:validation:Minimum=100
	// +kubebuilder:validation:Maximum=599
	// +optional
	ExpectedStatusMax int32 `json:"expectedStatusMax,omitempty"`
}

// TCPProbe opens a TCP connection.
type TCPProbe struct {
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// Probe is a single health check. Node probes dial the node IP; traffic probes dial the failover address.
// +kubebuilder:validation:XValidation:rule="has(self.http) != has(self.tcp)",message="exactly one of http or tcp must be set"
type Probe struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// +optional
	HTTP *HTTPProbe `json:"http,omitempty"`
	// +optional
	TCP *TCPProbe `json:"tcp,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=30
	// +kubebuilder:default=3
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`
}

// NodeAddressType picks which Node address node probes dial.
// +kubebuilder:validation:Enum=InternalIP;ExternalIP
type NodeAddressType string

// HealthSpec configures continuous per-node health evaluation.
type HealthSpec struct {
	// IntervalSeconds between health checks of each node.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=300
	// +kubebuilder:default=5
	// +optional
	IntervalSeconds int32 `json:"intervalSeconds,omitempty"`
	// FailureThreshold consecutive failed checks mark a node Failed. With the
	// default interval this is a 30s stabilization window.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=6
	// +optional
	FailureThreshold int32 `json:"failureThreshold,omitempty"`
	// SuccessThreshold consecutive passed checks mark a node Healthy.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=3
	// +optional
	SuccessThreshold int32 `json:"successThreshold,omitempty"`
	// ServiceHealthCheck probes the healthCheckNodePort of every bound Service with
	// externalTrafficPolicy Local on each node.
	// +kubebuilder:default=true
	// +optional
	ServiceHealthCheck *bool `json:"serviceHealthCheck,omitempty"`
	// NodeAddressType is the Node address that node probes dial.
	// +kubebuilder:default=InternalIP
	// +optional
	NodeAddressType NodeAddressType `json:"nodeAddressType,omitempty"`
	// NodeProbes run against every eligible node.
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=name
	// +optional
	NodeProbes []Probe `json:"nodeProbes,omitempty"`
}

// FailoverAddressSpec defines a netcup failover address.
type FailoverAddressSpec struct {
	// Address is the IPv4 failover address, or the IPv6 address (inside the routed
	// netcup /64) to assign on the owner.
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="must be an IPv4 or IPv6 address"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="address is immutable"
	// +kubebuilder:validation:MaxLength=45
	Address string `json:"address"`

	// Provider routes the address to a server.
	Provider ProviderSpec `json:"provider"`

	// NodeSelector further restricts eligible nodes. Nodes always need the
	// foip.noshoes.xyz/server-id annotation.
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`

	// Services must have a ready endpoint on the owner. Services with the
	// foip.noshoes.xyz/netcup loadBalancerClass bound to this address are added automatically.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Services []ServiceReference `json:"services,omitempty"`

	// +optional
	// +kubebuilder:default={}
	Health HealthSpec `json:"health,omitempty"`

	// TrafficProbes dial the failover address. They gate the end of a transition and
	// drive the PublicPathHealthy condition.
	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=name
	// +optional
	TrafficProbes []Probe `json:"trafficProbes,omitempty"`

	// PostRouteFailurePolicy applies when traffic probes keep failing after a route.
	// +kubebuilder:default=HoldDualOwnership
	// +optional
	PostRouteFailurePolicy PostRouteFailurePolicy `json:"postRouteFailurePolicy,omitempty"`

	// VerifyTimeoutSeconds bounds post-route traffic verification.
	// +kubebuilder:validation:Minimum=5
	// +kubebuilder:default=60
	// +optional
	VerifyTimeoutSeconds int32 `json:"verifyTimeoutSeconds,omitempty"`

	// ReleaseDelaySeconds keeps the address on the previous owner after a route, to drain.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=30
	// +optional
	ReleaseDelaySeconds int32 `json:"releaseDelaySeconds,omitempty"`

	// Paused stops all routing. The address follows the provider's current owner,
	// so manual routes (for example from the SCP UI) take effect.
	// +optional
	Paused bool `json:"paused,omitempty"`
}

// Transition is an in-flight move of the address.
type Transition struct {
	// ID is unique per transition and shows up in events, logs and traces.
	ID string `json:"id"`
	// From is the owner when the transition started (may be empty).
	// +optional
	From string `json:"from,omitempty"`
	To   string `json:"to"`
	// Reason is a short CamelCase cause, for example OwnerFailed or Rollback.
	Reason    string      `json:"reason"`
	StartedAt metav1.Time `json:"startedAt"`
	// RouteRequestedAt is set before the provider is called.
	// +optional
	RouteRequestedAt *metav1.Time `json:"routeRequestedAt,omitempty"`
	// TaskID is the provider task that performs the route.
	// +optional
	TaskID string `json:"taskID,omitempty"`
	// RoutedAt is when the provider first reported the target.
	// +optional
	RoutedAt *metav1.Time `json:"routedAt,omitempty"`
}

// NodeHealth summarizes one eligible node.
type NodeHealth struct {
	Name     string `json:"name"`
	ServerID int64  `json:"serverID"`
	// Verdict is Healthy, Failed or Unknown (not enough checks yet).
	Verdict string `json:"verdict"`
	// LocalEndpoints is the number of ready endpoints of bound Services on this node.
	LocalEndpoints int32 `json:"localEndpoints"`
	// Holding is true when the node's agent reports holding the address.
	Holding bool `json:"holding"`
	// Reason is the first failing check, if any.
	// +optional
	Reason string `json:"reason,omitempty"`
}

// FailoverAddressStatus is the observed state of a FailoverAddress.
type FailoverAddressStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Phase Phase `json:"phase,omitempty"`
	// Owner is the node the provider routes the address to.
	// +optional
	Owner string `json:"owner,omitempty"`
	// ProviderServerID is the server the provider last reported.
	// +optional
	ProviderServerID int64 `json:"providerServerID,omitempty"`
	// ProviderID is the provider's ID for this failover address.
	// +optional
	ProviderID int64 `json:"providerID,omitempty"`
	// LastProviderSync is when the provider was last read successfully.
	// +optional
	LastProviderSync *metav1.Time `json:"lastProviderSync,omitempty"`
	// Holders are the nodes whose agents must hold the address.
	// +listType=set
	// +optional
	Holders []string `json:"holders,omitempty"`
	// ReleaseAt is when holders other than the owner are released.
	// +optional
	ReleaseAt *metav1.Time `json:"releaseAt,omitempty"`
	// +optional
	Transition *Transition `json:"transition,omitempty"`
	// RouteHistory holds the route attempts of the last hour, for the rate budget.
	// +kubebuilder:validation:MaxItems=64
	// +optional
	RouteHistory []metav1.Time `json:"routeHistory,omitempty"`
	// NextRouteAllowedAt is set by provider rate limiting.
	// +optional
	NextRouteAllowedAt *metav1.Time `json:"nextRouteAllowedAt,omitempty"`
	// Services bound to this address.
	// +optional
	Services []string `json:"services,omitempty"`
	// +optional
	Nodes []NodeHealth `json:"nodes,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// FailoverAddress keeps a netcup failover IP on a node that can serve it.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=fa;foip
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=".spec.address"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Owner",type=string,JSONPath=".status.owner"
// +kubebuilder:printcolumn:name="Public",type=string,JSONPath=".status.conditions[?(@.type=='PublicPathHealthy')].status"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"
type FailoverAddress struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   FailoverAddressSpec   `json:"spec"`
	Status FailoverAddressStatus `json:"status,omitempty"`
}

// FailoverAddressList contains a list of FailoverAddress.
// +kubebuilder:object:root=true
type FailoverAddressList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FailoverAddress `json:"items"`
}

func init() {
	SchemeBuilder.Register(&FailoverAddress{}, &FailoverAddressList{})
}
