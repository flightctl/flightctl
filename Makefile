# Enable BuildKit for all container builds
export DOCKER_BUILDKIT=1
export BUILDKIT_PROGRESS=plain

# --- Container Registry Configuration ---
# Use environment variables if they exist, otherwise use these defaults.
# This allows the CI pipeline to easily override them.
REGISTRY       ?= localhost
REGISTRY_OWNER ?= flightctl
REGISTRY_OWNER_TESTS ?= flightctl-tests

ROOT_DIR := $(or ${ROOT_DIR},$(shell dirname $(realpath $(firstword $(MAKEFILE_LIST)))))
GOBASE=$(ROOT_DIR)
GOBIN=$(ROOT_DIR)/bin/
GO_BUILD_FLAGS := ${GO_BUILD_FLAGS}
GO_FILES = $(shell find $(ROOT_DIR)/ -name "*.go" -not -path "$(ROOT_DIR)/bin" -not -path "$(ROOT_DIR)/packaging/*")
TIMEOUT ?= 30m
GOOS = $(shell go env GOOS)
GOARCH = $(shell go env GOARCH)
OS ?= el9
RPM_MOCK_ROOT_DEFAULT = centos-stream+epel-next-9-x86_64

VERBOSE ?= false

SOURCE_GIT_TAG ?=$(shell $(ROOT_DIR)/hack/current-version)
SOURCE_GIT_TREE_STATE ?=$(shell ( ( [ ! -d "$(ROOT_DIR)/.git/" ] || git -C $(ROOT_DIR) diff --quiet ) && echo 'clean' ) || echo 'dirty')
SOURCE_GIT_COMMIT ?=$(shell (git -C $(ROOT_DIR) rev-parse "HEAD^{commit}" 2>/dev/null || echo "unknown") | cut -c1-9)
BIN_TIMESTAMP ?=$(shell date +'%Y%m%d')
SOURCE_GIT_TAG_NO_V = $(shell echo $(SOURCE_GIT_TAG) | sed 's/^v//')
MAJOR = $(shell echo $(SOURCE_GIT_TAG_NO_V) | awk -F'[._~-]' '{print $$1}')
MINOR = $(shell echo $(SOURCE_GIT_TAG_NO_V) | awk -F'[._~-]' '{print $$2}')
PATCH = $(shell echo $(SOURCE_GIT_TAG_NO_V) | awk -F'[._~-]' '{print $$3}')

# If a FIPS-validated Go toolset is found, build in FIPS mode unless explicitly disabled by the user using DISABLE_FIPS="true"
FIPS_VALIDATED_TOOLSET = $(shell go env GOVERSION | grep -q "Red Hat" && echo "true" || echo "false")
GOENV = $(if $(filter true,$(DISABLE_FIPS)),CGO_ENABLED=0 GOFIPS140=off,$(if $(filter true,$(FIPS_VALIDATED_TOOLSET)),CGO_ENABLED=1 CGO_CFLAGS=-flto GOEXPERIMENT=strictfipsruntime GOFIPS140=v1.0.0,CGO_ENABLED=0 GOFIPS140=off))

ifeq ($(DEBUG),true)
	# throw all the debug info in!
	LD_FLAGS :=
	GC_FLAGS := -gcflags "all=-N -l"
else
	# strip debug info, but keep symbols
	LD_FLAGS := -w
	GC_FLAGS :=
endif

# --- Branding Overrides ---
# Set DEFAULT_AAP_APP_NAME to override the OAuth application name registered
# in AAP Gateway (e.g. DEFAULT_AAP_APP_NAME="Edge Manager" for downstream).
DEFAULT_AAP_APP_NAME ?=

GO_LD_FLAGS = $(GC_FLAGS) -ldflags "\
	-X github.com/flightctl/flightctl/pkg/version.majorFromGit=$(MAJOR) \
	-X github.com/flightctl/flightctl/pkg/version.minorFromGit=$(MINOR) \
	-X github.com/flightctl/flightctl/pkg/version.patchFromGit=$(PATCH) \
	-X github.com/flightctl/flightctl/pkg/version.versionFromGit=$(SOURCE_GIT_TAG) \
	-X github.com/flightctl/flightctl/pkg/version.commitFromGit=$(SOURCE_GIT_COMMIT) \
	-X github.com/flightctl/flightctl/pkg/version.gitTreeState=$(SOURCE_GIT_TREE_STATE) \
	-X github.com/flightctl/flightctl/pkg/version.buildDate=$(BIN_TIMESTAMP) \
	$(if $(DEFAULT_AAP_APP_NAME),-X \"main.defaultAAPOAuthAppName=$(DEFAULT_AAP_APP_NAME)\") \
	$(LD_FLAGS)"
GO_BUILD_FLAGS += $(GO_LD_FLAGS)

