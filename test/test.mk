REPORTS ?= $(ROOT_DIR)/reports

GO_TEST_FORMAT = pkgname
# RACE=0 disables the race detector (faster for local iteration; CI always uses RACE=1).
RACE ?= 1
# COVERAGE=0 disables the unit-test coverage profile (faster for local iteration; CI always uses COVERAGE=1).
COVERAGE ?= 1

GO_TESTING_FLAGS= $(GO_BUILD_FLAGS)
ifeq ($(RACE), 1)
	GO_TESTING_FLAGS += -race
endif

# ./scripts/... carries the air-gap mirroring tool. Its flag validation is all
# that stands between an operator and a bundle silently missing the images
# they asked for, so its tests belong in the same gate as the rest.
# ./cmd/flightctl-catalog-collector/... carries unit tests of its own; without
# it listed here "make unit-test" never runs them.
# ./test/ci/... checks which e2e suites CI selects and which images it builds
# for them. That logic lives in workflow YAML and shell, so nothing else
# compiles or exercises it; it belongs in a gate that runs on every PR rather
# than only when e2e itself does.
GO_UNITTEST_DIRS 		= ./internal/... ./api/... ./pkg/... ./scripts/... ./cmd/flightctl-catalog-collector/... ./updaters/nvidia/... ./test/ci/... ./test/fixtures/firmware-updater ./packaging/images/firmware-updater ./test/harness/containers
GO_INTEGRATIONTEST_DIRS ?= ./test/integration/...
GO_E2E_DIRS 			= ./test/e2e/...

# Integration-only: run integration tests this many times. Uses ginkgo --repeat (N-1 for N total runs).
# Stops on first failure.
INTEGRATION_TEST_COUNT ?= 1
# Optional Ginkgo focus regex for suites under test/integration that use Ginkgo (e.g. imagebuilder_worker, agent).
INTEGRATION_GINKGO_FOCUS ?=
# Number of parallel test processes per suite. Each process gets its own Redis server.
# Set to 1 to disable parallel execution. Default: 4.
INTEGRATION_PROCS ?= 4
GO_UNITTEST_FLAGS 		 = $(GO_TESTING_FLAGS) $(GO_UNITTEST_DIRS)
ifeq ($(COVERAGE), 1)
	GO_UNITTEST_FLAGS += -coverprofile=$(REPORTS)/unit-coverage.out
endif

# Common environment flags for test tracing enforcement
ENV_TRACE_FLAGS = TRACE_TESTS=false GORM_TRACE_ENFORCE_FATAL=true GORM_TRACE_INCLUDE_QUERY_VARIABLES=true

ifeq ($(VERBOSE), true)
	GO_TEST_FORMAT=standard-verbose
	GO_UNITTEST_FLAGS += -v
	ENV_TRACE_FLAGS += LOG_LEVEL=debug
endif

GO_TEST_FLAGS := 			 --format=$(GO_TEST_FORMAT) --junitfile $(REPORTS)/junit_unit_test.xml $(GOTEST_PUBLISH_FLAGS)
KUBECONFIG_PATH = '/home/kni/clusterconfigs/auth/kubeconfig'
TEMP_SWTPM_CERT_DIR := bin/tmp/swtpm-certs

# Resolve TEST_DIR and the default package pattern to filesystem directories for Ginkgo.
INTEGRATION_TEST_DIRS = $(shell go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.Dir}}{{end}}' $(if $(TEST_DIR),$(TEST_DIR),$(GO_INTEGRATIONTEST_DIRS)))

# One Go command compiles all suites: it loads the packages once, links at most INTEGRATION_PROCS
# binaries at a time and skips those that are up to date.
INTEGRATION_BIN_DIR := $(ROOT_DIR)/bin/integration-tests
INTEGRATION_COMPILE = go test -c -p $(INTEGRATION_PROCS) $(if $(filter 1,$(RACE)),-race) -ldflags="-s -w" -o "$(INTEGRATION_BIN_DIR)/"

