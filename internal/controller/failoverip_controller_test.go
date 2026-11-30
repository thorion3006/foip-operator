/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	netcupv1 "github.com/thorion3006/foip-operator/api/v1"
)

type fakeFailoverIPClient struct {
	findFOIPID  int
	serverID    int
	routeTarget int
	findErr     error
	routeErr    error
	routeCalled bool
}

func (f *fakeFailoverIPClient) FindFailoverIP(context.Context, string) (int, int, error) {
	return f.findFOIPID, f.serverID, f.findErr
}

func (f *fakeFailoverIPClient) RouteFailoverIP(context.Context, int, int) error {
	f.routeCalled = true
	if f.routeErr == nil && f.routeTarget != 0 {
		f.serverID = f.routeTarget
	}
	return f.routeErr
}

func TestFailoverIpReconciler_SelectsNodeAndUpdatesStatus(t *testing.T) {
	t.Helper()

	const (
		resourceName = "test-resource"
		namespace    = "default"
		nodeName     = "node-1"
		secretName   = "netcup-scp-credentials"
		failoverIP   = "1.2.3.4"
		serverID     = "12345"
		macAddress   = "de:ad:be:ef:00:01"
	)

	ctx := context.Background()
	fakeClient := &fakeFailoverIPClient{findFOIPID: 17, serverID: 0}
	originalNewFailoverIPClient := newFailoverIPClient
	newFailoverIPClient = func(int, string) failoverIPClient {
		return fakeClient
	}
	t.Cleanup(func() {
		newFailoverIPClient = originalNewFailoverIPClient
	})

	resource := &netcupv1.FailoverIp{
		Name:      resourceName,
		Namespace: namespace,
		Spec: netcupv1.FailoverIpSpec{
			IP:               failoverIP,
			SecretName:       secretName,
			FailureThreshold: 1,
		},
	}
	if err := k8sClient.Create(ctx, resource); err != nil {
		t.Fatalf("create failoverip: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &netcupv1.FailoverIp{
			Name: resourceName, Namespace: namespace,
		})
	})

	secret := &corev1.Secret{
		Name:      secretName,
		Namespace: namespace,
		Data: map[string][]byte{
			"userId":       []byte("42"),
			"refreshToken": []byte("refresh-token"),
		},
	}
	if err := k8sClient.Create(ctx, secret); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &corev1.Secret{
			Name: secretName, Namespace: namespace,
		})
	})

	node := &corev1.Node{
		Name: nodeName,
		Annotations: map[string]string{
			netcupv1.ServerIDAnnotation: serverID,
			netcupv1.MACAnnotation:      macAddress,
		},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
	if err := k8sClient.Create(ctx, node); err != nil {
		t.Fatalf("create node: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &corev1.Node{Name: nodeName})
	})

	controllerReconciler := &FailoverIpReconciler{
		Client:    k8sClient,
		APIReader: k8sClient,
		Scheme:    k8sClient.Scheme(),
	}

	_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
		Name: resourceName, Namespace: namespace,
	})
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
		Name: resourceName, Namespace: namespace,
	})
	if err != nil {
		t.Fatalf("select target: %v", err)
	}
	var pending netcupv1.FailoverIp
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: namespace}, &pending); err != nil {
		t.Fatalf("get pending failoverip: %v", err)
	}
	past := metav1.NewTime(time.Now().Add(-time.Hour))
	pending.Status.CandidateSince = &past
	if err := k8sClient.Status().Update(ctx, &pending); err != nil {
		t.Fatalf("backdate candidate timer: %v", err)
	}
	_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
		Name: resourceName, Namespace: namespace,
	})
	if err != nil {
		t.Fatalf("stabilize target: %v", err)
	}
	if fakeClient.routeCalled {
		t.Fatalf("route client should not have been called during target selection")
	}

	var updated netcupv1.FailoverIp
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: namespace}, &updated); err != nil {
		t.Fatalf("get updated failoverip: %v", err)
	}
	if updated.Status.TargetNode != nodeName {
		t.Fatalf("targetNode = %q, want %q", updated.Status.TargetNode, nodeName)
	}
	if len(updated.Status.LocalOwners) != 0 {
		t.Fatalf("localOwners = %v, want empty", updated.Status.LocalOwners)
	}
}