# Removed .EXPORT_ALL_VARIABLES as it forces evaluation of all variables (even lazy ones)
# causing massive slowdown. Export only what's needed explicitly above.

all: build build-containers

.PHONY: help
help:
	@echo "Targets:"
	@echo "    generate:        regenerate all generated files"
	@echo "    tidy:            tidy go mod"
	@echo "    lint:            run golangci-lint"
	@echo "    lint-comment-artifacts: fail on plan/design/AC tags in Go comments"
	@echo "    rpmlint:         run rpmlint on RPM spec file"
	@echo "    lint-openapi:    run spectral to lint and rulecheck the OpenAPI spec"
	@echo "    lint-docs:       run markdownlint on documentation"
	@echo "    lint-diagrams:   verify that diagrams from Excalidraw have the source code embedded"
	@echo "    lint-helm:       run helm lint"
	@echo "    spellcheck-docs: run markdown-spellcheck on documentation"
	@echo "    fix-spelling:    run markdown-spellcheck interactively to fix spelling issues"
	@echo "    build:           run all builds"
	@echo "    integration-test: run integration tests (starts testcontainers, stops them on exit)"
	@echo "    start-integration-services: start Postgres/Redis/Alertmanager for integration tests"
	@echo "    stop-integration-services: stop those containers and remove the env file"
	@echo "    fetch-test-images: get the public images that e2e tests and the kind deployment use"
	@echo "    update-test-images: pin the public images that tests use to their current content"
	@echo "    publish-test-images: copy the pinned images to the mirror (main does this, needs a registry login)"
	@echo "    unit-test:       run unit tests"
	@echo "    test:            run all tests"
	@echo "    deploy:          deploy flightctl-server and db as pods in kind"
	@echo "    redeploy-*       redeploy the api,worker,periodic,alert-exporter containers in kind"
	@echo "    deploy-db:       deploy only the database as a container, for testing"
	@echo "    deploy-kv:       deploy only the key-value store as a container, for testing"
	@echo "    deploy-quadlets: deploy the complete Flight Control service using Quadlets"
	@echo "                     (includes proper startup ordering: DB -> KV -> other services)"
	@echo "    clean:           clean up all containers and volumes"
	@echo "    clean-all:       full cleanup including containers and bin directory"
	@echo "    clean-e2e-images: clean up e2e test images (app and device) from both regular and root podman"
	@echo "    clean-aux: remove E2E aux containers (registry, git server, prometheus, trustify) for fresh e2e runs"
	@echo "    start-registry:  start E2E registry container (reuse=true)"
	@echo "    start-git-server: start E2E git server container (reuse=true)"
	@echo "    start-prometheus: start E2E prometheus container (reuse=true)"
	@echo "    start-trustify:  start E2E Trustify (vulnerability scanner) containers"
	@echo "    start-aux: start all E2E aux containers (registry, git-server, prometheus)"
	@echo "    rebuild-containers: force rebuild all containers"
	@echo "    fips-validate:     validate FIPS compliance of built container images"
	@echo "    bundle-containers: bundle all flightctl containers into tar archive"
	@echo "    cluster:         create a kind cluster and load the flightctl-server image"
	@echo "    clean-cluster:   kill the kind cluster only"
	@echo "    clean-quadlets:  clean up all systemd services and quadlet files"
	@echo "    rpm/deb:         generate rpm or debian packages"
	@echo "    verify-rpm-install: verify package-mode and image-mode RPM install paths (requires podman, bin/rpm)"
	@echo ""
	@echo "CI/CD Targets:"
	@echo "    login:           login to container registry (requires REGISTRY_USER env var)"
	@echo "    push-containers: push all containers to registry"
	@echo "    ci-build:        full CI build and push process"
	@echo ""
	@echo "Environment Variables for CI:"
	@echo "    REGISTRY:        container registry (default: localhost)"
	@echo "    REGISTRY_OWNER:  registry owner/organization (default: flightctl)"
	@echo "    REGISTRY_OWNER_TESTS:  test registry owner/organization (default: flightctl-tests)"
	@echo "    REGISTRY_USER:   registry username for login"

.PHONY: publish
publish: build-containers
	hack/publish_containers.sh

generate: generate-mirror-embed
	go generate -v $(shell go list ./... | grep -v -e api/grpc)

generate-proto:
	go generate -v ./api/grpc/...

tidy:
	git ls-files go.mod '**/*go.mod' -z | xargs -0 -I{} bash -xc 'cd $$(dirname {}) && go mod tidy -v'

