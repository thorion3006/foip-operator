# Changelog

## v1.2.1 - 2026-11-30

Bug-fix release for v1.2.0. No API or values changes; upgrade in place.

### Fixed

- **Probe status RBAC.** The controller ClusterRole now grants
  `get/update/patch` on `failoverprobes/status`. In v1.2.0 every probe
  observation write was forbidden, and the probe gate treated the failed write
  as a failed probe. Post-route verification therefore always failed, and a
  `FailoverIp` with probes stayed `Degraded` ("Post-route traffic verification
  failed") even when the probe target was healthy.
- **Events.** The controller ClusterRole now grants `create/patch` on
  `events.k8s.io` events, and every event carries an action (`Reconcile`).
  v1.2.0 events were rejected with `action: Required value`.
- **Manual retry on the current owner.** A `foip.noshoes.xyz/reconcile` retry
  restarts at `Selecting`. When no node is healthier than the current target,
  `Selecting` now keeps that target and advances to `PreparingTarget`, re-running
  every gate. In v1.2.0 such a retry fell through to `Blocked` with
  `unexpected persisted phase "Selecting"`. The same fix applies to adopting
  the provider's current owner on first reconcile and to canceling a
  stabilization because the current owner recovered.
- **Failover after a completed transition.** Committing records the target
  as the new source, so `sourceNode == targetNode` after every success. v1.2.0
  rejected that equality in every phase except Committing, CleaningStaleOwners,
  Succeeded and Idle. So the next failover (`Succeeded -> Selecting`) was
  blocked with `InvalidStatus` (`source and target node are identical`), as
  was a cleanup-timeout `Degraded`, which no manual retry could fix. The check
  now applies only to the handoff phases (`PreparingTarget` through
  `VerifyingTraffic`). A retry that keeps the current target clears the
  duplicate source.
- **Probe-gate errors are visible.** The post-route probe-gate error is logged
  and written to `status.lastError` next to the recovery outcome, for every
  recovery policy. Under `CommitDegraded` it is also kept in the `Degraded`
  condition. The pre-route gate error is now logged too, and a failed probe
  status write names the probe.

### Upgrade notes

- Workarounds for these bugs can be removed after upgrading: extra RBAC for
  `failoverprobes/status` and `events.k8s.io` events, and hand-patching
  `status.phase` to get out of `Selecting`.
- Raw Kustomize installs pick up the new rules from `config/rbac/role.yaml`.