func TestFailoverIpReconciler_PersistsAdoptionOfCurrentProviderOwner(t *testing.T) {
	t.Helper()

	const (
		resourceName = "adoption-resource"
		namespace    = "default"
		nodeName     = "node-1"
		secretName   = "netcup-scp-credentials"
		failoverIP   = "1.2.3.4"
		serverID     = "12345"
		macAddress   = "de:ad:be:ef:00:01"
	)

	ctx := context.Background()
	// The provider already routes the IP to the server behind node-1.
	fakeClient := &fakeFailoverIPClient{findFOIPID: 17, serverID: 12345}
	originalNewFailoverIPClient := newFailoverIPClient
	newFailoverIPClient = func(int, string) failoverIPClient {
		return fakeClient
	}
	t.Cleanup(func() {
		newFailoverIPClient = originalNewFailoverIPClient
	})

	resource := &netcupv1.FailoverIp{
		Name:      resourceName,
		Namespace: namespace,
		Spec: netcupv1.FailoverIpSpec{
			IP:         failoverIP,
			SecretName: secretName,
		},
	}
	if err := k8sClient.Create(ctx, resource); err != nil {
		t.Fatalf("create failoverip: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &netcupv1.FailoverIp{
			Name: resourceName, Namespace: namespace,
		})
	})

	secret := &corev1.Secret{
		Name:      secretName,
		Namespace: namespace,
		Data: map[string][]byte{
			"userId":       []byte("42"),
			"refreshToken": []byte("refresh-token"),
		},
	}
	if err := k8sClient.Create(ctx, secret); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &corev1.Secret{
			Name: secretName, Namespace: namespace,
		})
	})

	node := &corev1.Node{
		Name: nodeName,
		Annotations: map[string]string{
			netcupv1.ServerIDAnnotation: serverID,
			netcupv1.MACAnnotation:      macAddress,
		},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
	if err := k8sClient.Create(ctx, node); err != nil {
		t.Fatalf("create node: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &corev1.Node{Name: nodeName})
	})

	controllerReconciler := &FailoverIpReconciler{
		Client:    k8sClient,
		APIReader: k8sClient,
		Scheme:    k8sClient.Scheme(),
	}

	for range 3 {
		if _, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			Name: resourceName, Namespace: namespace,
		}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}

	// The node agents only see persisted status: the adoption must survive a
	// fresh read from the API server, not just the in-memory object.
	var persisted netcupv1.FailoverIp
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: namespace}, &persisted); err != nil {
		t.Fatalf("get failoverip: %v", err)
	}
	if persisted.Status.TargetNode != nodeName {
		t.Fatalf("targetNode = %q, want adopted %q", persisted.Status.TargetNode, nodeName)
	}
	if persisted.Status.CandidateReason != "current provider owner observed" {
		t.Fatalf("candidateReason = %q, want %q", persisted.Status.CandidateReason, "current provider owner observed")
	}
	if persisted.Status.ProviderObservedOwner != serverID {
		t.Fatalf("providerObservedOwner = %q, want %q", persisted.Status.ProviderObservedOwner, serverID)
	}
}

