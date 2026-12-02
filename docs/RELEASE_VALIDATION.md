# Release validation

Before a release, all of these must pass:

| Gate | Command | Covers |
|---|---|---|
| Unit and integration | `make test` | Decision engine (incl. the endpoint-less owner incident), budget, hysteresis, netcup client, agent, envtest controller runs |
| Chart schema | `make test` (`test/chart`) | The rendered chart is accepted by a real API server (server-side dry-run), CRD CEL rules included |
| Packaging | `make release-readiness` | helm lint, example values render, package, security defaults |
| End to end | `make test-e2e` | 4-node kind cluster: endpoint-driven failover, agent restart, deletion cleanup |
| Live canary (manual) | see below | The real netcup API |

The release workflow builds `linux/amd64` and `linux/arm64` images, signs the
image and the chart with cosign (keyless), and attaches SBOM and provenance
attestations.

## Live canary drill (per release, on a non-critical failover IP)

1. Install the release candidate with `paused: true` and check that `status.owner`
   matches the owner shown in the SCP UI or API.
2. Set `paused: false`. Cordon the owner and confirm that the address moves within
   `failureThreshold x intervalSeconds` plus the route time. Record the time.
3. Scale the gateway so the new owner has no local endpoint and confirm that it moves
   again.
4. Check `foip_route_budget_remaining` and `foip_provider_token_last_success_timestamp_seconds`.
5. Uncordon. The address must **not** move back.
