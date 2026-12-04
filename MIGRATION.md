# Migrating from v1 to v2

## Why migrate

v1 checks the owner only while a failover is running. Between failovers it
trusts node readiness alone, and it keeps a large persisted state machine that
needed several fixes for states it could not leave. Running it in production showed
where that breaks. v2 changes:

| Problem in v1 | What happened | v2 |
|---|---|---|
| The owner was checked only during a failover | A gateway rollout left the owner with no local gateway endpoint while every node stayed `Ready`. The address stayed there for about 2 hours and nothing alerted | The owner is checked all the time. Local ready endpoints of the bound Services and their `healthCheckNodePort` are part of ownership. A broken owner is replaced within about 30 seconds by the node with the most endpoints, and alerts fire |
| 13-phase persisted state machine | Several releases fixed stuck states (`Selecting`, `source == target`, cleanup timeouts) | 5 phases. Decisions are recomputed from observations on every reconcile; only the in-flight route is persisted |
| Probe results written to `FailoverProbe.status` | A forbidden status write counted as a failed probe, so every post-route check failed | Probe verdicts stay in memory with hysteresis |
| Agents and controller wrote the same `FailoverIp` status | Write contention | Each agent writes only its own `FailoverNode` |
| Manual routes went to `Blocked` | Every manual route in the SCP needed a second manual retry in the operator | Out-of-band routes are adopted with an event. `paused: true` is the manual mode |
| Only a cooldown in front of the netcup API | Close to the account limit of 10 routes per 5 min and 20 per hour, which also locks out humans | A route budget (8 / 16 by default) with a `RouteBudgetAvailable` condition, metric and alert. A blocked failover is visible |
| No token monitoring | The offline refresh token expires after 30 days without use | Token-health metric and the `FoipProviderTokenStale` alert |
| Agent ran non-root with `NET_ADMIN` | `operation not permitted`; installs needed a security-context override | The agent runs as uid 0 with only `NET_ADMIN` and a read-only root filesystem by default |
| No finalizer | Deleting the CR left the address on the node | A finalizer releases the address from every node first |
| Hand-written probe on `${targetNodeIP}:<nodePort>` | Easy to drift from the Service | `healthCheckNodePort` is probed automatically |
| OTLP env rendered wrongly by the chart | Installs patched the Deployment by hand | Fixed; tracing is on when `observability.otlp.endpoint` is set |
| IPv4 only; Kustomize install without the agent | n/a | IPv4 and IPv6. A real `LoadBalancerClass` (`foip.noshoes.xyz/netcup`), or follow a Service of any class, so any gateway, ingress controller or mesh works. Helm only, chart signed with cosign |

## How the upgrade works

v2 replaces `FailoverIp` and `FailoverProbe` (namespaced, `foip.noshoes.xyz/v1`)
with `FailoverAddress` and `FailoverNode` (cluster-scoped, `foip.noshoes.xyz/v2`).
The node annotations (`server-id`, `primary-mac`) and the credentials Secret
format do not change.

The upgrade does not cause an outage. v1 has no finalizer and its agent never
removes the address on shutdown, so the address stays on the current owner
while the workloads are swapped. v2 starts **paused**, adopts the provider's
current owner, and only takes over routing once you unpause it.

## 1. Before you start

- Use 2.0.1 or later. In 2.0.0 the `FailoverAddress` CRD declared the short name `foip`, which
  v1's `FailoverIp` CRD also uses, so the v2 CRD is not Established while the v1 CRDs exist. A
  GitOps tool that prunes the v1 CRDs only after the v2 CRDs are healthy (Argo CD) then waits
  forever. If you are stuck there, delete the v1 node agent DaemonSet, then the `failoverips` and
  `failoverprobes` CRDs; the address stays on the owner's NIC.

- `kubectl get failoverip -A` shows the address `Succeeded` on a node. Note it.
- Check that the provider agrees, in the SCP UI or API.
- Keep the v1 values file for a rollback.

## 2. Install the v2 CRDs

Helm installs `crds/` only on `helm install`, never on upgrade:

```sh
kubectl apply --server-side -f https://raw.githubusercontent.com/thorion3006/foip-operator/v2.0.2/config/crd/bases/foip.noshoes.xyz_failoveraddresses.yaml
kubectl apply --server-side -f https://raw.githubusercontent.com/thorion3006/foip-operator/v2.0.2/config/crd/bases/foip.noshoes.xyz_failovernodes.yaml
```

Renderers that template CRDs as ordinary manifests (for example kustomize
`helmCharts` with `includeCRDs: true`, or Argo CD) apply them with the release.

## 3. Translate the values