build: bin build-cli build-pam-issuer build-phase-launcher
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) \
		./cmd/devicesimulator \
		./cmd/flightctl-agent \
		./cmd/flightctl-api \
		./cmd/flightctl-periodic \
		./cmd/flightctl-remote-access \
		./cmd/flightctl-worker \
		./cmd/flightctl-delta-worker \
		./cmd/flightctl-alert-exporter \
		./cmd/flightctl-alertmanager-proxy \
		./cmd/flightctl-userinfo-proxy \
		./cmd/flightctl-db-migrate \
		./cmd/flightctl-backup \
		./cmd/flightctl-restore \
		./cmd/flightctl-migrate \
		./cmd/flightctl-telemetry-gateway \
		./cmd/flightctl-catalog-collector \
		./cmd/flightctl-standalone

bin/flightctl-agent: bin $(GO_FILES)
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-agent

build-cli: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl

build-multiarch-clis: bin
	./hack/build_multiarch_clis.sh

build-agent: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-agent
	$(MAKE) build-phase-launcher

.PHONY: build-phase-launcher
build-phase-launcher: bin
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-phase-launcher

build-api: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-api

build-pam-issuer: bin
	$(GOENV) GOOS=linux GOARCH=$(GOARCH) CGO_ENABLED=1 CGO_CFLAGS="$$CGO_CFLAGS -D_GNU_SOURCE" CGO_LDFLAGS="-ldl" go build -tags linux -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-pam-issuer

