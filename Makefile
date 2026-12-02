# Image URL to use all building/pushing image targets
RELEASE_VERSION ?= $(shell cat VERSION 2>/dev/null || echo unknown)
IMG ?= ghcr.io/thorion3006/foip-operator/operator:$(RELEASE_VERSION)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Prefer rootless-podman when available, then Podman, then Docker.
CONTAINER_TOOL ?= $(shell if command -v rootless-podman >/dev/null 2>&1; then echo rootless-podman; elif command -v podman >/dev/null 2>&1; then echo podman; elif command -v docker >/dev/null 2>&1; then echo docker; fi)

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec
# Let Go resolve the required toolchain automatically when the local shell is older
# than go.mod so repo targets keep working outside the flake/dev shell.
export GOTOOLCHAIN = auto

.PHONY: all
all: build

##@ General

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate CRDs (config/crd/bases, linked into the chart) and the reference ClusterRole.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd paths="./..." output:rbac:artifacts:config=config/rbac output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests with a real envtest API server.
	assets="$${KUBEBUILDER_ASSETS:-$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)}"; \
	KUBEBUILDER_ASSETS="$$assets" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

KIND_CLUSTER ?= foip-operator-test-e2e
KIND_PROVIDER ?= $(if $(filter rootless-podman podman,$(CONTAINER_TOOL)),podman,docker)

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { echo "Kind is not installed. Please install Kind manually."; exit 1; }
	@case "$$(KIND_EXPERIMENTAL_PROVIDER=$(KIND_PROVIDER) $(KIND) get clusters)" in *"$(KIND_CLUSTER)"*) echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; *) echo "Creating Kind cluster '$(KIND_CLUSTER)' with $(KIND_PROVIDER)..."; KIND_EXPERIMENTAL_PROVIDER=$(KIND_PROVIDER) $(KIND) create cluster --name $(KIND_CLUSTER) --config test/e2e/kind.yaml ;; esac

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests.
	trap '$(MAKE) cleanup-test-e2e' EXIT; \
	CONTAINER_TOOL=$(CONTAINER_TOOL) KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) KIND_EXPERIMENTAL_PROVIDER=$(KIND_PROVIDER) \
	go test -tags=e2e ./test/e2e/ -v -count=1 -timeout 30m

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@KIND_EXPERIMENTAL_PROVIDER=$(KIND_PROVIDER) $(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	"$(GOLANGCI_LINT)" run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

##@ Helm

HELM ?= helm
CHART_VERSION ?= $(RELEASE_VERSION)
HELM_OCI_REPOSITORY ?= oci://ghcr.io/thorion3006

.PHONY: helm-lint
helm-lint: ## Lint the Helm chart.
	$(HELM) lint charts/foip-operator

.PHONY: helm-package
helm-package: ## Package the Helm chart into dist/.
	mkdir -p dist
	$(HELM) package charts/foip-operator --version $(CHART_VERSION) --app-version $(CHART_VERSION) --destination dist/

.PHONY: helm-push
helm-push: helm-package ## Package and push the Helm chart to the fork's GHCR namespace.
	$(HELM) push dist/foip-operator-$(CHART_VERSION).tgz $(HELM_OCI_REPOSITORY)

.PHONY: release-readiness
release-readiness: ## Validate rendered packaging and release workflow contracts.
	./hack/validate-packaging.sh

.PHONY: version-check
version-check: ## Verify versioned files match VERSION.
	./hack/verify-version-sync.sh

.PHONY: sync-version
sync-version: ## Synchronize versioned files from VERSION.
	./hack/sync-version.sh

.PHONY: bump-version
bump-version: ## Set NEW_VERSION=... and synchronize versioned files.
	@test -n "$(NEW_VERSION)" || { echo "Set NEW_VERSION=<x.y.z>" >&2; exit 1; }
	./hack/sync-version.sh "$(NEW_VERSION)"

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build the controller, agent and helper binaries.
	go build -o bin/controller ./cmd/controller/
	go build -o bin/agent ./cmd/agent/
	go build -o bin/netcup-auth ./cmd/netcup-auth/
	go build -o bin/fake-netcup ./cmd/fake-netcup/

.PHONY: run
run: manifests generate fmt vet ## Run the controller from your host against the current kubeconfig (no leader election).
	POD_NAMESPACE=$${POD_NAMESPACE:-foip-system} go run ./cmd/controller/ --leader-elect=false --metrics-bind-address=0

.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(PODMAN_ENV_PREFIX) $(CONTAINER_TOOL) build $(PODMAN_TIMESTAMP_FLAG) \
		--build-arg VERSION=$(GIT_VERSION) \
		--build-arg VCS_REF=$(VCS_REF) \
		--build-arg BUILD_DATE=$(BUILD_DATE) \
		-t ${IMG} .

.PHONY: docker-build-e2e
docker-build-e2e: ## Build the image with the fake netcup API for e2e tests.
	$(PODMAN_ENV_PREFIX) $(CONTAINER_TOOL) build --target e2e $(PODMAN_TIMESTAMP_FLAG) \
		--build-arg VERSION=$(GIT_VERSION) \
		--build-arg VCS_REF=$(VCS_REF) \
		--build-arg BUILD_DATE=$(BUILD_DATE) \
		-t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
GIT_VERSION ?= $(shell git describe --tags --dirty --always 2>/dev/null || echo unknown)
VCS_REF ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
BUILD_TIMESTAMP ?= $(shell git show -s --no-show-signature --format=%ct HEAD 2>/dev/null || date +%s)
BUILD_DATE ?= $(shell date -u -d "@$(BUILD_TIMESTAMP)" +%Y-%m-%dT%H:%M:%SZ)
PODMAN_ENV_PREFIX ?= $(shell if [ "$(CONTAINER_TOOL)" = "rootless-podman" ] || [ "$(CONTAINER_TOOL)" = "podman" ]; then printf '%s' 'env -u SOURCE_DATE_EPOCH'; fi)
PODMAN_TIMESTAMP_FLAG ?= $(shell if [ "$(CONTAINER_TOOL)" = "rootless-podman" ] || [ "$(CONTAINER_TOOL)" = "podman" ]; then printf '%s %s' --timestamp "$(BUILD_TIMESTAMP)"; fi)
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	- $(PODMAN_ENV_PREFIX) $(CONTAINER_TOOL) buildx create --name foip-operator-builder
	$(PODMAN_ENV_PREFIX) $(CONTAINER_TOOL) buildx use foip-operator-builder
	- $(PODMAN_ENV_PREFIX) $(CONTAINER_TOOL) buildx build $(PODMAN_TIMESTAMP_FLAG) \
		--build-arg VERSION=$(GIT_VERSION) \
		--build-arg VCS_REF=$(VCS_REF) \
		--build-arg BUILD_DATE=$(BUILD_DATE) \
		--push --platform=$(PLATFORMS) --tag ${IMG} -f Dockerfile.cross .
	- $(PODMAN_ENV_PREFIX) $(CONTAINER_TOOL) buildx rm foip-operator-builder
	rm Dockerfile.cross

##@ Deployment (Helm is the only install path)

NAMESPACE ?= foip-system
HELM_VALUES ?=

.PHONY: deploy
deploy: manifests ## helm upgrade --install into the current kubeconfig with IMG.
	$(HELM) upgrade --install foip-operator charts/foip-operator -n $(NAMESPACE) --create-namespace \
		--set image.repository=$${IMG%:*} --set image.tag=$${IMG##*:} $(if $(HELM_VALUES),-f $(HELM_VALUES))

.PHONY: undeploy
undeploy: ## Uninstall the release (delete FailoverAddresses first so agents release the addresses).
	$(KUBECTL) delete failoveraddresses.foip.noshoes.xyz --all --wait=true --ignore-not-found
	$(HELM) uninstall foip-operator -n $(NAMESPACE)

##@ Dependencies

LOCALBIN ?= $(shell pwd)/bin
GOCACHE ?= $(LOCALBIN)/go-build-cache
GOLANGCI_LINT_CACHE ?= $(LOCALBIN)/golangci-lint-cache
export GOLANGCI_LINT_CACHE
export GOCACHE
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

KUBECTL ?= kubectl
KIND ?= kind
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint

CONTROLLER_TOOLS_VERSION ?= v0.20.1
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually" >&2; exit 1; }; printf '%s\n' "$$v" | sed -E 's/^v?([0-9]+)\.([0-9]+).*/release-\1.\2/')
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually" >&2; exit 1; }; printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')
GOLANGCI_LINT_VERSION ?= v2.15.0
GO_TOOLCHAIN_VERSION ?= $(shell go env GOVERSION 2>/dev/null || go version | awk '{print $$3}')

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN)
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path >/dev/null

.PHONY: envtest
envtest: $(ENVTEST)
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT)
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

define go-install-tool
@[ -f "$(1)-$(3)-$(GO_TOOLCHAIN_VERSION)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)-$(GO_TOOLCHAIN_VERSION)" ] || { set -e; package=$(2)@$(3); echo "Downloading $${package}"; rm -f "$(1)"; GOBIN="$(LOCALBIN)" GOTOOLCHAIN=auto go install $${package}; mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)-$(GO_TOOLCHAIN_VERSION)"; }; ln -sf "$$(realpath "$(1)-$(3)-$(GO_TOOLCHAIN_VERSION)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef
