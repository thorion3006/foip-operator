package controller

import (
	"context"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	netcupv1 "github.com/thorion3006/foip-operator/api/v1"
	"github.com/thorion3006/foip-operator/internal/observability"
)

// recoverPostRouteFailure applies the configured policy. The boolean result
// means the caller may continue to commit ownership in degraded mode. cause is
// the probe gate error; it is kept in status.lastError next to the outcome.
func (r *FailoverIpReconciler) recoverPostRouteFailure(ctx context.Context, foip *netcupv1.FailoverIp, nc failoverIPClient, foipID int, cause error) (bool, ctrl.Result, error) {
	policy := foip.Spec.RecoveryPolicy
	if policy == "" {
		policy = netcupv1.RecoveryPolicyHoldDualOwnership
	}
	observability.ObserveRecoveryAction(string(policy))
	r.emitEvent(foip, corev1.EventTypeWarning, "RecoveryAction", "Applying configured post-route recovery policy")
	// Snapshot before any mutation: every patch below must diff from here or
	// the fields set at the top of this function would never reach the server.
	patchBase := foip.DeepCopy()
	foip.Status.RecoveryAction = policy
	foip.Status.RecoveryAttempts++
	now := metav1.Now()
	conditionMessage := "Post-route traffic verification failed"

	switch policy {
	case netcupv1.RecoveryPolicyCommitDegraded:
		patch := client.MergeFrom(patchBase)
		// The commit that follows clears lastError, so the cause also goes
		// into the Degraded condition, which outlives the commit.
		foip.Status.LastError = withCause(conditionMessage, cause)
		netcupv1.SetCondition(&foip.Status, netcupv1.ConditionDegraded, metav1.ConditionTrue, "CommitDegraded", foip.Status.LastError, now)
		if err := r.Status().Patch(ctx, foip, patch); err != nil {
			return false, ctrl.Result{}, err
		}
		return true, ctrl.Result{}, nil

	case netcupv1.RecoveryPolicyManualIntervention:
		patch := client.MergeFrom(patchBase)
		foip.Status.Phase = netcupv1.FailoverPhaseBlocked
		foip.Status.LastError = withCause("post-route probe failed; manual intervention required", cause)
		netcupv1.SetCondition(&foip.Status, netcupv1.ConditionBlocked, metav1.ConditionTrue, "ManualIntervention", conditionMessage, now)
		if err := r.Status().Patch(ctx, foip, patch); err != nil {
			return false, ctrl.Result{}, err
		}
		return false, ctrl.Result{}, nil

	case netcupv1.RecoveryPolicyRollbackProvider:
		if foip.Status.SourceNode == "" {
			return r.persistRecoveryState(ctx, foip, patchBase, netcupv1.FailoverPhaseBlocked, "RollbackProvider has no source node", "RollbackUnavailable", cause, now)
		}
		var sourceNode corev1.Node
		if err := r.Get(ctx, client.ObjectKey{Name: foip.Status.SourceNode}, &sourceNode); err != nil {
			return r.persistRecoveryState(ctx, foip, patchBase, netcupv1.FailoverPhaseBlocked, "RollbackProvider source node is unavailable", "RollbackUnavailable", cause, now)
		}
		sourceServerID, err := strconv.Atoi(sourceNode.Annotations[netcupv1.ServerIDAnnotation])
		if err != nil {
			return r.persistRecoveryState(ctx, foip, patchBase, netcupv1.FailoverPhaseBlocked, "RollbackProvider source annotation is invalid", "RollbackUnavailable", cause, now)
		}
		_, observedServerID, err := nc.FindFailoverIP(ctx, foip.Spec.IP)
		if err != nil {
			return r.persistRecoveryState(ctx, foip, patchBase, netcupv1.FailoverPhaseBlocked, "RollbackProvider could not verify current provider ownership", "RollbackUnavailable", cause, now)
		}
		observedOwner := strconv.Itoa(observedServerID)
		if err := validateProviderRecoveryFence(foip.Status, observedOwner, strconv.Itoa(sourceServerID)); err != nil {
			return r.persistRecoveryState(ctx, foip, patchBase, netcupv1.FailoverPhaseBlocked, "RollbackProvider detected an out-of-band provider owner", "ProviderOwnershipChanged", cause, now)
		}
		if observedServerID == sourceServerID {
			confirmedAt := metav1.Now()
			foip.Status.LastConfirmedProviderMutationAt = &confirmedAt
			foip.Status.ProviderObservedOwner = observedOwner
			return r.persistRecoveryState(ctx, foip, patchBase, netcupv1.FailoverPhaseDegraded, "provider was already rolled back; traffic still requires intervention", "RollbackAlreadyConverged", cause, now)
		}
		next, allowed := providerMutationGate(foip.Status, providerCooldown(foip.Spec), time.Now())
		if !allowed {
			patch := client.MergeFrom(patchBase)
			eligible := metav1.NewTime(next)
			foip.Status.NextEligibleMutationAt = &eligible
			foip.Status.LastError = withCause("rollback deferred until provider cooldown expires", cause)
			netcupv1.SetCondition(&foip.Status, netcupv1.ConditionDegraded, metav1.ConditionTrue, "RollbackDeferred", "rollback deferred until provider cooldown expires", now)
			if err := r.Status().Patch(ctx, foip, patch); err != nil {
				return false, ctrl.Result{}, err
			}
			return false, ctrl.Result{RequeueAfter: time.Until(next)}, nil
		}
		patch := client.MergeFrom(patchBase)
		foip.Status.LastAttemptedProviderMutationAt = &now
		if err := r.Status().Patch(ctx, foip, patch); err != nil {
			return false, ctrl.Result{}, err
		}
		routeCtx, routeSpan := observability.StartSpan(ctx, "foip-operator.provider", "RollbackFailoverIP", attribute.String("foip.transition_id", foip.Status.TransitionID), attribute.String("foip.provider", "netcup"))
		defer routeSpan.End()
		if err := nc.RouteFailoverIP(routeCtx, foipID, sourceServerID); err != nil {
			observability.RecordSpanError(routeSpan, err)
			return r.persistRecoveryState(ctx, foip, patchBase, netcupv1.FailoverPhaseBlocked, "provider rollback failed", "RollbackFailed", cause, now)
		}
		_, observedServerID, err = nc.FindFailoverIP(ctx, foip.Spec.IP)
		if err != nil || observedServerID != sourceServerID {
			return r.persistRecoveryState(ctx, foip, patchBase, netcupv1.FailoverPhaseBlocked, "provider rollback did not converge to the source owner", "RollbackUnverified", cause, now)
		}
		confirmedAt := metav1.Now()
		foip.Status.LastConfirmedProviderMutationAt = &confirmedAt
		foip.Status.ProviderObservedOwner = strconv.Itoa(sourceServerID)
		return r.persistRecoveryState(ctx, foip, patchBase, netcupv1.FailoverPhaseDegraded, "provider rolled back; traffic still requires intervention", "RollbackSucceeded", cause, now)

	case netcupv1.RecoveryPolicyHoldDualOwnership:
		fallthrough
	default:
		return r.persistRecoveryState(ctx, foip, patchBase, netcupv1.FailoverPhaseDegraded, conditionMessage, "HoldDualOwnership", cause, now)
	}
}

func (r *FailoverIpReconciler) persistRecoveryState(ctx context.Context, foip *netcupv1.FailoverIp, patchBase *netcupv1.FailoverIp, phase netcupv1.FailoverPhase, message, reason string, cause error, now metav1.Time) (bool, ctrl.Result, error) {
	patch := client.MergeFrom(patchBase)
	foip.Status.Phase = phase
	foip.Status.LastError = withCause(message, cause)
	if phase == netcupv1.FailoverPhaseBlocked {
		netcupv1.SetCondition(&foip.Status, netcupv1.ConditionBlocked, metav1.ConditionTrue, reason, message, now)
	} else {
		netcupv1.SetCondition(&foip.Status, netcupv1.ConditionDegraded, metav1.ConditionTrue, reason, message, now)
	}
	if err := r.Status().Patch(ctx, foip, patch); err != nil {
		return false, ctrl.Result{}, err
	}
	return false, ctrl.Result{RequeueAfter: time.Minute}, nil
}

// withCause appends the probe gate error to a recovery outcome so operators
// see why traffic verification failed, not only what was done about it.
func withCause(message string, cause error) string {
	if cause == nil {
		return message
	}
	return message + ": " + cause.Error()
}
