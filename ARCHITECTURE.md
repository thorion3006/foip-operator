# Architecture (v2)

foip-operator v2 keeps a netcup failover IP (IPv4 /32 or an address inside a
routed IPv6 /64) on a node that can actually serve it, and moves it when that
stops being true. It was rewritten from scratch after running v1 in production
in production. The design follows from what went wrong there.

## Lessons from v1

| v1 behaviour | What happened in production | v2 answer |
|---|---|---|
| Health was checked only during a transition | A gateway rollout left the owner with 0 local endpoints. The IP stayed there for about 2h and nothing alerted | The owner is health-checked continuously. Local ready endpoints of the bound Services are a hard ownership invariant |
| 13-phase persisted state machine with status validation | Several releases fixed states that could not be left (`Selecting`, `source == target`, cleanup timeouts) | 5 phases. Decisions are recomputed from observations on every reconcile, and only the in-flight route is persisted |
| Probe results written to `FailoverProbe.status` | A forbidden status write counted as a failed probe, so every post-route check failed | Probe results stay in memory. Status holds a summary only |
| Agents patched `FailoverIp.status.localOwners` | Write contention with the controller on the same object | Each agent writes only its own `FailoverNode` object |
| Out-of-band provider changes went to `Blocked` | A manual route in the SCP always needed a second manual retry in the operator | Out-of-band routes are adopted (with an event). `spec.paused` gives full manual control |
| Task polling every 2s, 60s cooldown | Close to the SCP limit of 10 routes per 5 min and 20 per hour | A persisted route budget (8 per 5 min, 16 per hour by default) plus a minimum interval. The task is polled at most every 10s |
| Agent non-root with NET_ADMIN | `operation not permitted` (a non-root process gets no effective caps) | The agent runs as uid 0 with only NET_ADMIN, no privilege escalation, read-only root FS |
| No finalizer | Deleting the CR left the /32 on the node | A finalizer releases the address on every node first |
| Probes needed a hand-written `${targetNodeIP}:<nodePort>` | Easy to drift from the Service | `healthCheckNodePort` of bound `externalTrafficPolicy: Local` Services is probed automatically |
| IPv4 only, Kustomize install without the agent | n/a | IPv4 and IPv6. Helm is the only install path |

## Resources

```mermaid
flowchart LR
  FA[FailoverAddress<br/>cluster-scoped] --> C[controller<br/>Deployment, leader-elected]
  SVC[Service type=LoadBalancer<br/>loadBalancerClass foip.noshoes.xyz/netcup] --> C
  EPS[EndpointSlices] --> C
  N[Nodes] --> C
  FN[FailoverNode<br/>one per node] --> C
  C -->|route, verify| P[netcup SCP API]
  C -->|status.holders| FA
  C -->|status.loadBalancer| SVC
  FA --> A[agent<br/>DaemonSet, hostNetwork]
  A -->|add / remove address| NIC[node NIC]
  A -->|heartbeat, held addresses| FN
```

- **`FailoverAddress`** (cluster-scoped): one netcup failover IP. The spec holds
  the address, the credentials Secret, node eligibility, the Services that must
  have local endpoints on the owner, probes, the route budget and the
  post-route failure policy. Its status holds the owner, the holders, the
  in-flight transition, the route history and per-node health.
- **`FailoverNode`** (cluster-scoped, named after the Node, owned by it): written
  only by that node's agent. It reports a heartbeat, the interface it uses and the
  addresses it currently holds.
- **Services** with `loadBalancerClass: foip.noshoes.xyz/netcup` are bound to a
  `FailoverAddress`, either through the `foip.noshoes.xyz/address` annotation or
  through `spec.loadBalancerIP` (several Gateway API implementations set it from
  `Gateway.spec.addresses`). The controller writes `status.loadBalancer.ingress`,
  which kube-proxy, Cilium and other Service proxies program like any cloud LB IP.
  A Service of any class can be listed in `spec.services` instead, so
  endpoint-aware ownership also works while another LB controller (Cilium
  LB-IPAM, MetalLB, ...) owns the Service.

Nothing depends on a specific mesh, gateway or CNI. The operator reads only core
APIs (Nodes, Services, EndpointSlices). Any gateway or ingress controller works
when it is exposed through a Service (Envoy Gateway, Istio, Cilium Gateway,
Traefik, ingress-nginx, HAProxy or a plain Deployment), with or without a mesh.

## Health

A background prober (leader only) evaluates every eligible node for every
`FailoverAddress` once per `health.intervalSeconds`. A node passes a check
when all of these hold:

1. The Node exists, is `Ready=True`, is not cordoned and is not being deleted.
2. Its `FailoverNode` heartbeat is fresh (agent alive).
3. Every bound or listed Service has at least one ready endpoint on the node
   (EndpointSlice `nodeName`, `ready=true`).
4. For each such Service with `externalTrafficPolicy: Local`, the node's
   `healthCheckNodePort` answers `/healthz` with 200 (unless
   `health.serviceHealthCheck` is false).
5. Every `health.nodeProbes` entry passes against the node IP.

Results feed per-node counters. A node becomes **Healthy** after
`successThreshold` consecutive passes and **Failed** after `failureThreshold`
consecutive failures. Between the two it keeps its previous verdict
(hysteresis). Counters live in memory: after a leader change no node has a
verdict until enough checks ran, and nothing moves in the meantime.

`trafficProbes` dial the failover address itself (with a configurable Host and
SNI). They gate the end of a transition and run continuously to drive the
`PublicPathHealthy` condition and `foip_public_probe_success`, so an alert fires
even when failover is impossible (for example, no route budget left).