# Ginkgo runs a compiled suite in the directory it is given, and specs read files relative to their
# package. So each package gets a link to its binary; Git ignores these.
# GORACE: by default every race-enabled process sleeps for one second before it exits.
_integration_test: $(REPORTS)
	@go install github.com/onsi/ginkgo/v2/ginkgo
	@GOBIN=$$(go env GOBIN); \
	if [ -z "$$GOBIN" ]; then GOBIN=$$(go env GOPATH)/bin; fi; \
	count="$(INTEGRATION_TEST_COUNT)"; \
	repeat_flag=""; \
	if [ "$${count:-1}" -gt 1 ] 2>/dev/null; then repeat_flag="--repeat=$$((count - 1))"; fi; \
	dirs="$(INTEGRATION_TEST_DIRS)"; \
	if [ -z "$$dirs" ]; then echo "no integration test packages" >&2; exit 1; fi; \
	mkdir -p "$(INTEGRATION_BIN_DIR)"; \
	$(INTEGRATION_COMPILE) $$dirs || exit 1; \
	suites=""; \
	for dir in $$dirs; do \
		suite="$${dir##*/}.test"; \
		ln -sfn "$(INTEGRATION_BIN_DIR)/$$suite" "$$dir/$$suite" || exit 1; \
		suites="$$suites $$dir/$$suite"; \
	done; \
	GORACE="atexit_sleep_ms=50 $${GORACE:-}" $$GOBIN/ginkgo run \
		--procs=$(INTEGRATION_PROCS) \
		--timeout=$(TIMEOUT) \
		--output-dir=$(REPORTS) \
		--junit-report=junit_integration_test.xml \
		--json-report=integration_timing.json \
		--keep-going \
		$(if $(VERBOSE),--vv) \
		$(if $(strip $(INTEGRATION_GINKGO_FOCUS)),--focus="$(INTEGRATION_GINKGO_FOCUS)") \
		$(if $(TESTS),--focus="$(TESTS)") \
		$${repeat_flag} \
		$$suites

_e2e_test: $(REPORTS)
	chmod a+x test/scripts/e2e_cleanup.sh test/scripts/e2e_startup.sh
	test/scripts/run_e2e_tests.sh "$(REPORTS)" $(GO_E2E_DIRS)

_unit_test: $(REPORTS)
	go run -modfile=tools/go.mod gotest.tools/gotestsum $(GO_TEST_FLAGS) -- $(GO_UNITTEST_FLAGS) -timeout $(TIMEOUT) || ($(MAKE) _collect_junit && /bin/false)
	$(MAKE) _collect_junit

_collect_junit: $(REPORTS)
	@for name in `find '$(ROOT_DIR)' -name 'junit*.xml' -type f -not -path '$(REPORTS)/*'`; do \
		mv -f $$name $(REPORTS)/junit_unit_$$(basename $$(dirname $$name)).xml; \
	done

unit-test:
	$(ENV_TRACE_FLAGS) $(MAKE) _unit_test TEST="$(or $(TEST),$(shell go list ./pkg/... ./internal/... ./cmd/... ./deploy/helm/...))"

run-integration-test:
	$(ENV_TRACE_FLAGS) $(MAKE) _integration_test

BIN_PREFLIGHT := $(ROOT_DIR)/bin/preflight
PREFLIGHT_SHA256 := $(ROOT_DIR)/bin/preflight.sha256

# Let go build decide what is stale. A hand-maintained source list cannot cover every package the
# preflight binary imports, and a cached go build is cheap.
.PHONY: build-integration-preflight
build-integration-preflight:
	@mkdir -p "$(ROOT_DIR)/bin"
	cd "$(ROOT_DIR)" && go build -o "$(BIN_PREFLIGHT)" ./test/integration/preflight && sha256sum "bin/preflight" > "$(PREFLIGHT_SHA256)"

# Start integration testcontainers (Postgres, Alertmanager, Redis) and run migrations.
# Migrations are run via 'go run ./cmd/flightctl-db-migrate' to always use current source code.
start-integration-services: build-integration-preflight
	@cd "$(ROOT_DIR)" && "$(BIN_PREFLIGHT)" start
	@cd "$(ROOT_DIR)" && "$(BIN_PREFLIGHT)" migrate

# Stop integration testcontainers. A binary left by an older revision may not support
# FLIGHTCTL_INTEGRATION_STACK_NAME and could stop another checkout's stack. Use it only when its
# checksum matches a build made with stack-name support; otherwise build one, and never run an
# unverified binary if that build fails.
stop-integration-services:
	@if [ -f "$(PREFLIGHT_SHA256)" ] && (cd "$(ROOT_DIR)" && sha256sum -c "bin/preflight.sha256" >/dev/null 2>&1); then \
		cd "$(ROOT_DIR)" && "$(BIN_PREFLIGHT)" stop || true; \
	else \
		$(MAKE) -C "$(ROOT_DIR)" build-integration-preflight && cd "$(ROOT_DIR)" && "$(BIN_PREFLIGHT)" stop || true; \
	fi

