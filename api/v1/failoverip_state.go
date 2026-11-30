package v1

import (
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
)

const (
	ConditionReady              = "Ready"
	ConditionStabilizing        = "Stabilizing"
	ConditionTargetPrepared     = "TargetPrepared"
	ConditionProviderConverged  = "ProviderConverged"
	ConditionTrafficVerified    = "TrafficVerified"
	ConditionOwnershipConverged = "OwnershipConverged"
	ConditionCooldown           = "Cooldown"
	ConditionDegraded           = "Degraded"
	ConditionBlocked            = "Blocked"
)

// legalPhaseTransitions is deliberately explicit: a persisted status must not
// be able to skip a safety gate during restart recovery.
var legalPhaseTransitions = map[FailoverPhase]map[FailoverPhase]struct{}{
	FailoverPhaseIdle:                {FailoverPhaseSelecting: {}},
	FailoverPhaseSelecting:           {FailoverPhaseStabilizing: {}, FailoverPhasePreparingTarget: {}, FailoverPhaseBlocked: {}},
	FailoverPhaseStabilizing:         {FailoverPhasePreparingTarget: {}, FailoverPhaseSelecting: {}, FailoverPhaseBlocked: {}},
	FailoverPhasePreparingTarget:     {FailoverPhaseTargetPrepared: {}, FailoverPhaseBlocked: {}},
	FailoverPhaseTargetPrepared:      {FailoverPhaseRoutingProvider: {}, FailoverPhaseBlocked: {}},
	FailoverPhaseRoutingProvider:     {FailoverPhaseVerifyingProvider: {}, FailoverPhaseDegraded: {}, FailoverPhaseBlocked: {}},
	FailoverPhaseVerifyingProvider:   {FailoverPhaseVerifyingTraffic: {}, FailoverPhaseDegraded: {}, FailoverPhaseBlocked: {}},
	FailoverPhaseVerifyingTraffic:    {FailoverPhaseCommitting: {}, FailoverPhaseDegraded: {}, FailoverPhaseBlocked: {}},
	FailoverPhaseCommitting:          {FailoverPhaseCleaningStaleOwners: {}, FailoverPhaseDegraded: {}, FailoverPhaseBlocked: {}},
	FailoverPhaseCleaningStaleOwners: {FailoverPhaseSucceeded: {}, FailoverPhaseDegraded: {}, FailoverPhaseBlocked: {}},
	FailoverPhaseSucceeded:           {FailoverPhaseSelecting: {}},
	FailoverPhaseDegraded:            {FailoverPhaseSelecting: {}, FailoverPhaseBlocked: {}},
	FailoverPhaseBlocked:             {FailoverPhaseSelecting: {}},
}

// handoffPhases move the address from SourceNode to TargetNode, so the two
// must differ. Committing records the target as the new source, and that
// equality legitimately persists through Succeeded and into the next
// Selecting/Stabilizing, or into Degraded/Blocked, until a new target is
// chosen.
var handoffPhases = map[FailoverPhase]struct{}{
	FailoverPhasePreparingTarget:   {},
	FailoverPhaseTargetPrepared:    {},
	FailoverPhaseRoutingProvider:   {},
	FailoverPhaseVerifyingProvider: {},
	FailoverPhaseVerifyingTraffic:  {},
}

// CanTransition reports whether moving between persisted phases is legal.
func CanTransition(from, to FailoverPhase) bool {
	_, ok := legalPhaseTransitions[from][to]
	return ok
}