func TestFailoverIpReconciler_ConvergesInFlightRoutingAfterRestart(t *testing.T) {
	t.Helper()

	const (
		resourceName = "inflight-routing-resource"
		namespace    = "default"
		nodeName     = "node-1"
		secretName   = "netcup-scp-credentials"
		failoverIP   = "1.2.3.4"
		serverID     = "12345"
		macAddress   = "de:ad:be:ef:00:01"
	)

	ctx := context.Background()
	// The provider already routed the IP to the target server, but the
	// persisted status still records the previous owner: the controller died
	// between the routing call and its verification.
	fakeClient := &fakeFailoverIPClient{findFOIPID: 17, serverID: 12345}
	originalNewFailoverIPClient := newFailoverIPClient
	newFailoverIPClient = func(int, string) failoverIPClient {
		return fakeClient
	}
	t.Cleanup(func() {
		newFailoverIPClient = originalNewFailoverIPClient
	})

	resource := &netcupv1.FailoverIp{
		Name:      resourceName,
		Namespace: namespace,
		Spec: netcupv1.FailoverIpSpec{
			IP:         failoverIP,
			SecretName: secretName,
		},
		Status: netcupv1.FailoverIpStatus{
			TransitionID:          "transition-inflight",
			Phase:                 netcupv1.FailoverPhaseRoutingProvider,
			TargetNode:            nodeName,
			LocalOwners:           []string{nodeName},
			ProviderObservedOwner: "999",
		},
	}
	initialStatus := resource.Status.DeepCopy()
	if err := k8sClient.Create(ctx, resource); err != nil {
		t.Fatalf("create failoverip: %v", err)
	}
	var seeded netcupv1.FailoverIp
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: namespace}, &seeded); err != nil {
		t.Fatalf("get created failoverip: %v", err)
	}
	seeded.Status = *initialStatus
	if err := k8sClient.Status().Update(ctx, &seeded); err != nil {
		t.Fatalf("persist initial status: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &netcupv1.FailoverIp{Name: resourceName, Namespace: namespace})
	})

	secret := &corev1.Secret{
		Name:      secretName,
		Namespace: namespace,
		Data: map[string][]byte{
			"userId":       []byte("42"),
			"refreshToken": []byte("refresh-token"),
		},
	}
	if err := k8sClient.Create(ctx, secret); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &corev1.Secret{Name: secretName, Namespace: namespace})
	})

	node := &corev1.Node{
		Name: nodeName,
		Annotations: map[string]string{
			netcupv1.ServerIDAnnotation: serverID,
			netcupv1.MACAnnotation:      macAddress,
		},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
	if err := k8sClient.Create(ctx, node); err != nil {
		t.Fatalf("create node: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &corev1.Node{Name: nodeName})
	})

	controllerReconciler := &FailoverIpReconciler{
		Client:    k8sClient,
		APIReader: k8sClient,
		Scheme:    k8sClient.Scheme(),
	}

	if _, err := controllerReconciler.Reconcile(ctx, reconcile.Request{Name: resourceName, Namespace: namespace}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	var persisted netcupv1.FailoverIp
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: namespace}, &persisted); err != nil {
		t.Fatalf("get failoverip: %v", err)
	}
	if persisted.Status.Phase == netcupv1.FailoverPhaseBlocked {
		t.Fatal("in-flight routing to the persisted target must not be fenced as out of band")
	}
	if persisted.Status.Phase != netcupv1.FailoverPhaseVerifyingProvider {
		t.Fatalf("phase = %q, want %q", persisted.Status.Phase, netcupv1.FailoverPhaseVerifyingProvider)
	}
	if persisted.Status.ProviderObservedOwner != serverID {
		t.Fatalf("providerObservedOwner = %q, want %q", persisted.Status.ProviderObservedOwner, serverID)
	}
	if fakeClient.routeCalled {
		t.Fatal("route client must not be called again when the provider already reports the target owner")
	}
}