DEV_VM_SRC := $(wildcard $(ROOT_DIR)/test/cmd/dev-vm/*.go)

bin/flightctl-dev-vm: bin $(DEV_VM_SRC)
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) CGO_ENABLED=1 go build -buildvcs=false -o $@ ./test/cmd/dev-vm/

build-db-migrate: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-db-migrate

build-restore: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-restore

build-backup: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-backup

build-migrate: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-migrate

build-worker: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-worker

build-delta-worker: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-delta-worker

# libostree requires CGO; tags match the oci-delta RPM (skip unused graph-driver headers).
OCI_DELTA_REF ?= 45baae628ce3fa5fa2071a702426487dcf1f5e0b
OCI_DELTA_TAGS ?= exclude_graphdriver_aufs exclude_graphdriver_btrfs exclude_graphdriver_zfs

install-oci-delta: bin
	$(GOENV) CGO_ENABLED=1 GOOS=$(GOOS) GOARCH=$(GOARCH) GOBIN=$(GOBIN) go install -tags "$(OCI_DELTA_TAGS)" github.com/containers/oci-delta@$(OCI_DELTA_REF)

build-periodic: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-periodic

build-alert-exporter: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-alert-exporter

build-catalog-collector: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-catalog-collector

build-alertmanager-proxy: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-alertmanager-proxy

build-userinfo-proxy: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-userinfo-proxy

build-telemetry-gateway: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-telemetry-gateway

build-imagebuilder-api: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-imagebuilder-api

build-imagebuilder-worker: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-imagebuilder-worker

build-remote-access: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-remote-access

build-devicesimulator: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/devicesimulator

build-standalone: bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN) ./cmd/flightctl-standalone

MIRROR_EMBED_SOURCES := deploy/helm/helm-chart-opts.yaml \
	deploy/helm/flightctl/Chart.yaml \
	packaging/images/el9/images.yaml \
	packaging/images/el10/images.yaml \
	packaging/images/rhel9/images.yaml \
	packaging/images/rhel10/images.yaml \
	packaging/rpm/flightctl.spec

MIRROR_EMBED_OUT := scripts/air-gap/mirror-images/embedded_data_generated.go

$(MIRROR_EMBED_OUT): $(MIRROR_EMBED_SOURCES)
	@echo "  GEN     $(MIRROR_EMBED_OUT)"
	go run ./scripts/air-gap/generate-embed/ $(MIRROR_EMBED_SOURCES) > $(MIRROR_EMBED_OUT).tmp && mv $(MIRROR_EMBED_OUT).tmp $(MIRROR_EMBED_OUT)

generate-mirror-embed: $(MIRROR_EMBED_OUT)

build-mirror-images: generate-mirror-embed bin
	$(GOENV) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false $(GO_BUILD_FLAGS) -o $(GOBIN)/flightctl-mirror-images ./scripts/air-gap/mirror-images

# Container builds
flightctl-api-container: packaging/images/$(OS)/Containerfile.api go.mod go.sum $(GO_FILES)
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.api -t flightctl-api-$(OS):latest -t quay.io/flightctl/flightctl-api-$(OS):$(SOURCE_GIT_TAG) .

flightctl-pam-issuer-container: packaging/images/$(OS)/Containerfile.pam-issuer go.mod go.sum $(GO_FILES)
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.pam-issuer -t flightctl-pam-issuer-$(OS):latest -t quay.io/flightctl/flightctl-pam-issuer-$(OS):$(SOURCE_GIT_TAG) .

flightctl-db-setup-container: packaging/images/$(OS)/Containerfile.db-setup deploy/scripts/setup_database_users.sh deploy/scripts/setup_database_users.sql
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.db-setup \
		-t flightctl-db-setup-$(OS):latest -t quay.io/flightctl/flightctl-db-setup-$(OS):$(SOURCE_GIT_TAG) .

# Both worker images contain the same vm-to-quadlet and helm binaries, compiled
# from pinned commits in stages that are identical in the two Containerfiles.
# Building these stages first lets both images take them from the layer cache.
# Otherwise a parallel build compiles each tool twice at the same time.
WORKER_TOOL_STAGES := vm-to-quadlet-build helm-build
WORKER_TOOL_TARGETS := $(addprefix worker-tool-stage-,$(WORKER_TOOL_STAGES))
.PHONY: $(WORKER_TOOL_TARGETS)
$(WORKER_TOOL_TARGETS): worker-tool-stage-%:
	podman build --target $* -f packaging/images/$(OS)/Containerfile.worker .

flightctl-worker-container flightctl-delta-worker-container: | $(WORKER_TOOL_TARGETS)

# The compile stage of the delta worker installs many packages and does not need
# the tools. As a target of its own, it does not have to wait for them.
.PHONY: delta-worker-build-stage
delta-worker-build-stage:
	podman build --target build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.delta-worker .

flightctl-delta-worker-container: | delta-worker-build-stage

flightctl-worker-container: packaging/images/$(OS)/Containerfile.worker go.mod go.sum $(GO_FILES)
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.worker -t flightctl-worker-$(OS):latest -t quay.io/flightctl/flightctl-worker-$(OS):$(SOURCE_GIT_TAG) .

flightctl-delta-worker-container: packaging/images/$(OS)/Containerfile.delta-worker go.mod go.sum $(GO_FILES)
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.delta-worker -t flightctl-delta-worker-$(OS):latest -t quay.io/flightctl/flightctl-delta-worker-$(OS):$(SOURCE_GIT_TAG) .

flightctl-periodic-container: packaging/images/$(OS)/Containerfile.periodic go.mod go.sum $(GO_FILES)
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.periodic -t flightctl-periodic-$(OS):latest -t quay.io/flightctl/flightctl-periodic-$(OS):$(SOURCE_GIT_TAG) .

flightctl-alert-exporter-container: packaging/images/$(OS)/Containerfile.alert-exporter go.mod go.sum $(GO_FILES)
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.alert-exporter -t flightctl-alert-exporter-$(OS):latest -t quay.io/flightctl/flightctl-alert-exporter-$(OS):$(SOURCE_GIT_TAG) .

flightctl-catalog-collector-container: packaging/images/$(OS)/Containerfile.catalog-collector go.mod go.sum $(GO_FILES)
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.catalog-collector -t flightctl-catalog-collector-$(OS):latest -t quay.io/flightctl/flightctl-catalog-collector-$(OS):$(SOURCE_GIT_TAG) .

flightctl-alertmanager-proxy-container: packaging/images/$(OS)/Containerfile.alertmanager-proxy go.mod go.sum $(GO_FILES)
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.alertmanager-proxy -t flightctl-alertmanager-proxy-$(OS):latest -t quay.io/flightctl/flightctl-alertmanager-proxy-$(OS):$(SOURCE_GIT_TAG) .

flightctl-multiarch-cli-container: packaging/images/$(OS)/Containerfile.cli-artifacts go.mod go.sum $(GO_FILES)
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.cli-artifacts -t flightctl-cli-artifacts-$(OS):latest -t quay.io/flightctl/flightctl-cli-artifacts-$(OS):$(SOURCE_GIT_TAG) .

flightctl-userinfo-proxy-container: packaging/images/$(OS)/Containerfile.userinfo-proxy go.mod go.sum $(GO_FILES)
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.userinfo-proxy -t flightctl-userinfo-proxy-$(OS):latest -t quay.io/flightctl/flightctl-userinfo-proxy-$(OS):$(SOURCE_GIT_TAG) .

flightctl-telemetry-gateway-container: packaging/images/$(OS)/Containerfile.telemetry-gateway go.mod go.sum $(GO_FILES)
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.telemetry-gateway -t flightctl-telemetry-gateway-$(OS):latest -t quay.io/flightctl/flightctl-telemetry-gateway-$(OS):$(SOURCE_GIT_TAG) .

flightctl-imagebuilder-api-container: packaging/images/$(OS)/Containerfile.imagebuilder-api go.mod go.sum $(GO_FILES)
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.imagebuilder-api -t flightctl-imagebuilder-api-$(OS):latest -t quay.io/flightctl/flightctl-imagebuilder-api-$(OS):$(SOURCE_GIT_TAG) .

flightctl-imagebuilder-worker-container: packaging/images/$(OS)/Containerfile.imagebuilder-worker go.mod go.sum $(GO_FILES)
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.imagebuilder-worker -t flightctl-imagebuilder-worker-$(OS):latest -t quay.io/flightctl/flightctl-imagebuilder-worker-$(OS):$(SOURCE_GIT_TAG) .

flightctl-remote-access-container: packaging/images/$(OS)/Containerfile.remote-access go.mod go.sum $(GO_FILES)
	podman build \
		--build-arg SOURCE_GIT_TAG=${SOURCE_GIT_TAG} \
		--build-arg SOURCE_GIT_TREE_STATE=${SOURCE_GIT_TREE_STATE} \
		--build-arg SOURCE_GIT_COMMIT=${SOURCE_GIT_COMMIT} \
		-f packaging/images/$(OS)/Containerfile.remote-access -t flightctl-remote-access-$(OS):latest -t quay.io/flightctl/flightctl-remote-access-$(OS):$(SOURCE_GIT_TAG) .

.PHONY: flightctl-api-container flightctl-pam-issuer-container flightctl-db-setup-container flightctl-worker-container flightctl-delta-worker-container flightctl-periodic-container flightctl-alert-exporter-container flightctl-alertmanager-proxy-container flightctl-catalog-collector-container flightctl-multiarch-cli-container flightctl-userinfo-proxy-container flightctl-telemetry-gateway-container flightctl-imagebuilder-api-container flightctl-imagebuilder-worker-container flightctl-remote-access-container

# --- Registry Operations ---
# The login target expects REGISTRY_USER via environment variable and
# REGISTRY_PASSWORD via standard input for security.
login:
	@echo "--- Logging into registry: $(REGISTRY) ---"
	@if [ -z "$(REGISTRY_USER)" ]; then \
		echo "Error: REGISTRY_USER environment variable not set."; \
		exit 1; \
	fi
	@echo "Piping password to podman login for user $(REGISTRY_USER)..."
	@cat /dev/stdin | podman login -u "$(REGISTRY_USER)" --password-stdin $(REGISTRY)

# Push all containers to registry.
#
# The collector is listed as a prerequisite rather than left to a sibling
# target: it is not part of build-containers, so without this edge "make -j
# ci-build" is free to run this recipe before anything has built the image it
# pushes. Every other image here is produced by build-containers.
push-containers: login flightctl-catalog-collector-container
	@echo "--- Pushing all containers to registry ---"
	podman push flightctl-api:latest
	podman push flightctl-pam-issuer:latest
	podman push flightctl-db-setup:latest
	podman push flightctl-worker:latest
	podman push flightctl-delta-worker-$(OS):latest
	podman push flightctl-periodic:latest
	podman push flightctl-alert-exporter:latest
	podman push flightctl-catalog-collector-$(OS):latest
	podman push flightctl-alertmanager-proxy:latest
	podman push flightctl-cli-artifacts:latest
	podman push flightctl-userinfo-proxy:latest
	podman push flightctl-telemetry-gateway:latest
	podman push flightctl-imagebuilder-api:latest
	podman push flightctl-imagebuilder-worker:latest
	podman push flightctl-remote-access:latest

# A convenience target to run the full CI process.
ci-build: build-containers push-containers
	@echo "--- CI Build & Push Complete ---"

# Force rebuild all containers
rebuild-containers: clean-containers build-containers

# Clean only containers (preserve cluster and other artifacts)
clean-containers:
	- podman images --filter "reference=flightctl-*-$(OS):latest" --format "{{.Repository}}:{{.Tag}}" | xargs -r podman rmi || true

# The catalog collector is deliberately absent: it is an optional component
# that no default deployment installs, and building it costs every "make all",
# "make deploy" and "make redeploy" a container build they do not use. Build
# it with "make flightctl-catalog-collector-container" when you need it; the
# targets that publish or push it depend on it explicitly.
#
# A parallel make starts these in the listed order, so the slowest come first.
BUILD_CONTAINERS := delta-worker-build-stage $(WORKER_TOOL_TARGETS) flightctl-imagebuilder-worker-container flightctl-pam-issuer-container flightctl-api-container flightctl-db-setup-container flightctl-worker-container flightctl-delta-worker-container flightctl-periodic-container flightctl-alert-exporter-container flightctl-alertmanager-proxy-container flightctl-userinfo-proxy-container flightctl-telemetry-gateway-container flightctl-imagebuilder-api-container flightctl-remote-access-container
ifneq ($(BUILD_CLI_ARTIFACTS),false)
BUILD_CONTAINERS += flightctl-multiarch-cli-container
endif

build-containers: $(BUILD_CONTAINERS)

bundle-containers:
	test/scripts/agent-images/scripts/bundle.sh \
		--image-pattern 'quay.io/flightctl/.*-$(OS):$(SOURCE_GIT_TAG)' \
		--output-path 'flightctl-images-bundle.tar'

# FIPS compliance validation — validates container images for FIPS-compliant crypto.
# Requires: fips-validator (go install github.com/flightctl/fips-validator@latest)
# Usage:
#   make build-containers && make fips-validate           # local validation
#   make fips-validate FIPS_IMAGE_PATTERN='custom-.*:tag' # custom pattern
FIPS_IMAGE_PATTERN ?= flightctl-.*-$(OS):latest

.PHONY: fips-validate
fips-validate:
	@validator_path="$$(command -v fips-validator 2>/dev/null || true)"; \
	if [ -z "$$validator_path" ]; then \
		for d in "$$(go env GOBIN 2>/dev/null)" "$$(go env GOPATH 2>/dev/null)/bin" "$$HOME/go/bin"; do \
			if [ -n "$$d" ] && [ -x "$$d/fips-validator" ]; then validator_path="$$d/fips-validator"; break; fi; \
		done; \
	fi; \
	if [ -z "$$validator_path" ]; then \
		echo "ERROR: fips-validator not found. Install with: go install github.com/flightctl/fips-validator@latest"; \
		exit 1; \
	fi; \
	echo "Using fips-validator: $$validator_path"; \
	echo "Validating FIPS compliance for images matching: $(FIPS_IMAGE_PATTERN)"; \
	failed=0; \
	images=$$(podman images --format '{{.Repository}}:{{.Tag}}' | grep '$(FIPS_IMAGE_PATTERN)'); \
	if [ -z "$$images" ]; then \
		echo "ERROR: No images found matching pattern: $(FIPS_IMAGE_PATTERN)"; \
		echo "Available images:"; \
		podman images --format '{{.Repository}}:{{.Tag}}' | grep -i flightctl || echo "  (none)"; \
		exit 1; \
	fi; \
	count=0; \
	for img in $$images; do \
		count=$$((count + 1)); \
		echo "--- Validating FIPS: $$img ---"; \
		if podman unshare -- "$$validator_path" image "$$img"; then \
			echo "PASS: $$img"; \
		else \
			echo "FAIL: $$img"; \
			failed=1; \
		fi; \
	done; \
	if [ "$$failed" -ne 0 ]; then \
		echo "ERROR: One or more images failed FIPS validation"; \
		exit 1; \
	fi; \
	echo "All $$count images passed FIPS validation"

.PHONY: build-containers bundle-containers build-cli build-multiarch-clis


bin:
	mkdir -p bin

# only trigger the rpm build when not built before or changes happened to the codebase
bin/.rpm: $(shell find $(ROOT_DIR)/ -name "*.go" -not -path "$(ROOT_DIR)/packaging/*") \
          packaging/rpm/flightctl.spec \
          packaging/systemd/flightctl-agent.service \
          hack/build_rpms.sh \
          $(shell find $(ROOT_DIR)/packaging/selinux -type f) \
          | bin
	@sudo GOMODCACHE="$(shell go env GOMODCACHE)" \
	     GOCACHE="$(shell go env GOCACHE)" \
	     MOCK_CLEANUP="$(MOCK_CLEANUP)" \
	     RPM_FAST_COMPRESSION="$(RPM_FAST_COMPRESSION)" \
	     "$(ROOT_DIR)/hack/build_rpms.sh" \
	     --root "$(if $(RPM_MOCK_ROOT),$(RPM_MOCK_ROOT),$(RPM_MOCK_ROOT_DEFAULT))"
	@sudo chown -R $(shell id -u):$(shell id -g) bin/rpm/
	touch bin/.rpm

rpm: bin/.rpm

.PHONY: rpm build build-api build-pam-issuer build-periodic build-worker build-delta-worker install-oci-delta build-alert-exporter build-catalog-collector build-alertmanager-proxy build-userinfo-proxy build-standalone build-imagebuilder-api build-imagebuilder-worker build-remote-access generate-mirror-embed build-mirror-images

# cross-building for deb pkg
bin/amd64:
	GOARCH=amd64 go build -buildvcs=false $(GO_BUILD_FLAGS) -o $@/flightctl ./cmd/flightctl/...
	GOARCH=amd64 go build -buildvcs=false $(GO_BUILD_FLAGS) -o $@/flightctl-agent ./cmd/flightctl-agent/...
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -buildvcs=false $(GO_BUILD_FLAGS) -o $@/flightctl-phase-launcher ./cmd/flightctl-phase-launcher/...

bin/arm64:
	GOARCH=arm64 go build -buildvcs=false $(GO_BUILD_FLAGS) -o $@/flightctl ./cmd/flightctl/...
	GOARCH=arm64 go build -buildvcs=false $(GO_BUILD_FLAGS) -o $@/flightctl-agent ./cmd/flightctl-agent/...
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -buildvcs=false $(GO_BUILD_FLAGS) -o $@/flightctl-phase-launcher ./cmd/flightctl-phase-launcher/...

bin/riscv64:
	GOARCH=riscv64 go build -buildvcs=false $(GO_BUILD_FLAGS) -o $@/flightctl ./cmd/flightctl/...
	GOARCH=riscv64 go build -buildvcs=false $(GO_BUILD_FLAGS) -o $@/flightctl-agent ./cmd/flightctl-agent/...
	CGO_ENABLED=0 GOOS=linux GOARCH=riscv64 go build -buildvcs=false $(GO_BUILD_FLAGS) -o $@/flightctl-phase-launcher ./cmd/flightctl-phase-launcher/...



# made as phony targets to make sure they are always rebuilt
.PHONY: bin/arm64 bin/amd64 bin/riscv64

deb-sources: bin/arm64 bin/amd64 bin/riscv64
	ln -f -s packaging/debian debian
	debuild -us -uc -S

deb: bin/arm64 bin/amd64 bin/riscv64
	ln -f -s packaging/debian debian
	debuild -us -uc -b

clean: clean-agent-vm clean-e2e-agent-images clean-quadlets clean-swtpm-certs clean-e2e-certs clean-aux
	- kind delete cluster
	- rm -rf ~/.flightctl
	- rm -rf $(shell uname -m)
	- rm -rf obj-*-linux-gnu
	- rm -rf debian
	- rm -rf .output/stamps
	- rm -f bin/flightctl-images-bundle.tar
# Full cleanup including bin directory and all artifacts
clean-all: clean clean-containers
	- rm -rf bin

# Remove E2E aux testcontainers (registry, git server, prometheus, jaeger, trustify) and their anonymous volumes so next e2e run starts fresh
clean-aux:
	- podman rm -f -v e2e-registry e2e-registry-auth e2e-gitserver e2e-prometheus e2e-jaeger e2e-trustify-api e2e-trustify-db e2e-trustify-importer 2>/dev/null || true
	- podman network rm e2e-trustify-net 2>/dev/null || true

clean-quadlets:
	sudo deploy/scripts/clean_quadlets.sh


.PHONY: tools flightctl-api-container flightctl-pam-issuer-container flightctl-db-setup-container flightctl-worker-container flightctl-delta-worker-container flightctl-periodic-container flightctl-alert-exporter-container flightctl-catalog-collector-container flightctl-userinfo-proxy-container flightctl-telemetry-gateway-container flightctl-remote-access-container

# Use custom golangci-lint container with libvirt support
LINT_IMAGE := flightctl-lint:latest
# Linting compiles every package, but only to read its type information; the
# generated code is never run. Skipping optimizations and debug info makes that
# compilation cheaper without changing what the linters see.
LINT_CONTAINER := podman run --rm --security-opt label=disable \
	-v $(GOBASE):/app \
	-v golangci-lint-cache:/root/.cache/golangci-lint \
	-v go-build-cache:/root/.cache/go-build \
	-v go-mod-cache:/go/pkg/mod \
	-e GOFLAGS='"-gcflags=all=-N -l -dwarf=false"' \
	-e CGO_CFLAGS=-O0 \
	-w /app --user 0 $(LINT_IMAGE)

.PHONY: tools
tools:

.output/stamps/lint-image: packaging/images/Containerfile.lint
	@mkdir -p .output/stamps
	podman build -f packaging/images/Containerfile.lint -t $(LINT_IMAGE) packaging/images
	@touch .output/stamps/lint-image

.PHONY: lint
lint: .output/stamps/lint-image
	$(LINT_CONTAINER) golangci-lint run -v

.PHONY: lint-comment-artifacts
lint-comment-artifacts:
	cd tools/check-comment-artifacts && go test ./... && go run . -root ../..

.PHONY: lint-fix
lint-fix: .output/stamps/lint-image
	$(LINT_CONTAINER) golangci-lint run -v --fix

.PHONY: rpmlint
rpmlint: check-rpmlint
	@echo "Running rpmlint on RPM spec file"
	rpmlint packaging/rpm/flightctl.spec

.PHONY: rpmlint-ci
rpmlint-ci:
	@echo "Running rpmlint on RPM spec file (CI mode)"
	rpmlint packaging/rpm/flightctl.spec

.PHONY: check-rpmlint
check-rpmlint:
	@command -v rpmlint > /dev/null || (echo "rpmlint not found. Install with: sudo apt-get install rpmlint (Ubuntu/Debian) or sudo dnf install rpmlint (Fedora/RHEL)" && exit 1)

.PHONY: verify-rpm-install
verify-rpm-install: bin/.rpm
	go test -v -count=1 -timeout 15m ./test/packaging/...

# These need an entry in test/harness/containers/images.lock.
SPECTRAL_IMAGE := docker.io/stoplight/spectral:6.14.2
MARKDOWNLINT_IMAGE := docker.io/davidanson/markdownlint-cli2:v0.19.0
SPELLCHECK_IMAGE := docker.io/tmaier/markdown-spellcheck:latest

.PHONY: fetch-test-images update-test-images publish-test-images
fetch-test-images:
	test/scripts/test_images.sh fetch

update-test-images:
	test/scripts/test_images.sh update

publish-test-images:
	test/scripts/test_images.sh publish

.output/stamps/lint-openapi: api/core/v1beta1/openapi.yaml api/core/v1alpha1/openapi.yaml api/imagebuilder/v1alpha1/openapi.yaml .spectral.yaml
	@mkdir -p .output/stamps
	@echo "Linting OpenAPI specs"
	test/scripts/test_images.sh pull podman $(SPECTRAL_IMAGE)
	podman run --rm -it --security-opt label=disable -v $(shell pwd):/workdir $(SPECTRAL_IMAGE) lint --ruleset=/workdir/.spectral.yaml --fail-severity=warn \
		/workdir/api/core/v1beta1/openapi.yaml \
		/workdir/api/core/v1alpha1/openapi.yaml \
		/workdir/api/imagebuilder/v1alpha1/openapi.yaml
	@touch .output/stamps/lint-openapi

.PHONY: lint-openapi
lint-openapi: .output/stamps/lint-openapi

.PHONY: lint-helm
lint-helm:
	helm lint deploy/helm/flightctl --values deploy/helm/flightctl/lint-values.yaml
	helm lint deploy/helm/flightctl-catalog-collector --values deploy/helm/flightctl-catalog-collector/lint-values.yaml
	helm lint deploy/helm/flightctl-catalog-collector --values deploy/helm/flightctl-catalog-collector/examples/values-vanilla.yaml
	helm lint deploy/helm/flightctl-catalog-collector --values deploy/helm/flightctl-catalog-collector/examples/values-rhoai-to-flightctl.yaml

# Render tests for the catalog collector chart: which value combinations must
# fail, which must succeed, and what the rendered objects must contain.
# "helm lint" can only assert that a given value set renders, so it cannot
# cover the "must fail" half of the chart's contract.
.PHONY: test-helm-catalog-collector
test-helm-catalog-collector:
	deploy/helm/flightctl-catalog-collector/tests/render_test.sh

.output/stamps/lint-docs: $(wildcard docs/user/*.md)
	@mkdir -p .output/stamps
	@echo "Linting user documentation markdown files"
	test/scripts/test_images.sh pull podman $(MARKDOWNLINT_IMAGE)
	podman run --rm --security-opt label=disable -v $(shell pwd):/workdir $(MARKDOWNLINT_IMAGE) "docs/user/**/*.md"
	@touch .output/stamps/lint-docs

.PHONY: lint-docs
lint-docs: .output/stamps/lint-docs

.PHONY: lint-diagrams
lint-diagrams:
	@echo "Verifying Excalidraw diagrams have scene embedded"
	@for d in $$(find ./docs -type d); do \
		for f in $$(find $$d -maxdepth 1 -type f -iname '*.svg'); do \
			if [ -f "$$d/.excalidraw-ignore" ] && $$(basename "$$f" | grep -q --basic-regexp --file=$$d/.excalidraw-ignore); then continue ; fi ; \
			if ! grep -q "excalidraw+json" $$f; then \
				echo "$$f was not exported from excalidraw with 'Embed Scene' enabled." ; \
				echo "If this is not an excalidraw file, add it to $$d/.excalidraw-ignore" ; \
				exit 1 ; \
			fi ; \
		done ; \
	done

.output/stamps/spellcheck-docs: $(wildcard docs/user/*.md)
	@mkdir -p .output/stamps
	@echo "Checking user documentation for spelling issues"
	test/scripts/test_images.sh pull podman $(SPELLCHECK_IMAGE)
	podman run --rm --security-opt label=disable -v $(shell pwd):/workdir $(SPELLCHECK_IMAGE) --en-us --ignore-numbers --report "docs/user/**/*.md"
	@touch .output/stamps/spellcheck-docs

.PHONY: spellcheck-docs
spellcheck-docs: .output/stamps/spellcheck-docs

.PHONY: fix-spelling
fix-spelling:
	@echo "Running markdown-spellcheck interactively to allow fixing spelling issues"
	test/scripts/test_images.sh pull podman $(SPELLCHECK_IMAGE)
	podman run --rm -it --security-opt label=disable -v $(shell pwd):/workdir $(SPELLCHECK_IMAGE) --en-us --ignore-numbers "docs/user/**/*.md"

# include the deployment targets
include deploy/deploy.mk
include deploy/agent-vm.mk
# Test targets are not present in production image build contexts.
-include test/test.mk
-include test/scripts/agent-images/agent-images.mk
