package v2

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// FailoverNodeStatus is reported by the agent on the node.
type FailoverNodeStatus struct {
	// HeartbeatTime is refreshed by the agent every few seconds.
	// +optional
	HeartbeatTime *metav1.Time `json:"heartbeatTime,omitempty"`
	// AgentVersion is the version of the reporting agent.
	// +optional
	AgentVersion string `json:"agentVersion,omitempty"`
	// Interface is the network interface that holds failover addresses.
	// +optional
	Interface string `json:"interface,omitempty"`
	// Addresses are the failover addresses this agent currently holds.
	// +listType=set
	// +optional
	Addresses []string `json:"addresses,omitempty"`
	// LastError is the last address operation error, cleared on success.
	// +optional
	LastError string `json:"lastError,omitempty"`
}

// FailoverNode is the agent's report for one node. It is named after the Node and owned by it.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=fn
// +kubebuilder:printcolumn:name="Interface",type=string,JSONPath=".status.interface"
// +kubebuilder:printcolumn:name="Addresses",type=string,JSONPath=".status.addresses"
// +kubebuilder:printcolumn:name="Heartbeat",type=date,JSONPath=".status.heartbeatTime"
// +kubebuilder:printcolumn:name="Error",type=string,JSONPath=".status.lastError",priority=1
type FailoverNode struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Status FailoverNodeStatus `json:"status,omitempty"`
}

// FailoverNodeList contains a list of FailoverNode.
// +kubebuilder:object:root=true
type FailoverNodeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FailoverNode `json:"items"`
}

func init() {
	SchemeBuilder.Register(&FailoverNode{}, &FailoverNodeList{})
}