// ValidateStatus checks invariants that must hold whenever a status is stored.
// It intentionally rejects contradictory ownership rather than guessing which
// field is authoritative after a restart.
func ValidateStatus(status FailoverIpStatus) error {
	if status.Phase == "" {
		return nil
	}
	if status.TransitionID == "" {
		return fmt.Errorf("phase %s has no transition ID", status.Phase)
	}
	if _, known := legalPhaseTransitions[status.Phase]; !known {
		return fmt.Errorf("unknown failover phase %q", status.Phase)
	}
	if status.TargetNode != "" && status.SourceNode != "" && status.TargetNode == status.SourceNode {
		if _, inFlight := handoffPhases[status.Phase]; inFlight {
			return fmt.Errorf("source and target node are identical: %s", status.TargetNode)
		}
	}
	if status.Phase == FailoverPhaseSucceeded && len(status.LocalOwners) != 1 {
		return fmt.Errorf("succeeded transition has %d local owners, want exactly one", len(status.LocalOwners))
	}
	if status.Phase == FailoverPhaseSucceeded && status.TargetNode != status.LocalOwners[0] {
		return fmt.Errorf("succeeded transition target %q is not local owner %q", status.TargetNode, status.LocalOwners[0])
	}
	return nil
}

// StartTransition creates the durable identity and initial phase for a new
// resource. It is safe to call only when no transition has started.
func StartTransition(status *FailoverIpStatus, now metav1.Time) {
	if status.TransitionID != "" {
		return
	}
	status.TransitionID = string(uuid.NewUUID())
	status.Phase = FailoverPhaseSelecting
	status.PhaseStartedAt = &now
	status.LastTransitionAt = &now
}

// AdvanceTransition updates phase bookkeeping after the caller has completed
// the work guarded by the destination phase.
func AdvanceTransition(status *FailoverIpStatus, to FailoverPhase, now metav1.Time) error {
	if status.Phase == "" {
		return fmt.Errorf("cannot advance an uninitialized status")
	}
	if !CanTransition(status.Phase, to) {
		return fmt.Errorf("illegal failover phase transition %s -> %s", status.Phase, to)
	}
	status.LastSuccessfulPhase = status.Phase
	status.Phase = to
	status.PhaseStartedAt = &now
	status.LastTransitionAt = &now
	status.LastError = ""
	return nil
}

// ValidateProbeSpec rejects ambiguous probe definitions before execution.
func ValidateProbeSpec(spec FailoverProbeSpec) error {
	if spec.Phase == "" || spec.Type == "" {
		return fmt.Errorf("probe phase and type are required")
	}
	if spec.Phase != ProbePhasePreRoute && spec.Phase != ProbePhasePostRoute && spec.Phase != ProbePhaseContinuous {
		return fmt.Errorf("unsupported probe phase %q", spec.Phase)
	}
	if spec.Composition == ProbeCompositionQuorum && spec.Quorum < 1 {
		return fmt.Errorf("quorum must be at least one")
	}
	if spec.Composition != ProbeCompositionQuorum && spec.Quorum != 0 {
		return fmt.Errorf("quorum is only valid for quorum composition")
	}
	if spec.Composition != "" && spec.Composition != ProbeCompositionAll &&
		spec.Composition != ProbeCompositionAny && spec.Composition != ProbeCompositionQuorum {
		return fmt.Errorf("unsupported probe composition %q", spec.Composition)
	}
	if spec.Type != ProbeTypeTCP && spec.Type != ProbeTypeTLS && spec.Type != ProbeTypeHTTP &&
		spec.Type != ProbeTypeHTTPS && spec.Type != ProbeTypeKubernetes {
		return fmt.Errorf("unsupported probe type %q", spec.Type)
	}
	if spec.Type == ProbeTypeKubernetes {
		if spec.Kubernetes == nil || spec.Kubernetes.Kind == "" || spec.Kubernetes.Name == "" {
			return fmt.Errorf("kubernetes probes require kind and name")
		}
		return nil
	}
	return validateNetworkProbeSpec(spec)
}

