# foip-operator

foip-operator keeps a [netcup](https://www.netcup.com) failover IP (IPv4, or an
address in a routed IPv6 /64) on a Kubernetes node that can actually serve it,
and moves it when that stops being true.

"Can serve it" means more than "the node is Ready". The owner must have a live
agent, a ready **local** endpoint of every Service bound to the address, and a
passing `healthCheckNodePort` and node probes. Checks run all the time, not
only during a failover. A node that stays Ready while its gateway pod moved
away loses the address within about 30 seconds.

It works with any gateway, ingress controller or mesh that is exposed through a
Kubernetes Service, and with any CNI or Service proxy that honours
`status.loadBalancer` (kube-proxy, Cilium and others). See
[examples/gateways](examples/gateways/README.md).

v2 is a rewrite based on running v1 in production. See
[ARCHITECTURE.md](ARCHITECTURE.md) for the design and the lessons behind it, and
[MIGRATION.md](MIGRATION.md) for [why to upgrade](MIGRATION.md#why-migrate)
from v1 and how to do it with no outage. Release notes:
[v2.0.2](https://github.com/thorion3006/foip-operator/releases/tag/v2.0.2).

This repository was developed with assistance from AI tools. Human review is
still expected for changes that affect production behavior, security or
release artifacts. It is a fork of
[niklasbeierl/foip-operator](https://github.com/niklasbeierl/foip-operator);
thanks to Niklas Beierl for the original project.

## How it works

- A **`FailoverAddress`** (cluster-scoped) describes one failover IP: the
  credentials Secret, which Services must have endpoints on the owner, probes,
  the netcup rate budget and what to do if traffic fails after a move.
- The **controller** (Deployment, leader-elected) checks every eligible node
  continuously, decides the owner, and routes the IP through the netcup SCP API
  within its rate limits (10 routes per 5 min, 20 per hour).
- The **agent** (DaemonSet, host network) adds the address to the owner's NIC
  (scope host, so it is never a source address or an advertised node address)
  and removes it from nodes that should no longer hold it. Each agent reports in
  its own `FailoverNode` object.
- A Service with `loadBalancerClass: foip.noshoes.xyz/netcup` gets the address
  in `status.loadBalancer`, so the operator is a real LoadBalancer
  implementation. A Service of any other class can be followed instead.

## Install

Prerequisites: Kubernetes 1.30 or later, Helm 3, and a netcup account with a
failover IP and the [SCP REST API](https://www.netcup.com/en/helpcenter/documentation/servercontrolpanel/api)
enabled.

### 1. Credentials

```sh
go run ./cmd/netcup-auth/ --namespace foip-system --secret-name netcup-scp
```

This runs the netcup device login in your browser and prints a
`kubectl create secret` command with `userId` and `refreshToken`. The refresh
token expires after 30 days without use. The operator uses it every minute, and
the `FoipProviderTokenStale` alert fires if refreshes fail. Use a separate
token for the operator, not the one you use for administration.

### 2. Nodes

Annotate every node that may own the address with its netcup server ID (from
the SCP URL):

```sh
kubectl annotate node <node> foip.noshoes.xyz/server-id=<server-id>
```

Optionally add `foip.noshoes.xyz/primary-mac=<mac>` to pick the interface.
Without it the agent uses the interface of the default route.

### 3. Chart and address

```yaml
# values.yaml
failoverAddresses:
  - name: public
    address: 192.0.2.10
    provider:
      netcup:
        credentialsSecret: netcup-scp
    trafficProbes:                       # optional, recommended
      - name: edge
        http: {scheme: HTTPS, port: 443, path: /healthz, host: health.example.com}
metrics:
  serviceMonitor: {enabled: true}        # needs the Prometheus Operator CRDs
  prometheusRule: {enabled: true}
```

```sh
helm install foip-operator oci://ghcr.io/thorion3006/foip-operator \
  --namespace foip-system --version 2.0.2 -f values.yaml
```

### 4. Point your gateway Service at it

```yaml
apiVersion: v1
kind: Service
metadata:
  name: public-gateway
  namespace: gateway
  annotations:
    foip.noshoes.xyz/address: public
spec:
  type: LoadBalancer
  loadBalancerClass: foip.noshoes.xyz/netcup
  externalTrafficPolicy: Local
  selector: {app: public-gateway}
  ports: [{name: https, port: 443, targetPort: 8443}]
```

Use `externalTrafficPolicy: Local` to keep client IPs. The operator then
requires a local endpoint on the owner and probes the Service's
`healthCheckNodePort` automatically.

If another controller must keep owning the Service (Cilium LB-IPAM, MetalLB, or
a gateway that cannot set `loadBalancerClass`), list it in the
`FailoverAddress` instead. Ownership is still endpoint-aware:

```yaml
spec:
  services:
    - namespace: gateway
      name: public-gateway
```

## Operating it

```console
$ kubectl get failoveraddress
NAME     ADDRESS        PHASE   OWNER   PUBLIC   AGE
public   192.0.2.10     Ready   node-a  True     3d

$ kubectl get failoveraddress public -o jsonpath='{range .status.nodes[*]}{.name}{"\t"}{.verdict}{"\t"}{.localEndpoints}{"\t"}{.reason}{"\n"}{end}'
node-a  Healthy  1
node-b  Healthy  1
node-c  Failed   0  NoLocalEndpoints gateway/public-gateway

$ kubectl get failovernodes
```

| You want to | Do |
|---|---|
| Move the address by hand | Set `spec.paused: true`, route it in the SCP UI or API, and the operator follows. Unpause when done. A manual route while unpaused is also adopted, with an `ExternalRouteAdopted` event |
| Drain a node | Cordon it. The address leaves within the failure window, before pods are evicted |
| See why it did not move | `kubectl describe failoveraddress <name>`: `status.nodes[].reason`, the `RouteBudgetAvailable` and `EndpointCoverage` conditions, and events |
| Remove it | `kubectl delete failoveraddress <name>`. Every agent drops the address first. Delete FailoverAddresses before uninstalling the chart |

Phases: `Pending`, `Ready`, `Preparing`, `Routing`, `Verifying`, `Degraded`,
`Paused`. `Ready=False` together with the `FoipOwnerHasNoLocalEndpoints`,
`FoipPublicPathDown` or `FoipFailoverBlocked` alerts means action is needed.

## Configuration reference

`kubectl explain failoveraddress.spec` documents every field. Defaults:

| Field | Default | Notes |
|---|---|---|
| `health.intervalSeconds` | 5 | Per node |
| `health.failureThreshold` | 6 | 30s before an owner counts as failed |
| `health.successThreshold` | 3 | Before a node can become a target |
| `health.serviceHealthCheck` | true | Probe `healthCheckNodePort` of `Local` Services |
| `provider.maxRoutesPer5Min` / `maxRoutesPerHour` | 8 / 16 | netcup allows 10 / 20 per account. Leave headroom for humans and other addresses |
| `provider.minRouteIntervalSeconds` | 30 | |
| `postRouteFailurePolicy` | HoldDualOwnership | Or `Rollback`, `Accept` |
| `releaseDelaySeconds` | 30 | The old owner keeps the address this long to drain |

Values for the chart are in [charts/foip-operator/values.yaml](charts/foip-operator/values.yaml).

## License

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