func TestFailoverIpReconciler_CompletesMakeBeforeBreakHandoff(t *testing.T) {
	t.Helper()

	const (
		resourceName = "handoff-resource"
		namespace    = "default"
		nodeName     = "node-1"
		secretName   = "netcup-scp-credentials"
		failoverIP   = "1.2.3.4"
		serverID     = "12345"
		macAddress   = "de:ad:be:ef:00:01"
	)

	ctx := context.Background()
	fakeClient := &fakeFailoverIPClient{findFOIPID: 17, serverID: 0, routeTarget: 12345}
	originalNewFailoverIPClient := newFailoverIPClient
	newFailoverIPClient = func(int, string) failoverIPClient {
		return fakeClient
	}
	t.Cleanup(func() {
		newFailoverIPClient = originalNewFailoverIPClient
	})

	resource := &netcupv1.FailoverIp{
		Name:      resourceName,
		Namespace: namespace,
		Spec: netcupv1.FailoverIpSpec{
			IP:         failoverIP,
			SecretName: secretName,
		},
		Status: netcupv1.FailoverIpStatus{
			TransitionID: "transition-1",
			Phase:        netcupv1.FailoverPhaseTargetPrepared,
			TargetNode:   nodeName,
			LocalOwners:  []string{nodeName},
		},
	}
	initialStatus := resource.Status.DeepCopy()
	if err := k8sClient.Create(ctx, resource); err != nil {
		t.Fatalf("create failoverip: %v", err)
	}
	var persisted netcupv1.FailoverIp
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: namespace}, &persisted); err != nil {
		t.Fatalf("get created failoverip: %v", err)
	}
	persisted.Status = *initialStatus
	if err := k8sClient.Status().Update(ctx, &persisted); err != nil {
		t.Fatalf("persist initial status: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &netcupv1.FailoverIp{
			Name: resourceName, Namespace: namespace,
		})
	})

	secret := &corev1.Secret{
		Name:      secretName,
		Namespace: namespace,
		Data: map[string][]byte{
			"userId":       []byte("42"),
			"refreshToken": []byte("refresh-token"),
		},
	}
	if err := k8sClient.Create(ctx, secret); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &corev1.Secret{
			Name: secretName, Namespace: namespace,
		})
	})

	node := &corev1.Node{
		Name: nodeName,
		Annotations: map[string]string{
			netcupv1.ServerIDAnnotation: serverID,
			netcupv1.MACAnnotation:      macAddress,
		},
	}
	if err := k8sClient.Create(ctx, node); err != nil {
		t.Fatalf("create node: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &corev1.Node{Name: nodeName})
	})

	controllerReconciler := &FailoverIpReconciler{
		Client:    k8sClient,
		APIReader: k8sClient,
		Scheme:    k8sClient.Scheme(),
	}

	for i := range 10 {
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			Name: resourceName, Namespace: namespace,
		})
		if err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	if !fakeClient.routeCalled {
		t.Fatalf("route client should have been called for committed handoff")
	}

	var updated netcupv1.FailoverIp
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: namespace}, &updated); err != nil {
		t.Fatalf("get updated failoverip: %v", err)
	}
	if updated.Status.SourceNode != nodeName {
		t.Fatalf("sourceNode = %q, want %q", updated.Status.SourceNode, nodeName)
	}
	if updated.Status.LastConfirmedProviderMutationAt == nil {
		t.Fatalf("lastConfirmedProviderMutationAt = nil, want timestamp")
	}
}

// A manual retry on a healthy owner that already holds the provider route and
// the local /32 must re-run the gates and succeed, not dead-end in Selecting.
func TestFailoverIpReconciler_ManualRetryConvergesOnCurrentOwner(t *testing.T) {
	// Degraded by a post-route probe failure: the old owner is still the source.
	testManualRetryConverges(t, "manual-retry-resource", "retry-old-node")
}

// Degraded by a cleanup timeout after commit: source == target. The status
// must stay valid and the retry must clear the duplicate source.
func TestFailoverIpReconciler_ManualRetryConvergesAfterCommittedDegrade(t *testing.T) {
	testManualRetryConverges(t, "manual-retry-committed", "retry-node")
}

