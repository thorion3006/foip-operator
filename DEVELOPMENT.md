# Development

## Nix development shell

The repository provides a Nix flake for `x86_64-linux` and `aarch64-linux`.

Enter the development environment manually:

```bash
nix develop
```

The shell includes:

- Go 1.27
- `gopls` and Go tools
- `golangci-lint`
- `kubectl`
- Helm
- Kind

- `ko` and `skopeo`
- `direnv` and `nix-direnv`
- GNU Make, Git, `jq`, and `yq`

The repository-local `bin/` directory is added to `PATH`, allowing the Makefile to install and use pinned Kubebuilder tools such as `controller-gen` and `setup-envtest` without polluting the user profile.

## Direnv

The checked-in `.envrc` automatically loads the default flake development shell and reloads when `flake.nix` or `flake.lock` changes.

Install and enable `direnv` in your shell, then approve the repository once:

```bash
direnv allow
```

With `nix-direnv` enabled, entering the repository activates the cached Nix development environment automatically. Leaving the directory unloads it.

## Common workflows

```bash
make manifests generate   # CRDs (config/crd/bases, linked into the chart) and deepcopy
make test                 # unit tests, envtest integration tests and the chart dry-run
make lint
make release-readiness    # helm lint, render examples, package, assert security defaults
make test-e2e             # 4-node kind cluster, fake netcup API, real agents and kube-proxy
```

If `nix develop` fails in a git worktree with `unsupported extension name
extensions.refstorage`, use `nix develop path:.`.

Build the binaries (`controller`, `agent`, `netcup-auth`, `fake-netcup`):

```bash
make build
```

Build the image (both binaries in one image; the chart picks the command):

```bash
make docker-build
```

The release image tag and the chart version come from the root `VERSION`
file. Change it with `make bump-version NEW_VERSION=x.y.z`.

## Code map

| Path | Role |
|---|---|
| `api/v2` | `FailoverAddress` and `FailoverNode` |
| `internal/engine` | Pure ownership decisions and the route budget. No I/O: every rule is a table test |
| `internal/health` | Probes and the hysteresis tracker |
| `internal/controller` | Observation (Nodes, EndpointSlices, agents), the health loop, the reconciler, the LoadBalancer Service controller |
| `internal/provider` | Provider interface, netcup client, in-memory fake |
| `internal/agent` | Per-node address management over netlink |
| `cmd/fake-netcup` | HTTP fake of the netcup API with its rate limits, for e2e |
| `test/chart` | Renders the chart and dry-runs it against envtest |
| `test/e2e` | kind end-to-end tests |

When you change a decision rule, add a case to `internal/engine/engine_test.go`
first. Incidents from production belong there as named tests.

## Observability

See [ARCHITECTURE.md](ARCHITECTURE.md#observability) for metrics, conditions and
the shipped alerts. Traces go to `observability.otlp.endpoint` (OTLP/gRPC) when set.

Package and publish the Helm chart using the version from `VERSION`:

```bash
make helm-package
make helm-push
```

The default Helm OCI registry is:

```text
oci://ghcr.io/thorion3006
```

All release defaults can still be overridden per invocation:

```bash
make docker-build IMG=ghcr.io/example/foip-operator:test
make helm-package CHART_VERSION=<version>
make helm-push HELM_OCI_REPOSITORY=oci://ghcr.io/example
```

## Flake lock

After cloning, create or refresh the lock file with:

```bash
nix flake lock
```

Commit `flake.lock` so all contributors and CI use the same `nixpkgs` revision.
