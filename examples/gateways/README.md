# Gateways and ingress controllers

foip-operator only reads core APIs (Nodes, Services, EndpointSlices). Any gateway, ingress
controller or mesh works if its data plane is exposed through a Service. There are two ways
to connect one.

**A. foip owns the Service** (`loadBalancerClass: foip.noshoes.xyz/netcup`). The operator
writes `status.loadBalancer` and needs no other LoadBalancer controller. Bind the Service with
the `foip.noshoes.xyz/address: <FailoverAddress name>` annotation, or with
`spec.loadBalancerIP: <address>`. Some Gateway API implementations set `loadBalancerIP` from
`Gateway.spec.addresses`.

**B. Something else owns the Service** (Cilium LB-IPAM, MetalLB, the gateway's own defaults).
List the Service under `FailoverAddress.spec.services`. Ownership is still endpoint-aware.

Either way, use `externalTrafficPolicy: Local` so client IPs are preserved and only nodes with
a local endpoint answer. The operator probes the `healthCheckNodePort` automatically.

The snippets below are starting points. Check the field names against the version you run.

## Plain Service (any workload, no mesh)

```yaml
apiVersion: v1
kind: Service
metadata:
  name: edge
  annotations: {foip.noshoes.xyz/address: public}
spec:
  type: LoadBalancer
  loadBalancerClass: foip.noshoes.xyz/netcup
  externalTrafficPolicy: Local
  selector: {app: edge}
  ports: [{port: 443, targetPort: 8443}]
```

Run the gateway as a DaemonSet, or with required pod anti-affinity across the eligible nodes,
so every node can take over. The `EndpointCoverage` condition reports nodes that cannot.

## Envoy Gateway

```yaml
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: EnvoyProxy
metadata: {name: foip, namespace: envoy-gateway-system}
spec:
  provider:
    type: Kubernetes
    kubernetes:
      envoyService:
        type: LoadBalancer
        loadBalancerClass: foip.noshoes.xyz/netcup
        externalTrafficPolicy: Local
        annotations: {foip.noshoes.xyz/address: public}
```

Reference it from the GatewayClass or Gateway `parametersRef`.

## Istio (Gateway API)

Annotations from `Gateway.spec.infrastructure.annotations` reach the generated Service. Set
the class and the traffic policy with a `parametersRef` ConfigMap that overlays the Service:

```yaml
apiVersion: v1
kind: ConfigMap
metadata: {name: public-gw-options, namespace: istio-ingress}
data:
  service: |
    spec:
      loadBalancerClass: foip.noshoes.xyz/netcup
      externalTrafficPolicy: Local
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {name: public, namespace: istio-ingress}
spec:
  gatewayClassName: istio
  infrastructure:
    annotations: {foip.noshoes.xyz/address: public}
    parametersRef: {group: "", kind: ConfigMap, name: public-gw-options}
  listeners: [{name: https, port: 443, protocol: HTTPS}]
```

Or keep the existing Service and use option B: `services: [{namespace: istio-ingress, name: istio-gateway}]`.

## ingress-nginx (Helm values)

```yaml
controller:
  kind: DaemonSet
  service:
    type: LoadBalancer
    loadBalancerClass: foip.noshoes.xyz/netcup
    externalTrafficPolicy: Local
    annotations: {foip.noshoes.xyz/address: public}
```

## Traefik (Helm values)

```yaml
deployment: {kind: DaemonSet}
service:
  type: LoadBalancer
  annotations: {foip.noshoes.xyz/address: public}
  spec:
    loadBalancerClass: foip.noshoes.xyz/netcup
    externalTrafficPolicy: Local
```

## Cilium Gateway API / Cilium LB-IPAM

Keep Cilium as the Service's LoadBalancer controller (its LB-IPAM pool holds the failover IP)
and use option B.