func testManualRetryConverges(t *testing.T, resourceName, sourceName string) {
	t.Helper()
	secretName := resourceName + "-credentials"
	const (
		namespace  = "default"
		nodeName   = "retry-node"
		failoverIP = "1.2.3.5"
		serverID   = "23456"
		token      = "retry-1"
	)

	ctx := context.Background()
	fakeClient := &fakeFailoverIPClient{findFOIPID: 17, serverID: 23456}
	originalNewFailoverIPClient := newFailoverIPClient
	newFailoverIPClient = func(int, string) failoverIPClient {
		return fakeClient
	}
	t.Cleanup(func() {
		newFailoverIPClient = originalNewFailoverIPClient
	})

	resource := &netcupv1.FailoverIp{
		Name:        resourceName,
		Namespace:   namespace,
		Annotations: map[string]string{netcupv1.ManualReconcileAnnotation: token},
		Spec: netcupv1.FailoverIpSpec{
			IP:         failoverIP,
			SecretName: secretName,
		},
	}
	degraded := netcupv1.FailoverIpStatus{
		TransitionID:          "transition-retry",
		Phase:                 netcupv1.FailoverPhaseDegraded,
		SourceNode:            sourceName,
		TargetNode:            nodeName,
		LocalOwners:           []string{nodeName},
		ProviderObservedOwner: serverID,
		LastError:             "Post-route traffic verification failed",
	}
	if err := k8sClient.Create(ctx, resource); err != nil {
		t.Fatalf("create failoverip: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &netcupv1.FailoverIp{Name: resourceName, Namespace: namespace})
	})
	var persisted netcupv1.FailoverIp
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: namespace}, &persisted); err != nil {
		t.Fatalf("get created failoverip: %v", err)
	}
	persisted.Status = degraded
	if err := k8sClient.Status().Update(ctx, &persisted); err != nil {
		t.Fatalf("persist degraded status: %v", err)
	}

	secret := &corev1.Secret{
		Name:      secretName,
		Namespace: namespace,
		Data: map[string][]byte{
			"userId":       []byte("42"),
			"refreshToken": []byte("refresh-token"),
		},
	}
	if err := k8sClient.Create(ctx, secret); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &corev1.Secret{Name: secretName, Namespace: namespace})
	})

	node := &corev1.Node{
		Name:        nodeName,
		Annotations: map[string]string{netcupv1.ServerIDAnnotation: serverID, netcupv1.MACAnnotation: "de:ad:be:ef:00:02"},
	}
	if err := k8sClient.Create(ctx, node); err != nil {
		t.Fatalf("create node: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &corev1.Node{Name: nodeName})
	})
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if err := k8sClient.Status().Update(ctx, node); err != nil {
		t.Fatalf("mark node ready: %v", err)
	}

	controllerReconciler := &FailoverIpReconciler{
		Client:    k8sClient,
		APIReader: k8sClient,
		Scheme:    k8sClient.Scheme(),
	}

	var updated netcupv1.FailoverIp
	for i := range 12 {
		if _, err := controllerReconciler.Reconcile(ctx, reconcile.Request{Name: resourceName, Namespace: namespace}); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: namespace}, &updated); err != nil {
			t.Fatalf("get failoverip: %v", err)
		}
		if updated.Status.Phase == netcupv1.FailoverPhaseSucceeded || updated.Status.Phase == netcupv1.FailoverPhaseBlocked {
			break
		}
	}
	if updated.Status.Phase != netcupv1.FailoverPhaseSucceeded {
		t.Fatalf("phase = %q (lastError %q), want Succeeded", updated.Status.Phase, updated.Status.LastError)
	}
	if updated.Status.ManualReconcileToken != token {
		t.Fatalf("manualReconcileToken = %q, want %q", updated.Status.ManualReconcileToken, token)
	}
	if updated.Status.TargetNode != nodeName {
		t.Fatalf("targetNode = %q, want retained %q", updated.Status.TargetNode, nodeName)
	}
	if fakeClient.routeCalled {
		t.Fatalf("provider was re-routed although it already pointed at the target")
	}
}

func TestFailoverIpReconciler_SelectingWithoutBetterCandidateAdvancesToPreparingTarget(t *testing.T) {
	status := netcupv1.FailoverIpStatus{TransitionID: "t", Phase: netcupv1.FailoverPhaseSelecting, TargetNode: "node-a"}
	r := &FailoverIpReconciler{}
	if err := r.advanceTransition(&status, netcupv1.FailoverPhasePreparingTarget, metav1.Now()); err != nil {
		t.Fatalf("advance Selecting -> PreparingTarget: %v", err)
	}
	if err := netcupv1.ValidateStatus(status); err != nil {
		t.Fatalf("retained-target status is invalid: %v", err)
	}
}

type actionRecordingRecorder struct {
	actions []string
}

func (r *actionRecordingRecorder) Eventf(_ runtime.Object, _ runtime.Object, _, _, action, _ string, _ ...any) {
	r.actions = append(r.actions, action)
}

func TestEmitEventSetsAction(t *testing.T) {
	recorder := &actionRecordingRecorder{}
	r := &FailoverIpReconciler{Recorder: recorder}
	r.emitEvent(&netcupv1.FailoverIp{Name: "event", Namespace: "default"}, corev1.EventTypeNormal, "ManualRetry", "Resuming")
	if len(recorder.actions) != 1 {
		t.Fatalf("recorded %d events, want 1", len(recorder.actions))
	}
	// events.k8s.io/v1 rejects events with an empty action.
	if recorder.actions[0] == "" {
		t.Fatal("event action is empty")
	}
}

