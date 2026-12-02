# One image, two binaries: /controller (Deployment) and /agent (DaemonSet).
FROM docker.io/library/golang:1.27 AS builder
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG VCS_REF=unknown
ARG BUILD_DATE=unknown

WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download
COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/

ENV CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH}
RUN --mount=type=cache,target=/root/.cache/go-build \
	go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o controller ./cmd/controller && \
	go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o agent ./cmd/agent

FROM builder AS e2e-builder
RUN --mount=type=cache,target=/root/.cache/go-build \
	go build -trimpath -ldflags="-s -w" -o fake-netcup ./cmd/fake-netcup

FROM scratch AS runtime
ARG VERSION=dev
ARG VCS_REF=unknown
ARG BUILD_DATE=unknown
LABEL org.opencontainers.image.source="https://github.com/thorion3006/foip-operator" \
      org.opencontainers.image.title="foip-operator" \
      org.opencontainers.image.description="Keeps a netcup failover IP on a node that can serve it" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${VCS_REF}" \
      org.opencontainers.image.created="${BUILD_DATE}"
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /workspace/controller /controller
COPY --from=builder /workspace/agent /agent
USER 65532:65532
ENTRYPOINT ["/controller"]

# E2E-only image: adds the fake netcup API.
FROM runtime AS e2e
COPY --from=e2e-builder /workspace/fake-netcup /fake-netcup

FROM runtime AS production