| v1 (`failoverIps[]`) | v2 (`failoverAddresses[]`) |
|---|---|
| `name`, `ip` | `name`, `address` |
| `secretName` | `provider.netcup.credentialsSecret` |
| `providerCooldownSeconds: 300` | `provider.minRouteIntervalSeconds`, plus the budget `provider.maxRoutesPer5Min` / `maxRoutesPerHour` |
| `failureThreshold`, `stabilizationSeconds` | `health.failureThreshold` x `health.intervalSeconds` (default 6 x 5s = 30s) |
| `recoveryThreshold` | `health.successThreshold` |
| `preferCurrentOwner: true` | always on: a working owner is never moved |
| `recoveryPolicy: HoldDualOwnership \| RollbackProvider \| CommitDegraded \| ManualIntervention` | `postRouteFailurePolicy: HoldDualOwnership \| Rollback \| Accept` (for manual control use `paused: true`) |
| PreRoute probe on `${targetNodeIP}:<healthCheckNodePort>` | not needed: list the Service in `services` and its `healthCheckNodePort` is probed automatically, plus EndpointSlice readiness |
| PostRoute probe on the public name | `trafficProbes` (they dial the failover address; set `host`) |
| `Kubernetes` probe type | `services` (endpoint readiness), or a TCP/HTTP `nodeProbes` entry |
| `nodeInterface.podSecurityContext` running as root | the default now (uid 0, NET_ADMIN only). Remove the override |
| `observability.metrics/traces.enabled` | `metrics.enabled`; traces are on when `observability.otlp.endpoint` is set |

Add `paused: true` to every address for the first rollout.

## 4. Upgrade

```sh
helm upgrade foip-operator oci://ghcr.io/thorion3006/foip-operator --version 2.0.2 \
  -n foip-system -f values-v2.yaml
```

Helm deletes the v1 Deployment, the DaemonSet and the chart-managed `FailoverIp`
objects. The address stays on the owner's NIC.

Check the result:

```sh
kubectl get failoveraddress            # PHASE Paused, OWNER = the v1 owner
kubectl get failovernodes              # the owner lists the address
kubectl get failoveraddress public -o jsonpath='{.status.nodes}'   # verdicts and local endpoints
```

All nodes that should be able to take over must become `Healthy`. A node
showing `NoLocalEndpoints` cannot take over. Fix the workload placement (see
`EndpointCoverage`) before you unpause.

## 5. Unpause

Remove `paused: true` and upgrade again. The phase becomes `Ready` without any
route call (`foip_failovers_total` stays at 0).

## 6. Clean up

```sh
kubectl delete crd failoverips.foip.noshoes.xyz failoverprobes.foip.noshoes.xyz
```

Optional, later: move the gateway Service to
`loadBalancerClass: foip.noshoes.xyz/netcup` and drop the other LoadBalancer
controller for this address. `loadBalancerClass` is immutable, so the Service
must be recreated, which is a short interruption. Keeping `services:` is fully
supported.

## Rollback

`helm rollback foip-operator` to the v1 revision, re-apply the v1 `FailoverIp`
if Helm did not, and delete the `FailoverAddress` objects **after** v1 has
adopted the owner. Deleting a `FailoverAddress` releases the address on every
node.

## Example: Cilium LB-IPAM in front of an Istio gateway

A common v1 setup: Cilium LB-IPAM owns the gateway Service, v1 used a
`PreRoute` probe on the `healthCheckNodePort` and a `PostRoute` HTTPS probe on
the public name. The v2 values:

```yaml
failoverAddresses:
  - name: public
    address: 192.0.2.10
    paused: true                       # remove after step 4
    provider:
      netcup:
        credentialsSecret: netcup-scp
      maxRoutesPer5Min: 8
      maxRoutesPerHour: 16
      minRouteIntervalSeconds: 30
    # Cilium keeps owning the Service; foip follows its endpoints and probes
    # its healthCheckNodePort on every node.
    services:
      - namespace: istio-ingress
        name: istio-gateway
    trafficProbes:
      - name: edge
        http:
          scheme: HTTPS
          port: 443
          path: /healthz
          host: health.example.com
    postRouteFailurePolicy: HoldDualOwnership
controller:
  replicas: 2
metrics:
  enabled: true
observability:
  otlp:
    endpoint: <your OTLP collector endpoint>
    insecure: true
```

- Remove any hand-written patch that set the OTLP environment on the v1
  Deployment: the chart renders it correctly now.
- Remove the `nodeInterface.podSecurityContext` override: running the agent as
  root with only `NET_ADMIN` is the v2 default.
- GitOps renderers that template CRDs as ordinary manifests (kustomize
  `helmCharts` with `includeCRDs: true`, Argo CD) need no separate CRD step.
- Egress from the controller is unchanged: it reaches node IPs on the
  `healthCheckNodePort` and the public address on 443.
- Runbooks that re-triggered the operator after a manual route are no longer
  needed: manual routes are adopted, and `paused: true` is the manual mode.
