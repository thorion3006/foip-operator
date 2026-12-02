// Package v2 contains the foip.noshoes.xyz/v2 API: FailoverAddress and FailoverNode.
// +kubebuilder:object:generate=true
// +groupName=foip.noshoes.xyz
package v2

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	// GroupVersion is the group version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: "foip.noshoes.xyz", Version: "v2"}

	// SchemeBuilder adds the Go types to the GroupVersionKind scheme.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion} //nolint:staticcheck // standard kubebuilder registration

	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)