## Ownership decision

On every reconcile the controller observes the provider (cached for
`provider.syncSeconds` in steady state, polled during a transition) and
decides:

- **No owner yet:** adopt the provider's current server if it maps to an eligible
  node. Otherwise route to the best Healthy node.
- **Provider changed out of band:** adopt the new owner if it is an eligible node
  and emit `ExternalRouteAdopted`. A non-cluster server counts as a failed owner.
- **Owner Failed:** pick the best Healthy node. Healthy nodes are ranked by the
  number of local ready endpoints, then by name. A node with 0 endpoints is never
  a target. Then start a transition.
- **Owner Healthy, or no Verdict yet:** keep the owner. v2 never fails back to a
  "better" node, so a working owner is never moved.

## Transition

Only the in-flight transition is persisted (`status.transition`):

1. **Preparing**: `holders = [owner, target]`. The transition waits until the
   target's agent reports that it holds the address (timeout 60s, then the target
   is skipped for 5 min).
2. **Routing**: the route budget is checked first. Then the attempt is recorded in
   `status.routeHistory` **before** the PATCH, so a crash cannot lose budget
   accounting. The netcup task UUID is persisted.
3. The provider is polled until it reports the target (timeout
   `provider.routeTimeoutSeconds`). The task state is consulted on timeout.
   `owner` becomes the target as soon as the provider confirms it.
4. **Verifying**: `trafficProbes` must pass `successThreshold` times within
   `verifyTimeoutSeconds`. On success the previous owner keeps the address for
   `releaseDelaySeconds` to drain, then `holders = [owner]`.
5. On verification failure `postRouteFailurePolicy` applies:
   - `HoldDualOwnership` (default): keep both holders, set `Degraded`, keep
     probing, and release the old node when traffic recovers.
   - `Rollback`: route back to the previous owner if it is Healthy and budget
     allows. The failed target is then skipped for 10 min.
   - `Accept`: release the old node and report `Degraded`.

Phases shown in `status.phase`: `Pending`, `Ready`, `Preparing`, `Routing`,
`Verifying`, `Degraded`, `Paused`.

Fencing: leader election makes one controller the writer, and every status
write uses optimistic concurrency (resourceVersion). A conflict aborts the
reconcile before any provider call.

## Route budget

netcup allows 10 routing requests per 5 min and 20 per hour per account.
`status.routeHistory` keeps the attempts of the last hour.
`provider.maxRoutesPer5Min` (default 8) and `provider.maxRoutesPerHour`
(default 16) leave headroom for humans. `provider.minRouteIntervalSeconds`
(default 30) spaces attempts. A 429 sets `status.nextRouteAllowedAt` from
`Retry-After`. When failover is blocked by budget, the `RouteBudgetAvailable`
condition goes False and `foip_failover_blocked_total{reason="budget"}`
increases.

## Agent

The agent runs on every node with `hostNetwork`, as uid 0 with only
`NET_ADMIN`. It:

- adds `address/32` (or `/128`, with `nodad`) to the interface with the MAC in
  `foip.noshoes.xyz/primary-mac`. Without that annotation it uses the interface
  of the default route for the address family;
- removes an address only when this agent recorded holding it, or when it is the
  `spec.address` of some `FailoverAddress`, and this node is not a holder. It
  never touches other addresses;
- keeps the last desired state when the API server is unreachable. A partitioned
  owner keeps serving;
- never removes addresses on shutdown. A drain or upgrade must not drop
  traffic. Release happens only through `status.holders`;
- resyncs every 15s and on every change, which repairs drift;
- heartbeats `FailoverNode.status` every 10s.

## Deletion

The finalizer sets `holders = []`, waits until no fresh `FailoverNode` reports
the address (agents stale for more than 2 min are ignored), clears the
`status.loadBalancer` of bound Services, and then removes itself. The provider
route is left as it is.

## Observability

Metrics (labels are the `FailoverAddress` name, never the IP):

| Metric | Meaning |
|---|---|
| `foip_owner_info{failoveraddress,node}` | 1 for the current owner |
| `foip_owner_local_endpoints{failoveraddress}` | Ready local endpoints of bound Services on the owner |
| `foip_node_healthy{failoveraddress,node}` | 1 Healthy, 0 Failed, -1 no verdict |
| `foip_public_probe_success{failoveraddress}` | Last traffic-probe result |
| `foip_failovers_total{failoveraddress,reason}` | Routes started |
| `foip_failover_blocked_total{failoveraddress,reason}` | budget, no_candidate, provider_error, paused |
| `foip_route_budget_remaining{failoveraddress,window}` | 5m and 1h |
| `foip_provider_requests_total{operation,result}` | SCP calls |
| `foip_provider_token_last_success_timestamp_seconds{secret}` | Last good token refresh (the refresh token dies after 30 days unused) |
| `foip_agent_address_operations_total{operation,result}` | Agent netlink changes (`add`, `remove`, `normalize`) |
| `foip_agent_heartbeat_timestamp_seconds` | Agent liveness |

The chart ships a `PrometheusRule` (opt-in) with: owner has 0 local endpoints
for 2m (critical), public path down for 2m, failover blocked, token refresh
failing or older than 1h, and agent heartbeat stale.

Conditions: `Ready`, `OwnerHealthy`, `ProviderSynced`, `PublicPathHealthy`,
`RouteBudgetAvailable`, `EndpointCoverage` (False when an eligible node has no
local endpoint, which warns about bad gateway placement before it matters).

Traces: OTLP over gRPC when `OTEL_EXPORTER_OTLP_ENDPOINT` is set.