integration-test: export FLIGHTCTL_KV_PASSWORD=adminpass
integration-test: export FLIGHTCTL_POSTGRESQL_MASTER_PASSWORD=adminpass
integration-test: export FLIGHTCTL_POSTGRESQL_USER_PASSWORD=adminpass
integration-test: export FLIGHTCTL_POSTGRESQL_MIGRATOR_PASSWORD=adminpass

# Starts integration containers, runs migrations via flightctl-db-migrate binary (same as production),
# then runs tests. Each test clones from the migrated 'flightctl' database for isolation.
integration-test:
	@bash -euo pipefail -c '\
	  trap "set +e; if [ \"$${KEEP_INTEGRATION_STACK:-}\" != \"1\" ]; then $(MAKE) -C \"$(ROOT_DIR)\" stop-integration-services || true; fi" EXIT; \
	  $(MAKE) -C "$(ROOT_DIR)" start-integration-services; \
	  echo "##################################################"; \
	  echo "Running integration tests"; \
	  echo "##################################################"; \
	  $(MAKE) -C "$(ROOT_DIR)" run-integration-test \
	'

# DEPRECATED: deploy-e2e-extras is no longer used
# E2E infrastructure (registry, git-server, prometheus) is now managed by testcontainers
# in test/e2e/infra/ package. The containers start automatically when tests run.
deploy-e2e-extras:
	@echo "WARNING: deploy-e2e-extras is deprecated. Testcontainers now manage E2E infrastructure."
	@echo "See test/e2e/infra/ for the new implementation."

deploy-e2e-ocp-test-vm: VM_DISK_SIZE_INC := $(or $(VM_DISK_SIZE_INC),50)
deploy-e2e-ocp-test-vm:
	sudo VM_DISK_SIZE_INC=$(VM_DISK_SIZE_INC) IPV6_ONLY=$(IPV6_ONLY) --preserve-env=VM_DISK_SIZE_INC --preserve-env=IPV6_ONLY test/scripts/create_vm_libvirt.sh $(KUBECONFIG_PATH)

deploy-quadlets-vm:
	sudo --preserve-env=VM_DISK_SIZE_INC --preserve-env=USER --preserve-env=REDHAT_USER --preserve-env=REDHAT_PASSWORD --preserve-env=GIT_VERSION --preserve-env=BREW_BUILD_URL test/scripts/deploy_quadlets_rhel.sh

clean-quadlets-vm:
	@echo "Cleaning up quadlets-vm..."
	@sudo virsh destroy quadlets-vm 2>/dev/null || true
	@sudo virsh undefine quadlets-vm 2>/dev/null || true
	@sudo rm -f /var/lib/libvirt/images/quadlets-vm.qcow2 2>/dev/null || true
	@sudo rm -f /var/lib/libvirt/images/quadlets-vm_src.qcow2 2>/dev/null || true
	@echo "quadlets-vm cleanup completed"

bin/.e2e-agent-injected: bin/output/qcow2/disk.qcow2 bin/.e2e-agent-certs bin/e2e-certs/ca.pem
	QCOW=bin/output/qcow2/disk.qcow2 AGENT_DIR=bin/agent/etc/flightctl E2E_CA=$${E2E_CA:-bin/e2e-certs/ca.pem} IPV6_ONLY=${IPV6_ONLY} QUADLET_HOST=${E2E_SSH_HOST} test/scripts/inject_agent_files_into_qcow.sh
	touch bin/.e2e-agent-injected

prepare-e2e-qcow-config: bin/.e2e-agent-injected

# Boot worker 1's VM and create its pristine snapshot ahead of the suite so
# the first test does not pay the cold boot on the critical path.
prewarm-e2e-vm: prepare-e2e-qcow-config
	go run ./test/cmd/prewarm-e2e-vm

