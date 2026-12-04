# Changelog

## v2.0.2 - 2026-12-04

Upgrade in place from 2.0.x. On upgrade each owner re-adds its address once (a gap of microseconds).

### Fixed

- **The failover IP leaked into node address discovery.** The agent added the address with
  scope global, so node agents that publish a node's addresses treated it as one. On Talos,
  discovery advertised it as an address of the owning control plane and KubePrism on every
  node health-checked `<failover IP>:6443` outside KubeSpan, in cleartext over the public NIC.
  The agent now adds the address with scope host (still delivered locally, never chosen as a
  source address), and rewrites a copy it already holds in another form
  (`foip_agent_address_operations_total{operation="normalize"}`). IPv4 only: the kernel
  ignores the scope of IPv6 addresses, so an IPv6 failover address is still advertised.

## v2.0.1 - 2026-12-03

Fixes the v1 -> v2 upgrade. Upgrade from 2.0.0 or v1 in place.

### Fixed

- **CRD short name clash with v1.** The `FailoverAddress` CRD declared the short name `foip`,
  which v1's `FailoverIp` CRD also uses. While both existed the v2 CRD was not Established, so
  the v2 controller could not start, and Argo CD (which prunes v1 only after v2 is healthy)
  deadlocked mid-sync. The short name is now only `fa`. A test keeps v2 names clear of v1's.

## v2.0.0 - 2026-12-03

A rewrite based on running v1 in production. See [ARCHITECTURE.md](ARCHITECTURE.md)
for the design and [MIGRATION.md](MIGRATION.md) for the upgrade, which has no outage.

### Breaking

- New API `foip.noshoes.xyz/v2`: cluster-scoped `FailoverAddress` and `FailoverNode` replace
  `FailoverIp` and `FailoverProbe`. Probes are inline.
- Helm is the only install path. The Kustomize install (`config/default`) is gone.
- Binaries are `/controller` and `/agent` (were `/foip` and `/node-interface`).
- Chart values are restructured (`failoverAddresses`, `agent`, `metrics`).

### Added

- **Continuous owner health.** Every eligible node is checked every 5s with hysteresis: node
  Ready and not cordoned, a live agent, a ready **local** endpoint of each bound Service, the
  Service's `healthCheckNodePort`, and node probes. v1 checked health only during a
  transition, so an owner left with no gateway endpoint kept the IP (a production outage of
  about 2h). Targets are ranked by local endpoints. A node with none is never a target.
- **LoadBalancer implementation** for `loadBalancerClass: foip.noshoes.xyz/netcup`
  (`status.loadBalancer`). Services of any other class can be followed through
  `spec.services`. No dependency on a specific gateway, mesh or CNI.
- **Traffic probes** through the failover address gate each move and drive the
  `PublicPathHealthy` condition and `foip_public_probe_success`.
- **Route budget** that matches netcup's limits (10 per 5 min, 20 per hour), persisted, with
  `Retry-After` handling, the `RouteBudgetAvailable` condition and
  `foip_route_budget_remaining`.
- **IPv6**: an address inside a routed netcup /64, added as /128 without DAD.
- **Finalizer**: deleting a `FailoverAddress` releases the address on every node and clears
  bound Services.
- **Out-of-band routes are adopted** (event `ExternalRouteAdopted`). `spec.paused` follows the
  provider for manual control.
- Metrics `foip_owner_local_endpoints`, `foip_node_healthy`, `foip_failover_blocked_total`,
  `foip_provider_token_last_success_timestamp_seconds`, and others. An opt-in `PrometheusRule` with
  the matching alerts, and an optional `ServiceMonitor` and `NetworkPolicy`.
- `EndpointCoverage` condition: warns when an eligible node cannot take over.
- **Fenced transitions**: a route goes only to a node with a fresh `Healthy` verdict, never
  over a manual route seen while preparing, routing or verifying, and a failed rollback holds
  dual ownership instead of bouncing the route. Traffic verification counts only probes that
  started after the provider confirmed the route.
- Tests: a table-tested decision engine, envtest integration tests, a server-side chart
  dry-run, and a kind e2e test with a fake netcup API that enforces the real rate limits.
- The chart is signed with cosign.

### Fixed (compared with v1)

- The agent runs as uid 0 with only `NET_ADMIN`. As non-root, v1 could not add the address.
- OTLP settings render correctly in the chart.
- The agent never removes addresses on shutdown, so upgrades and drains keep traffic.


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