func validateNetworkProbeSpec(spec FailoverProbeSpec) error {
	if spec.Target.Address == "" {
		return fmt.Errorf("network probes require a target address")
	}
	if spec.Type == ProbeTypeTCP || spec.Type == ProbeTypeTLS || spec.Type == ProbeTypeHTTP || spec.Type == ProbeTypeHTTPS {
		if spec.Target.Port < 1 || spec.Target.Port > 65535 {
			return fmt.Errorf("network probe port must be between 1 and 65535")
		}
	}
	if spec.InsecureSkipVerify && spec.Type != ProbeTypeTLS && spec.Type != ProbeTypeHTTPS {
		return fmt.Errorf("insecureSkipVerify is only valid for TLS and HTTPS probes")
	}
	if spec.CredentialSecretRef != nil && spec.Type != ProbeTypeHTTP && spec.Type != ProbeTypeHTTPS {
		return fmt.Errorf("credentialSecretRef is only valid for HTTP and HTTPS probes")
	}
	if spec.CABundleSecretRef != nil && spec.Type != ProbeTypeTLS && spec.Type != ProbeTypeHTTPS {
		return fmt.Errorf("caBundleSecretRef is only valid for TLS and HTTPS probes")
	}
	if spec.TimeoutSeconds < 0 || spec.IntervalSeconds < 0 || spec.SuccessThreshold < 0 || spec.FailureThreshold < 0 || spec.InitialDelaySeconds < 0 {
		return fmt.Errorf("probe timing and threshold values cannot be negative")
	}
	if len(spec.Headers) > 32 {
		return fmt.Errorf("probe has too many headers")
	}
	if spec.ExpectedStatusMin < 0 || spec.ExpectedStatusMin > 599 || spec.ExpectedStatusMax < 0 || spec.ExpectedStatusMax > 599 ||
		(spec.ExpectedStatusMin > 0 && spec.ExpectedStatusMax > 0 && spec.ExpectedStatusMin > spec.ExpectedStatusMax) {
		return fmt.Errorf("invalid expected HTTP status range")
	}
	return nil
}

func ValidateFailoverIpSpec(spec FailoverIpSpec) error {
	if spec.ProviderCooldownSeconds < 0 || spec.RetryBaseSeconds < 0 || spec.RetryMaxSeconds < 0 ||
		spec.FailureThreshold < 0 || spec.RecoveryThreshold < 0 || spec.CleanupMaxAttempts < 0 || spec.CleanupRetrySeconds < 0 ||
		spec.StabilizationSeconds < 0 || spec.MinHealthySeconds < 0 {
		return fmt.Errorf("failover timing and threshold values cannot be negative")
	}
	if spec.RetryBaseSeconds > 0 && spec.RetryMaxSeconds > 0 && spec.RetryBaseSeconds > spec.RetryMaxSeconds {
		return fmt.Errorf("retryBaseSeconds cannot exceed retryMaxSeconds")
	}
	if spec.ProbeComposition == ProbeCompositionQuorum && spec.ProbeQuorum < 1 {
		return fmt.Errorf("probeQuorum must be at least one for quorum composition")
	}
	if spec.ProbeComposition != ProbeCompositionQuorum && spec.ProbeQuorum != 0 {
		return fmt.Errorf("probeQuorum is only valid for quorum composition")
	}
	if spec.ProbeComposition != "" && spec.ProbeComposition != ProbeCompositionAll &&
		spec.ProbeComposition != ProbeCompositionAny && spec.ProbeComposition != ProbeCompositionQuorum {
		return fmt.Errorf("unsupported probe composition %q", spec.ProbeComposition)
	}
	return nil
}

// SetCondition updates a stable condition without copying sensitive details
// into Kubernetes status or telemetry.
func SetCondition(status *FailoverIpStatus, conditionType string, conditionStatus metav1.ConditionStatus, reason, message string, now metav1.Time) {
	message = strings.TrimSpace(message)
	if len(message) > 256 {
		message = message[:256]
	}
	newCondition := metav1.Condition{Type: conditionType, Status: conditionStatus, Reason: reason, Message: message, LastTransitionTime: now}
	for i := range status.Conditions {
		if status.Conditions[i].Type == conditionType {
			if status.Conditions[i].Status == conditionStatus && status.Conditions[i].Reason == reason && status.Conditions[i].Message == message {
				return
			}
			newCondition.ObservedGeneration = status.Conditions[i].ObservedGeneration
			status.Conditions[i] = newCondition
			return
		}
	}
	status.Conditions = append(status.Conditions, newCondition)
}