prepare-e2e-test: RPM_MOCK_ROOT=centos-stream+epel-next-9-x86_64
# Note: deploy-e2e-extras and push-e2e-agent-images removed
# Testcontainers now handle registry/git-server/prometheus AND image uploading at test runtime
# SSH keys and certs are still needed for git server authentication
prepare-e2e-test: bin/.ssh/id_rsa.pub bin/e2e-certs/ca.pem build-e2e-containers prepare-e2e-qcow-config fetch-test-images
	./test/scripts/prepare_cli.sh

# Build E2E containers with Docker caching
# Note: git-server container is now built at test runtime by testcontainers
build-e2e-containers: e2e-agent-images
	@echo "Building E2E containers with Docker caching..."

# --- Device image flavor auto-selection for the onboarding/WiFi e2e specs ---
# The onboarding suite's WiFi soft-AP specs (Label("onboarding")/Label("wifi"))
# need a device image with a usable mac80211_hwsim radio, which only the Fedora
# bootc flavor bakes (cs9/cs10 kernels filter hwsim out). When a run is scoped to
# those specs via GINKGO_LABEL_FILTER, auto-select AGENT_OS_ID=fedora-bootc so the
# build produces the WiFi-capable image with no CI/job config change.
#
# Scoped to THIS execution only:
#   - fires solely when GINKGO_LABEL_FILTER selects onboarding/wifi, so the
#     default cs9/cs10 sanity runs are untouched;
#   - an explicit AGENT_OS_ID (env or command line) always wins ($(origin ...));
#   - assigned with := (file scope, NOT exported) so it steers only the make
#     build graph below and never leaks into the separately-spawned
#     run_e2e_tests.sh, whose package-mode bundle lookup has no Fedora bundle.
#
# Negated filters (e.g. !onboarding, !wifi) are stripped first so excluding those
# specs does not wrongly pull in the Fedora flavor. A parenthesized negation such
# as !(onboarding || wifi) still contains the bare label substrings even though it
# EXCLUDES those specs, so auto-selecting on it would build the wrong OS image and
# clobber the shared qcow2; detect the "!(" group and skip auto-selection, leaving
# AGENT_OS_ID to its default (cs9-bootc) or an explicit override.
# This must run before E2E_AGENT_IMAGES_SENTINEL is expanded (:= below) so the
# per-OS sentinel path matches the selected flavor.
# A lone "(" cannot appear directly inside a make function argument (it would
# unbalance the parser's paren scan), so hold it in a variable to search for "!(".
ONBOARDING_LPAREN := (
ifeq ($(origin AGENT_OS_ID),undefined)
ifeq ($(findstring !$(ONBOARDING_LPAREN),$(GINKGO_LABEL_FILTER)),)
ONBOARDING_LABEL_MATCH := $(subst !onboarding,,$(subst !wifi,,$(GINKGO_LABEL_FILTER)))
ifneq ($(strip $(foreach l,onboarding wifi,$(findstring $(l),$(ONBOARDING_LABEL_MATCH)))),)
AGENT_OS_ID := fedora-bootc
endif
endif
endif

# Build E2E agent images with proper caching (offline build – no cert generation)
# Sentinel file includes AGENT_OS_ID to ensure rebuilds when OS changes
E2E_AGENT_IMAGES_SENTINEL := $(ROOT_DIR)/bin/.e2e-agent-images-$(AGENT_OS_ID)

e2e-agent-images: $(E2E_AGENT_IMAGES_SENTINEL)
	@echo "E2E agent images already built and up to date"

in-cluster-e2e-test: prepare-e2e-test
	$(MAKE) _e2e_test

e2e-test: RPM_MOCK_ROOT=centos-stream+epel-next-9-x86_64
e2e-test: deploy prepare-e2e-qcow-config fetch-test-images
	$(MAKE) _e2e_test

# Run e2e tests with optional parallel execution
# Set GINKGO_PROCS to control number of parallel processes (defaults to number of CPU cores)
# Set GINKGO_OUTPUT_INTERCEPTOR_MODE to control parallel output (defaults to "dup" for full output)
# Example: make run-e2e-test GO_E2E_DIRS=test/e2e/agent GINKGO_PROCS=4
# Example: make run-e2e-test GO_E2E_DIRS=test/e2e/agent GINKGO_OUTPUT_INTERCEPTOR_MODE=swap
# Set GINKGO_KEEP_GOING=true to run all suites even when one fails (default: stop after first suite failure).
run-e2e-test:
	$(ENV_TRACE_FLAGS) $(MAKE) _e2e_test

view-coverage: $(REPORTS)/unit-coverage.out
	go tool cover -html=$(REPORTS)/unit-coverage.out

test: unit-test integration-test e2e-test

run-test: unit-test run-integration-test

# Create E2E certificates and SSH keys
bin/e2e-certs/ca.pem bin/.ssh/id_rsa.pub:
	test/scripts/create_e2e_certs.sh
	# create_e2e_certs.sh writes the CA under pki/CA; materialize the
	# top-level path used by make dependencies so the target is not always stale.
	cp bin/e2e-certs/pki/CA/ca.pem bin/e2e-certs/ca.pem

prepare-swtpm-certs:
	@mkdir -p $(TEMP_SWTPM_CERT_DIR)
	# swtpm-localca may require root access so setup a directory in which the current user has access to
	@sudo sh -c 'if ls /var/lib/swtpm-localca/*cert.pem >/dev/null 2>&1; then cp /var/lib/swtpm-localca/*cert.pem $(abspath $(TEMP_SWTPM_CERT_DIR))/; else echo "No swtpm certificates found - they may not be generated yet"; exit 1; fi'
	@sudo chown -R $(shell id -u):$(shell id -g) $(TEMP_SWTPM_CERT_DIR)
	test/scripts/add-certs-to-deployment.sh $(TEMP_SWTPM_CERT_DIR)

clean-swtpm-certs:
	rm -rf $(TEMP_SWTPM_CERT_DIR)

clean-e2e-certs:
	rm -rf bin/e2e-certs bin/.ssh

.PHONY: test run-test e2e-agent-images push-e2e-agent-images clean-e2e-certs

$(REPORTS):
	-mkdir -p $(REPORTS)

$(REPORTS)/unit-coverage.out:
	$(MAKE) unit-test || true

start-registry: bin/e2e-certs/ca.pem
	go run ./cmd/aux-service start registry

stop-registry:
	go run ./cmd/aux-service stop registry

start-git-server: bin/e2e-certs/ca.pem
	go run ./cmd/aux-service start git-server

stop-git-server:
	go run ./cmd/aux-service stop git-server

start-prometheus:
	go run ./cmd/aux-service start prometheus

stop-prometheus:
	go run ./cmd/aux-service stop prometheus

start-tracing:
	go run ./cmd/aux-service start tracing

stop-tracing:
	go run ./cmd/aux-service stop tracing

start-keycloak:
	go run ./cmd/aux-service start keycloak

stop-keycloak:
	go run ./cmd/aux-service stop keycloak

start-trustify:
	go run ./cmd/aux-service start trustify

stop-trustify:
	go run ./cmd/aux-service stop trustify

# Kubeflow Model Registry (REST server + PostgreSQL) used by the catalog
# collector e2e suite. Not part of "start-aux": only that suite needs it.
start-model-registry:
	go run ./cmd/aux-service start model-registry

stop-model-registry:
	go run ./cmd/aux-service stop model-registry

start-aux: bin/e2e-certs/ca.pem
	go run ./cmd/aux-service start all

stop-aux:
	go run ./cmd/aux-service stop all

.PHONY: start-registry stop-registry start-git-server stop-git-server start-prometheus stop-prometheus start-tracing stop-tracing start-keycloak stop-keycloak start-trustify stop-trustify start-model-registry stop-model-registry start-aux stop-aux
.PHONY: unit-test prepare-integration-test integration-test run-integration-test build-integration-preflight start-integration-services stop-integration-services view-coverage prepare-e2e-test prewarm-e2e-vm deploy-e2e-ocp-test-vm prepare-swtpm-certs clean-swtpm-certs

# Schemathesis API testing
SCHEMATHESIS_IMAGE ?= flightctl-schemathesis:latest

.PHONY: schemathesis-image test-api clean-schemathesis

schemathesis-image:
	echo "Building Schemathesis container image..."; \
	podman build -f test/api/Containerfile \
		-t $(SCHEMATHESIS_IMAGE) test/api/; \

test-api: schemathesis-image
	SCHEMATHESIS_IMAGE=$(SCHEMATHESIS_IMAGE) SCHEMATHESIS_SUITES=$(SCHEMATHESIS_SUITES) test/api/run_tests.sh

clean-schemathesis:
	-podman rmi $(SCHEMATHESIS_IMAGE) 2>/dev/null || true
	-rm -rf $(REPORTS)/schemathesis