// After a committed transition SourceNode == TargetNode. When a better node
// appears, Succeeded -> Selecting keeps that equality, and the next reconcile
// must start stabilizing instead of blocking on an "invalid" status.
func TestFailoverIpReconciler_FailsOverAgainAfterCommittedTransition(t *testing.T) {
	const (
		resourceName = "second-failover"
		namespace    = "default"
		ownerName    = "second-owner"
		betterName   = "second-better"
		secretName   = "second-failover-credentials"
	)

	ctx := context.Background()
	fakeClient := &fakeFailoverIPClient{findFOIPID: 17, serverID: 31001}
	originalNewFailoverIPClient := newFailoverIPClient
	newFailoverIPClient = func(int, string) failoverIPClient {
		return fakeClient
	}
	t.Cleanup(func() {
		newFailoverIPClient = originalNewFailoverIPClient
	})

	resource := &netcupv1.FailoverIp{
		Name:      resourceName,
		Namespace: namespace,
		Spec:      netcupv1.FailoverIpSpec{IP: "1.2.3.6", SecretName: secretName, FailureThreshold: 1},
	}
	if err := k8sClient.Create(ctx, resource); err != nil {
		t.Fatalf("create failoverip: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &netcupv1.FailoverIp{Name: resourceName, Namespace: namespace})
	})
	var persisted netcupv1.FailoverIp
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: namespace}, &persisted); err != nil {
		t.Fatalf("get created failoverip: %v", err)
	}
	persisted.Status = netcupv1.FailoverIpStatus{
		TransitionID:          "transition-committed",
		Phase:                 netcupv1.FailoverPhaseSucceeded,
		SourceNode:            ownerName,
		TargetNode:            ownerName,
		LocalOwners:           []string{ownerName},
		ProviderObservedOwner: "31001",
	}
	if err := k8sClient.Status().Update(ctx, &persisted); err != nil {
		t.Fatalf("persist succeeded status: %v", err)
	}

	secret := &corev1.Secret{
		Name:      secretName,
		Namespace: namespace,
		Data:      map[string][]byte{"userId": []byte("42"), "refreshToken": []byte("refresh-token")},
	}
	if err := k8sClient.Create(ctx, secret); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &corev1.Secret{Name: secretName, Namespace: namespace})
	})

	for name, ready := range map[string]corev1.ConditionStatus{ownerName: corev1.ConditionFalse, betterName: corev1.ConditionTrue} {
		serverID := "31001"
		if name == betterName {
			serverID = "31002"
		}
		node := &corev1.Node{
			Name:        name,
			Annotations: map[string]string{netcupv1.ServerIDAnnotation: serverID, netcupv1.MACAnnotation: "de:ad:be:ef:00:03"},
		}
		if err := k8sClient.Create(ctx, node); err != nil {
			t.Fatalf("create node %s: %v", name, err)
		}
		t.Cleanup(func() {
			_ = k8sClient.Delete(ctx, &corev1.Node{Name: name})
		})
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}
		if err := k8sClient.Status().Update(ctx, node); err != nil {
			t.Fatalf("set node %s readiness: %v", name, err)
		}
	}

	controllerReconciler := &FailoverIpReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: k8sClient.Scheme()}
	var updated netcupv1.FailoverIp
	for i := range 6 {
		if _, err := controllerReconciler.Reconcile(ctx, reconcile.Request{Name: resourceName, Namespace: namespace}); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: namespace}, &updated); err != nil {
			t.Fatalf("get failoverip: %v", err)
		}
		if updated.Status.Phase == netcupv1.FailoverPhaseStabilizing || updated.Status.Phase == netcupv1.FailoverPhaseBlocked {
			break
		}
	}
	if updated.Status.Phase != netcupv1.FailoverPhaseStabilizing {
		t.Fatalf("phase = %q (lastError %q), want Stabilizing", updated.Status.Phase, updated.Status.LastError)
	}
}
