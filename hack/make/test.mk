# Copyright 2024 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

ifeq ($(shell uname),Darwin)
    GOFLAGS ?= -ldflags=-linkmode=internal
endif

GO_TEST_FLAGS ?= -race
UNIT_TEST_TIMEOUT ?= 11m

# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets to be downloaded by envtest binary.
ENVTEST_K8S_VERSION ?= 1.37

ENVTEST_RETRY_ATTEMPTS ?= 7
ENVTEST_RETRY_DELAY ?= 2
KUBEBUILDER_ASSETS = $(or \
	$(shell $(PROJECT_DIR)/hack/testing/retry.sh --attempts $(ENVTEST_RETRY_ATTEMPTS) --delay $(ENVTEST_RETRY_DELAY) -- $(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path), \
	$(error setup-envtest failed to download binaries. KUBEBUILDER_ASSETS is empty))

TEST_LOG_LEVEL ?= -3

# Number of processes to use during integration tests to run specs within a
# suite in parallel. Five workers limit concurrent API server initialization to
# reduce OOM risk in the seven-CPU CI jobs. Suites still run sequentially. User may
# set this value to 1 to run without parallelism.
INTEGRATION_NPROCS ?= 5
INTEGRATION_NPROCS_MULTIKUEUE ?= 3
# Build shared dependencies once before compiling the next MultiKueue suite.
INTEGRATION_COMPILERS_MULTIKUEUE ?= 1
# Folder where the integration tests are located.
ifdef INTEGRATION_TOTAL_SHARDS
INTEGRATION_TARGET := $(shell ./hack/testing/shard-integration-tests.sh $(INTEGRATION_SHARD_INDEX) $(INTEGRATION_TOTAL_SHARDS))
ifeq ($(INTEGRATION_TARGET),)
$(error Aborting execution due to invalid sharding parameters (INTEGRATION_SHARD_INDEX / INTEGRATION_TOTAL_SHARDS))
endif
# Shards list packages explicitly, so only the shard with the kueuectl suite
# needs the kubectl-kueue binary.
INTEGRATION_KUEUECTL_DEP := $(if $(findstring /kueuectl,$(INTEGRATION_TARGET)),kueuectl)
else
INTEGRATION_TARGET ?= ./test/integration/singlecluster/...
INTEGRATION_KUEUECTL_DEP := kueuectl
endif
INTEGRATION_TARGET_MULTIKUEUE ?= ./test/integration/multikueue/...
# Verbosity level for apiserver logging.
# The logging is disabled if 0.
INTEGRATION_API_LOG_LEVEL ?= 0

# Folder where the e2e tests are located.
E2E_TARGET ?= ./test/e2e/...
E2E_K8S_VERSIONS ?= 1.35.8 1.36.4 1.37.0
E2E_K8S_VERSION ?= 1.36
E2E_K8S_FULL_VERSION ?= $(filter $(E2E_K8S_VERSION).%,$(E2E_K8S_VERSIONS))
# Default to E2E_K8S_VERSION.0 if no match is found
E2E_K8S_FULL_VERSION := $(or $(E2E_K8S_FULL_VERSION),$(E2E_K8S_VERSION).0)
E2E_KIND_VERSION ?= kindest/node:v$(E2E_K8S_FULL_VERSION)
E2E_USE_HELM ?= false
E2E_MODE ?= ci
E2E_SKIP_REINSTALL ?= false
E2E_BIN_DIR ?= $(abspath $(BIN_DIR))
export E2E_BIN_DIR
PROMETHEUS_OPERATOR_VERSION ?= $(shell grep '^FROM' "${TESTING_DIR}/prometheus-operator/Dockerfile" | cut -d: -f2 | cut -d@ -f1)
# When truthy, force re-installing external operators (MPI, Ray, etc.) on each run, even in E2E_MODE=dev.
E2E_ENFORCE_OPERATOR_UPDATE ?= false

# For local testing, we should allow user to use different kind cluster name
# Default will delete default kind cluster
KIND_CLUSTER_NAME ?= kind

# Number of processes to use during e2e tests.
E2E_NPROCS ?= 1

# Deferred variable: evaluated at recipe time so target-specific E2E_NPROCS overrides take effect.
E2E_GINKGO_ARGS = $(GINKGO_ARGS) $(if $(filter-out 1,$(E2E_NPROCS)),-procs=$(E2E_NPROCS))

# For restricting to a specific directory
GO_TEST_TARGET ?= .

# Unit test sharding: set UNIT_TOTAL_SHARDS to split packages across parallel CI jobs.
# UNIT_SHARD_INDEX selects which shard this job runs (0-based).
# When UNIT_TOTAL_SHARDS is not set, all packages run in a single job (existing behaviour).
ifdef UNIT_TOTAL_SHARDS
UNIT_TEST_PACKAGES := $(shell ./hack/testing/shard-unit-tests.sh $(UNIT_SHARD_INDEX) $(UNIT_TOTAL_SHARDS) $(GO_TEST_TARGET))
ifeq ($(UNIT_TEST_PACKAGES),)
$(error Aborting: shard-unit-tests.sh returned no packages. Check UNIT_SHARD_INDEX / UNIT_TOTAL_SHARDS.)
endif
else
# Enumerate packages only when unit tests need them, avoiding scans during verify.
UNIT_TEST_PACKAGES = $(shell $(GO_CMD) list $(GO_TEST_TARGET)/... | $(PROJECT_DIR)/hack/testing/filter-unit-test-packages.sh)
endif

OPTIONAL_SHARD_SUFFIX = $(if $(UNIT_TOTAL_SHARDS),-shard-$(UNIT_SHARD_INDEX))

# Prow's Spyglass coverage lens renders $(ARTIFACTS)/filtered.cov, and
# $(ARTIFACTS)/filtered.html when present. The filtered profile leaves out
# generated, client-go, mock, kueuectl test helper and test/ helper code so it
# does not inflate the denominator. This is the only exclusion list: the
# merged profile (hack/testing/merge-unit-coverage.sh) uses the shards'
# filtered.cov as is.
UNIT_COVERAGE_EXCLUDE := /zz_generated\.|^sigs\.k8s\.io/kueue/(client-go|internal/mocks|cmd/kueuectl/app/testing|test)/

##@ Tests

# Periodic builds are tested with full ray image
ifeq ($(JOB_TYPE),periodic)
    export USE_RAY_FOR_TESTS="ray"
else
	export USE_RAY_FOR_TESTS="raymini"
endif

.PHONY: test
test: gotestsum ## Run tests. Set UNIT_TOTAL_SHARDS and UNIT_SHARD_INDEX to run a specific shard.
	mkdir -p $(ARTIFACTS)
# GORACE log_path makes the race detector write each report to
# $(ARTIFACTS)/race$(OPTIONAL_SHARD_SUFFIX).<pid> so it is archived as a CI artifact.
# Otherwise the report only goes to stderr, which gotestsum discards when a package
# fails under -race without an attributed test failure (kueue issue 13290). The file is
# written only when a race is actually detected, so green runs stay clean.
	GORACE="log_path=$(ARTIFACTS)/race$(OPTIONAL_SHARD_SUFFIX)" TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) $(GOTESTSUM) --junitfile $(ARTIFACTS)/junit$(OPTIONAL_SHARD_SUFFIX).xml -- $(GOFLAGS) -timeout=$(UNIT_TEST_TIMEOUT) $(GO_TEST_FLAGS) $(UNIT_TEST_PACKAGES) -coverpkg=$(GO_TEST_TARGET)/... -coverprofile $(ARTIFACTS)/cover$(OPTIONAL_SHARD_SUFFIX).out
# -coverpkg repeats each block once per test binary, so merge duplicate blocks by
# summing their counts to keep filtered.cov small. Local sharded runs overwrite filtered.cov.
	grep -Ev '$(UNIT_COVERAGE_EXCLUDE)' "$(ARTIFACTS)/cover$(OPTIONAL_SHARD_SUFFIX).out" \
		| awk 'NR == 1 { print; next } { n[$$1 " " $$2] += $$3 } END { for (k in n) print k, n[k] }' > "$(ARTIFACTS)/filtered.cov"
	$(GO_CMD) tool cover -html="$(ARTIFACTS)/filtered.cov" -o "$(ARTIFACTS)/filtered.html"

# Run by the Prow jobs pull-kueue-test-unit-coverage-main and
# post-kueue-test-unit-coverage-main; see hack/testing/merge-unit-coverage.sh.
# The shard count lives in that script (UNIT_COVERAGE_SHARDS).
.PHONY: test-unit-coverage-merge
test-unit-coverage-merge: gopherage gojq ## Merge the coverage of the unit shards that Prow ran on this job's refs (Prow only).
	GOPHERAGE=$(GOPHERAGE) JQ=$(GOJQ) \
		$(PROJECT_DIR)/hack/testing/merge-unit-coverage.sh

# Time budget for fuzzing each individual fuzz target.
# TODO: Change back to 5s when golang/go#75804 is fixed in Go 1.28
FUZZTIME ?= 1000x

.PHONY: test-fuzz
test-fuzz: ## Run all fuzz tests with fuzzing enabled, FUZZTIME per target.
# 'go test -fuzz' expects a bare fuzz function name, but grep emits whole source
# lines. The sed replacement extracts the name, for example:
#   "func FuzzSliceRequestsEquivalence(f *testing.F) {" -> "FuzzSliceRequestsEquivalence"
	@$(GO_CMD) list -f '{{.ImportPath}} {{.Dir}}' ./... | while read -r pkg dir; do \
		for target in $$(grep -hs '^func Fuzz' $$dir/*_test.go | $(SED) -E 's/^func (Fuzz[A-Za-z0-9_]*).*/\1/'); do \
			echo "=== fuzzing $$target in $$pkg (budget $(FUZZTIME))"; \
			$(GO_CMD) test $$pkg $(GOFLAGS) -run='^$$' -fuzz="^$$target$$" -fuzztime=$(FUZZTIME) || exit 1; \
		done; \
	done

## Label Taxonomy:
##   Controllers: controller:workload, controller:localqueue, controller:clusterqueue, controller:admissioncheck, controller:resourceflavor, controller:provisioning
##   Job Types: job:batch, job:pod, job:jobset, job:pytorch, job:tensorflow, job:mpi, job:paddle, job:xgboost, job:jax, job:train, job:ray, job:appwrapper, job:sparkapplication
##   Features: feature:tas, feature:multikueue, feature:provisioning, feature:fairsharing, feature:admissionfairsharing
##   Areas: area:core, area:jobs, area:admissionchecks, area:multikueue
##
## Examples:
##   Run only LocalQueue tests: INTEGRATION_FILTERS="--label-filter=controller:localqueue" make test-integration
##   Run all job tests: INTEGRATION_FILTERS="--label-filter=area:jobs" make test-integration
##   Run PyTorch job tests: INTEGRATION_FILTERS="--label-filter=job:pytorch" make test-integration
##   Run all tests except slow: INTEGRATION_FILTERS="--label-filter=!slow" make test-integration
##   Run core tests except slow: INTEGRATION_FILTERS="--label-filter=area:core && !slow" make test-integration
##   Run TAS-related tests: INTEGRATION_FILTERS="--label-filter=feature:tas" make test-integration
##   Run FairSharing tests: INTEGRATION_FILTERS="--label-filter=feature:fairsharing" make test-integration
##   Run AdmissionFairSharing tests: INTEGRATION_FILTERS="--label-filter=feature:admissionfairsharing" make test-integration

.PHONY: test-integration
test-integration: compile-crd-manifests envtest ginkgo dep-crds $(INTEGRATION_KUEUECTL_DEP) ginkgo-top test-integration-run ## Run integration tests for all singlecluster suites with dependencies.

.PHONY: test-integration-run ## Run integration tests for all singlecluster suites.
test-integration-run:
	mkdir -p $(ARTIFACTS)
	KUBEBUILDER_ASSETS="$(KUBEBUILDER_ASSETS)" \
	PROJECT_DIR=$(PROJECT_DIR)/ \
	KUEUE_BIN=$(BIN_DIR) \
	ENVTEST_K8S_VERSION=$(ENVTEST_K8S_VERSION) \
	ARTIFACTS=$(ARTIFACTS) \
	TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) API_LOG_LEVEL=$(INTEGRATION_API_LOG_LEVEL) \
	GORACE="log_path=$(ARTIFACTS)/race" \
	GOTRACEBACK=system \
	$(GINKGO) $(INTEGRATION_FILTERS) $(GINKGO_ARGS) $(GOFLAGS) -procs=$(INTEGRATION_NPROCS) --race --json-report=integration.json --output-interceptor-mode=none --output-dir=$(ARTIFACTS) -v $(INTEGRATION_TARGET)
	$(BIN_DIR)/ginkgo-top -i $(ARTIFACTS)/integration.json > $(ARTIFACTS)/integration-top.yaml

.PHONY: test-integration-baseline
test-integration-baseline: INTEGRATION_FILTERS= --label-filter="!slow && !redundant"
test-integration-baseline: test-integration ## Run baseline integration tests for singlecluster suites.

.PHONY: test-integration-extended
test-integration-extended: INTEGRATION_FILTERS= --label-filter="slow || redundant"
test-integration-extended: test-integration ## Run extended integration tests for singlecluster suites.

.PHONY: test-multikueue-integration
test-multikueue-integration: compile-crd-manifests envtest ginkgo dep-crds ginkgo-top ## Run integration tests for MultiKueue suite.
	mkdir -p $(ARTIFACTS)
	KUBEBUILDER_ASSETS="$(KUBEBUILDER_ASSETS)" \
	PROJECT_DIR=$(PROJECT_DIR)/ \
	KUEUE_BIN=$(BIN_DIR) \
	ENVTEST_K8S_VERSION=$(ENVTEST_K8S_VERSION) \
	ARTIFACTS=$(ARTIFACTS) \
	TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) API_LOG_LEVEL=$(INTEGRATION_API_LOG_LEVEL) \
	GORACE="log_path=$(ARTIFACTS)/race" \
	GOTRACEBACK=system \
	$(GINKGO) $(INTEGRATION_FILTERS) $(GINKGO_ARGS) $(GOFLAGS) -compilers=$(INTEGRATION_COMPILERS_MULTIKUEUE) -procs=$(INTEGRATION_NPROCS_MULTIKUEUE) --race --json-report=multikueue-integration.json --output-interceptor-mode=none --output-dir=$(ARTIFACTS) -v $(INTEGRATION_TARGET_MULTIKUEUE)
	$(BIN_DIR)/ginkgo-top -i $(ARTIFACTS)/multikueue-integration.json > $(ARTIFACTS)/multikueue-integration-top.yaml

.PHONY: test-e2e-baseline-helm
test-e2e-baseline-helm: E2E_USE_HELM=true
test-e2e-baseline-helm: helm test-e2e-baseline

.PHONY: test-e2e-extended-helm
test-e2e-extended-helm: E2E_USE_HELM=true
test-e2e-extended-helm: helm test-e2e-extended

.PHONY: test-multikueue-e2e-baseline
test-multikueue-e2e-baseline: E2E_NPROCS := 5
test-multikueue-e2e-baseline: setup-e2e-env run-test-multikueue-e2e-baseline-$(E2E_KIND_VERSION:kindest/node:v%=%) ## Run the baseline MultiKueue e2e test suite.

# Assign shard-0 operator versions (all operators except KubeRay) to the shard-0 target
TEST_MULTIKUEUE_E2E_EXTENDED_SHARD_0_TARGETS := test-multikueue-e2e-extended test-multikueue-e2e-extended-shard-0
$(TEST_MULTIKUEUE_E2E_EXTENDED_SHARD_0_TARGETS): export JOBSET_VERSION := $(JOBSET_VERSION)
$(TEST_MULTIKUEUE_E2E_EXTENDED_SHARD_0_TARGETS): export LEADERWORKERSET_VERSION := $(LEADERWORKERSET_VERSION)
$(TEST_MULTIKUEUE_E2E_EXTENDED_SHARD_0_TARGETS): export APPWRAPPER_VERSION := $(APPWRAPPER_VERSION)
$(TEST_MULTIKUEUE_E2E_EXTENDED_SHARD_0_TARGETS): export KUBEFLOW_VERSION := $(KUBEFLOW_VERSION)
$(TEST_MULTIKUEUE_E2E_EXTENDED_SHARD_0_TARGETS): export KUBEFLOW_MPI_VERSION := $(KUBEFLOW_MPI_VERSION)
$(TEST_MULTIKUEUE_E2E_EXTENDED_SHARD_0_TARGETS): export KUBEFLOW_TRAINER_VERSION := $(KUBEFLOW_TRAINER_VERSION)
$(TEST_MULTIKUEUE_E2E_EXTENDED_SHARD_0_TARGETS): export SPARKOPERATOR_VERSION := $(SPARKOPERATOR_VERSION)

# Assign shard-1 operator versions (KubeRay + Ray) to the shard-1 target
TEST_MULTIKUEUE_E2E_EXTENDED_SHARD_1_TARGETS := test-multikueue-e2e-extended test-multikueue-e2e-extended-shard-1
$(TEST_MULTIKUEUE_E2E_EXTENDED_SHARD_1_TARGETS): export KUBERAY_VERSION := $(KUBERAY_VERSION)
$(TEST_MULTIKUEUE_E2E_EXTENDED_SHARD_1_TARGETS): export RAY_VERSION := $(RAY_VERSION)
$(TEST_MULTIKUEUE_E2E_EXTENDED_SHARD_1_TARGETS): export RAYMINI_VERSION := $(RAYMINI_VERSION)

.PHONY: test-multikueue-e2e-extended
test-multikueue-e2e-extended: E2E_NPROCS := 5
test-multikueue-e2e-extended: setup-e2e-env helm run-test-multikueue-e2e-extended-$(E2E_KIND_VERSION:kindest/node:v%=%) ## Run the extended MultiKueue e2e test suite.

.PHONY: test-multikueue-e2e-extended-shard-0
test-multikueue-e2e-extended-shard-0: E2E_NPROCS := 5
test-multikueue-e2e-extended-shard-0: GINKGO_ARGS=--label-filter=feature:leaderworkerset,feature:jobset,feature:appwrapper,feature:pytorchjob,feature:mpijob,feature:trainjob,feature:spark
test-multikueue-e2e-extended-shard-0: E2E_CONFIG_FOLDER=multikueue/extended-shard-0
test-multikueue-e2e-extended-shard-0: setup-e2e-env helm run-test-multikueue-e2e-extended-$(E2E_KIND_VERSION:kindest/node:v%=%)

.PHONY: test-multikueue-e2e-extended-shard-1
test-multikueue-e2e-extended-shard-1: E2E_NPROCS := 5
test-multikueue-e2e-extended-shard-1: GINKGO_ARGS=--label-filter=feature:kuberay
test-multikueue-e2e-extended-shard-1: E2E_CONFIG_FOLDER=multikueue/extended-shard-1
test-multikueue-e2e-extended-shard-1: setup-e2e-env run-test-multikueue-e2e-extended-$(E2E_KIND_VERSION:kindest/node:v%=%)

.PHONY: test-multikueue-e2e-extended-ray-autoscaling
test-multikueue-e2e-extended-ray-autoscaling: export KUBERAY_VERSION := $(KUBERAY_VERSION)
test-multikueue-e2e-extended-ray-autoscaling: export RAY_VERSION := $(RAY_VERSION)
test-multikueue-e2e-extended-ray-autoscaling: export RAYMINI_VERSION := $(RAYMINI_VERSION)
test-multikueue-e2e-extended-ray-autoscaling: E2E_NPROCS := 3
test-multikueue-e2e-extended-ray-autoscaling: GINKGO_ARGS=--label-filter=feature:kuberay-multikueue-autoscaling
test-multikueue-e2e-extended-ray-autoscaling: E2E_CONFIG_FOLDER=multikueue/ray-autoscaling
test-multikueue-e2e-extended-ray-autoscaling: setup-e2e-env run-test-multikueue-e2e-extended-$(E2E_KIND_VERSION:kindest/node:v%=%) ## Run the extended MultiKueue Ray autoscaling e2e test suite.

.PHONY: test-multikueue-e2e-sequential
test-multikueue-e2e-sequential: setup-e2e-env run-test-e2e-multikueue-sequential-$(E2E_KIND_VERSION:kindest/node:v%=%) ## Run the sequential MultiKueue e2e test suite.

.PHONY: test-multikueue-e2e-sequential-shard-0
test-multikueue-e2e-sequential-shard-0: GINKGO_ARGS=--label-filter=shard-0
test-multikueue-e2e-sequential-shard-0: test-multikueue-e2e-sequential

.PHONY: test-multikueue-e2e-sequential-shard-1
test-multikueue-e2e-sequential-shard-1: GINKGO_ARGS=--label-filter=shard-1
test-multikueue-e2e-sequential-shard-1: test-multikueue-e2e-sequential

.PHONY: test-multikueue-e2e-baseline-helm
test-multikueue-e2e-baseline-helm: E2E_USE_HELM=true
test-multikueue-e2e-baseline-helm: helm test-multikueue-e2e-baseline ## Run the baseline MultiKueue e2e test suite using Helm.

.PHONY: test-multikueue-e2e-extended-helm
test-multikueue-e2e-extended-helm: E2E_USE_HELM=true
test-multikueue-e2e-extended-helm: helm test-multikueue-e2e-extended ## Run the extended MultiKueue e2e test suite using Helm.

.PHONY: test-multikueue-e2e-sequential-helm
test-multikueue-e2e-sequential-helm: E2E_USE_HELM=true
test-multikueue-e2e-sequential-helm: helm test-multikueue-e2e-sequential ## Run the sequential MultiKueue e2e test suite using Helm.

.PHONY: test-multikueue-e2e-extended-ray-autoscaling-helm
test-multikueue-e2e-extended-ray-autoscaling-helm: E2E_USE_HELM=true
test-multikueue-e2e-extended-ray-autoscaling-helm: helm test-multikueue-e2e-extended-ray-autoscaling ## Run the extended MultiKueue Ray autoscaling e2e test suite using Helm.

# Assign Shard 0 variables to all parent suites AND all shard-0 targets
TEST_E2E_SHARD_0_TARGETS := test-e2e-extended test-e2e-extended-shard-0 test-tas-e2e-extended test-tas-e2e-extended-shard-0
$(TEST_E2E_SHARD_0_TARGETS): export KUBERAY_VERSION := $(KUBERAY_VERSION)
$(TEST_E2E_SHARD_0_TARGETS): export RAY_VERSION := $(RAY_VERSION)
$(TEST_E2E_SHARD_0_TARGETS): export RAYMINI_VERSION := $(RAYMINI_VERSION)

# Assign Shard 1 variables to all parent suites AND all shard-1 targets
TEST_E2E_SHARD_1_TARGETS := test-e2e-extended test-e2e-extended-shard-1 test-tas-e2e-extended test-tas-e2e-extended-shard-1
$(TEST_E2E_SHARD_1_TARGETS): export JOBSET_VERSION := $(JOBSET_VERSION)
$(TEST_E2E_SHARD_1_TARGETS): export LEADERWORKERSET_VERSION := $(LEADERWORKERSET_VERSION)
$(TEST_E2E_SHARD_1_TARGETS): export APPWRAPPER_VERSION := $(APPWRAPPER_VERSION)
$(TEST_E2E_SHARD_1_TARGETS): export KUBEFLOW_VERSION := $(KUBEFLOW_VERSION)
$(TEST_E2E_SHARD_1_TARGETS): export KUBEFLOW_MPI_VERSION := $(KUBEFLOW_MPI_VERSION)
$(TEST_E2E_SHARD_1_TARGETS): export KUBEFLOW_TRAINER_VERSION := $(KUBEFLOW_TRAINER_VERSION)

# Assign Shard 2 variables to all parent suites AND all shard-2 targets
TEST_E2E_SHARD_2_TARGETS := test-e2e-extended test-e2e-extended-shard-2
$(TEST_E2E_SHARD_2_TARGETS): export KUBERAY_VERSION := $(KUBERAY_VERSION)
$(TEST_E2E_SHARD_2_TARGETS): export RAY_VERSION := $(RAY_VERSION)
$(TEST_E2E_SHARD_2_TARGETS): export RAYMINI_VERSION := $(RAYMINI_VERSION)

## Label Taxonomy:
##   Features: appwrapper,jaxjob,jobset,kuberay,leaderworkerset,pytorchjob,trainjob,mpijob
##
## Examples:
##   Run only AppWrapper tests: GINKGO_ARGS="--label-filter=feature:appwrapper" make test-e2e-extended
.PHONY: test-e2e-extended
test-e2e-extended: E2E_NPROCS := 4
test-e2e-extended: run-test-e2e-extended-$(E2E_KIND_VERSION:kindest/node:v%=%) ## Run the extended e2e test suite (job-framework integrations) on a kind cluster.

.PHONY: test-e2e-extended-shard-0
test-e2e-extended-shard-0: E2E_NPROCS := 4
test-e2e-extended-shard-0: GINKGO_ARGS=--label-filter='feature:kuberay && shard:kuberay-a'
test-e2e-extended-shard-0: setup-e2e-env run-test-e2e-extended-$(E2E_KIND_VERSION:kindest/node:v%=%)

.PHONY: test-e2e-extended-shard-1
test-e2e-extended-shard-1: E2E_NPROCS := 4
test-e2e-extended-shard-1: GINKGO_ARGS=--label-filter=feature:appwrapper,feature:capacitybuffer,feature:jaxjob,feature:jobset,feature:leaderworkerset,feature:disaggregatedset,feature:pytorchjob,feature:trainjob,feature:mpijob
test-e2e-extended-shard-1: setup-e2e-env run-test-e2e-extended-$(E2E_KIND_VERSION:kindest/node:v%=%)

.PHONY: test-e2e-extended-shard-2
test-e2e-extended-shard-2: E2E_NPROCS := 2
test-e2e-extended-shard-2: GINKGO_ARGS=--label-filter='feature:kuberay && shard:kuberay-b'
test-e2e-extended-shard-2: setup-e2e-env run-test-e2e-extended-$(E2E_KIND_VERSION:kindest/node:v%=%)

## Label Taxonomy:
##   Features: certs,deployment,job,fairsharing,kueuectl,metrics,pod,statefulset,visibility,ha
##
## Examples:
##   Run only job tests: GINKGO_ARGS="--label-filter=feature:job" make test-e2e-baseline
##   Run only provisioning tests: GINKGO_ARGS="--label-filter=feature:provisioning" make test-e2e-baseline
.PHONY: test-e2e-baseline
test-e2e-baseline: E2E_NPROCS := 4
test-e2e-baseline: setup-e2e-env kueuectl run-test-e2e-baseline-$(E2E_KIND_VERSION:kindest/node:v%=%) ## Run the baseline e2e test suite on a kind cluster.

.PHONY: test-tas-e2e-baseline
test-tas-e2e-baseline: setup-e2e-env run-test-tas-e2e-baseline-$(E2E_KIND_VERSION:kindest/node:v%=%) ## Run the baseline Topology-Aware Scheduling (TAS) e2e test suite.

.PHONY: test-tas-e2e-extended
test-tas-e2e-extended: run-test-tas-e2e-extended-$(E2E_KIND_VERSION:kindest/node:v%=%) ## Run the extended Topology-Aware Scheduling (TAS) e2e test suite.

.PHONY: test-tas-e2e-extended-shard-0
test-tas-e2e-extended-shard-0: GINKGO_ARGS=--label-filter=feature:kuberay
test-tas-e2e-extended-shard-0: setup-e2e-env run-test-tas-e2e-extended-$(E2E_KIND_VERSION:kindest/node:v%=%)

.PHONY: test-tas-e2e-extended-shard-1
test-tas-e2e-extended-shard-1: GINKGO_ARGS=--label-filter=feature:appwrapper,feature:jobset,feature:leaderworkerset,feature:disaggregatedset,feature:pytorchjob,feature:trainjob,feature:mpijob
test-tas-e2e-extended-shard-1: setup-e2e-env run-test-tas-e2e-extended-$(E2E_KIND_VERSION:kindest/node:v%=%)

.PHONY: test-tas-e2e-baseline-helm
test-tas-e2e-baseline-helm: E2E_USE_HELM=true
test-tas-e2e-baseline-helm: helm test-tas-e2e-baseline

.PHONY: test-tas-e2e-extended-helm
test-tas-e2e-extended-helm: E2E_USE_HELM=true
test-tas-e2e-extended-helm: helm test-tas-e2e-extended

# Aliases for TAS e2e tests
.PHONY: test-e2e-tas-baseline
test-e2e-tas-baseline: test-tas-e2e-baseline

.PHONY: test-e2e-tas-extended
test-e2e-tas-extended: test-tas-e2e-extended

.PHONY: test-e2e-tas-extended-shard-0
test-e2e-tas-extended-shard-0: test-tas-e2e-extended-shard-0

.PHONY: test-e2e-tas-extended-shard-1
test-e2e-tas-extended-shard-1: test-tas-e2e-extended-shard-1

.PHONY: test-e2e-tas-baseline-helm
test-e2e-tas-baseline-helm: test-tas-e2e-baseline-helm

.PHONY: test-e2e-tas-extended-helm
test-e2e-tas-extended-helm: test-tas-e2e-extended-helm

# WAS versions of TAS e2e tests
.PHONY: test-e2e-was-tas-baseline
test-e2e-was-tas-baseline: WAS_ENABLED=true
test-e2e-was-tas-baseline: test-tas-e2e-baseline

.PHONY: test-e2e-was-tas-extended
test-e2e-was-tas-extended: WAS_ENABLED=true
test-e2e-was-tas-extended: test-tas-e2e-extended

.PHONY: test-e2e-was-tas-extended-shard-0
test-e2e-was-tas-extended-shard-0: WAS_ENABLED=true
test-e2e-was-tas-extended-shard-0: test-tas-e2e-extended-shard-0

.PHONY: test-e2e-was-tas-extended-shard-1
test-e2e-was-tas-extended-shard-1: WAS_ENABLED=true
test-e2e-was-tas-extended-shard-1: test-tas-e2e-extended-shard-1

.PHONY: test-e2e-was-tas-baseline-helm
test-e2e-was-tas-baseline-helm: WAS_ENABLED=true
test-e2e-was-tas-baseline-helm: test-tas-e2e-baseline-helm

.PHONY: test-e2e-was-tas-extended-helm
test-e2e-was-tas-extended-helm: WAS_ENABLED=true
test-e2e-was-tas-extended-helm: test-tas-e2e-extended-helm

# WAS deep integration version of TAS e2e tests
.PHONY: test-e2e-was-deep-tas-baseline
test-e2e-was-deep-tas-baseline: E2E_EXTRA_KUEUE_FEATURE_GATES=SchedulerLibraryIntegration=true,SchedulerLibraryDeepIntegration=true
test-e2e-was-deep-tas-baseline: test-tas-e2e-baseline

.PHONY: test-e2e-was-deep-tas-baseline-basic-fit
test-e2e-was-deep-tas-baseline-basic-fit: GINKGO_ARGS=--label-filter="feature:tas-basic-fit"
test-e2e-was-deep-tas-baseline-basic-fit: test-tas-e2e-deepintegration

.PHONY: test-tas-e2e-deepintegration
test-tas-e2e-deepintegration: export JOBSET_VERSION := $(JOBSET_VERSION)
test-tas-e2e-deepintegration: export LEADERWORKERSET_VERSION := $(LEADERWORKERSET_VERSION)
test-tas-e2e-deepintegration: GINKGO_ARGS ?= --label-filter="feature:was-deepintegration"
test-tas-e2e-deepintegration: setup-e2e-env run-test-tas-e2e-deepintegration-$(E2E_KIND_VERSION:kindest/node:v%=%)

.PHONY: test-e2e-was-deep-tas-extended
test-e2e-was-deep-tas-extended: E2E_EXTRA_KUEUE_FEATURE_GATES=SchedulerLibraryIntegration=true,SchedulerLibraryDeepIntegration=true,GenericWorkload=true
test-e2e-was-deep-tas-extended: test-tas-e2e-extended

.PHONY: test-e2e-was-deep-tas-extended-shard-0
test-e2e-was-deep-tas-extended-shard-0: E2E_EXTRA_KUEUE_FEATURE_GATES=SchedulerLibraryIntegration=true,SchedulerLibraryDeepIntegration=true,GenericWorkload=true
test-e2e-was-deep-tas-extended-shard-0: test-tas-e2e-extended-shard-0

.PHONY: test-e2e-was-deep-tas-extended-shard-1
test-e2e-was-deep-tas-extended-shard-1: E2E_EXTRA_KUEUE_FEATURE_GATES=SchedulerLibraryIntegration=true,SchedulerLibraryDeepIntegration=true,GenericWorkload=true
test-e2e-was-deep-tas-extended-shard-1: test-tas-e2e-extended-shard-1

# Backwards compatibility aliases for CI/Prow
.PHONY: test-tas-was-e2e-baseline
test-tas-was-e2e-baseline: test-e2e-was-tas-baseline

.PHONY: test-tas-was-e2e-extended
test-tas-was-e2e-extended: test-e2e-was-tas-extended

.PHONY: test-tas-was-e2e-extended-shard-0
test-tas-was-e2e-extended-shard-0: test-e2e-was-tas-extended-shard-0

.PHONY: test-tas-was-e2e-extended-shard-1
test-tas-was-e2e-extended-shard-1: test-e2e-was-tas-extended-shard-1

.PHONY: test-tas-was-e2e-baseline-helm
test-tas-was-e2e-baseline-helm: test-e2e-was-tas-baseline-helm

.PHONY: test-tas-was-e2e-extended-helm
test-tas-was-e2e-extended-helm: test-e2e-was-tas-extended-helm

.PHONY: test-e2e-certmanager
test-e2e-certmanager: setup-e2e-env run-test-e2e-certmanager-$(E2E_KIND_VERSION:kindest/node:v%=%) ## Run the cert-manager e2e test suite.

.PHONY: test-e2e-networkpolicy
test-e2e-networkpolicy: setup-e2e-env run-test-e2e-networkpolicy-$(E2E_KIND_VERSION:kindest/node:v%=%) ## Run the NetworkPolicy e2e test suite.

## Label Taxonomy:
##   Features: admissionfairsharing, certs, failurerecoverypolicy, localqueuemetrics, managejobswithoutqueuename, objectretentionpolicies, podintegrationautoenablement, reconcile, visibility, waitforpodsready
## Examples:
##   Run only Admission Fair Sharing tests: GINKGO_ARGS="--label-filter=feature:admissionfairsharing" make test-e2e-sequential-baseline
##   Run only Certs tests: GINKGO_ARGS="--label-filter=feature:certs" make test-e2e-sequential-baseline
##   Run only Failure Recovery Policy tests: GINKGO_ARGS="--label-filter=feature:failurerecoverypolicy" make test-e2e-sequential-baseline
##   Run only shard 0 tests: make test-e2e-sequential-baseline-shard-0
##   Run only shard 1 tests: make test-e2e-sequential-baseline-shard-1
.PHONY: test-e2e-sequential-baseline
test-e2e-sequential-baseline: setup-e2e-env run-test-e2e-sequential-baseline-$(E2E_KIND_VERSION:kindest/node:v%=%) ## Run the baseline sequential e2e test suite.

.PHONY: test-e2e-sequential-baseline-shard-0
test-e2e-sequential-baseline-shard-0: GINKGO_ARGS=--label-filter=shard-0
test-e2e-sequential-baseline-shard-0: test-e2e-sequential-baseline

.PHONY: test-e2e-sequential-baseline-shard-1
test-e2e-sequential-baseline-shard-1: GINKGO_ARGS=--label-filter=shard-1
test-e2e-sequential-baseline-shard-1: test-e2e-sequential-baseline

.PHONY: test-e2e-sequential-baseline-helm
test-e2e-sequential-baseline-helm: E2E_USE_HELM=true
test-e2e-sequential-baseline-helm: helm test-e2e-sequential-baseline

# Assign Shard 0 variables to the shard-0 target
TEST_E2E_SEQUENTIAL_EXTENDED_SHARD_0_TARGETS := test-e2e-sequential-extended test-e2e-sequential-extended-shard-0
$(TEST_E2E_SEQUENTIAL_EXTENDED_SHARD_0_TARGETS): export JOBSET_VERSION := $(JOBSET_VERSION)
$(TEST_E2E_SEQUENTIAL_EXTENDED_SHARD_0_TARGETS): export APPWRAPPER_VERSION := $(APPWRAPPER_VERSION)
$(TEST_E2E_SEQUENTIAL_EXTENDED_SHARD_0_TARGETS): export LEADERWORKERSET_VERSION := $(LEADERWORKERSET_VERSION)

# Assign Shard 1 variables to the shard-1 target
TEST_E2E_SEQUENTIAL_EXTENDED_SHARD_1_TARGETS := test-e2e-sequential-extended test-e2e-sequential-extended-shard-1
$(TEST_E2E_SEQUENTIAL_EXTENDED_SHARD_1_TARGETS): export SPARKOPERATOR_VERSION := $(SPARKOPERATOR_VERSION)

## Label Taxonomy:
##   Features: managejobswithoutqueuename, workloadidentifierannotations, disaggregatedset, spark
## Examples:
##   Run only Spark Integration tests: GINKGO_ARGS="--label-filter=feature:spark" make test-e2e-sequential-extended
.PHONY: test-e2e-sequential-extended
test-e2e-sequential-extended: setup-e2e-env helm run-test-e2e-sequential-extended-$(E2E_KIND_VERSION:kindest/node:v%=%) ## Run the extended sequential e2e test suite.

.PHONY: test-e2e-sequential-extended-shard-0
test-e2e-sequential-extended-shard-0: GINKGO_ARGS=--label-filter=feature:managejobswithoutqueuename,feature:workloadidentifierannotations,feature:disaggregatedset
test-e2e-sequential-extended-shard-0: setup-e2e-env run-test-e2e-sequential-extended-$(E2E_KIND_VERSION:kindest/node:v%=%)

.PHONY: test-e2e-sequential-extended-shard-1
test-e2e-sequential-extended-shard-1: GINKGO_ARGS=--label-filter=feature:spark
test-e2e-sequential-extended-shard-1: setup-e2e-env helm run-test-e2e-sequential-extended-$(E2E_KIND_VERSION:kindest/node:v%=%)

.PHONY: test-e2e-sequential-extended-helm
test-e2e-sequential-extended-helm: E2E_USE_HELM=true
test-e2e-sequential-extended-helm: helm test-e2e-sequential-extended

.PHONY: test-e2e-dra-baseline
test-e2e-dra-baseline: setup-e2e-env helm run-test-e2e-dra-baseline-$(E2E_KIND_VERSION:kindest/node:v%=%) ## Run the Dynamic Resource Allocation (DRA) e2e test suite.

.PHONY: test-e2e-multikueue-dra
test-e2e-multikueue-dra: setup-e2e-env helm run-test-e2e-multikueue-dra-$(E2E_KIND_VERSION:kindest/node:v%=%) ## Run the MultiKueue Dynamic Resource Allocation (DRA) e2e test suite.

.PHONY: test-e2e-multikueue-dra-helm
test-e2e-multikueue-dra-helm: E2E_USE_HELM=true
test-e2e-multikueue-dra-helm: test-e2e-multikueue-dra ## Run the MultiKueue Dynamic Resource Allocation (DRA) e2e test suite using Helm.

run-test-e2e-baseline-%: K8S_VERSION = $(@:run-test-e2e-baseline-%=%)
run-test-e2e-baseline-%:
	@echo Running baseline e2e for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
		PROMETHEUS_OPERATOR_VERSION=$(PROMETHEUS_OPERATOR_VERSION) \
		KIND_CLUSTER_FILE="kind-cluster.yaml" E2E_TARGET_FOLDER="singlecluster/baseline" \
		E2E_CONFIG_FOLDER="baseline" \
		E2E_NETWORK_POLICIES=true \
		E2E_EXTRA_TARGET_FOLDER="networkpolicy" \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		./hack/testing/e2e-test.sh

run-test-e2e-extended-%: K8S_VERSION = $(@:run-test-e2e-extended-%=%)
run-test-e2e-extended-%:
	@echo Running extended e2e for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
		USE_RAY_FOR_TESTS=$(USE_RAY_FOR_TESTS) \
		KIND_CLUSTER_FILE="kind-cluster.yaml" E2E_TARGET_FOLDER="singlecluster/extended" \
		E2E_CONFIG_FOLDER="extended" \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		./hack/testing/e2e-test.sh

run-test-multikueue-e2e-baseline-%: K8S_VERSION = $(@:run-test-multikueue-e2e-baseline-%=%)
run-test-multikueue-e2e-baseline-%:
	@echo Running baseline multikueue e2e for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_TARGET_FOLDER="multikueue/baseline" \
		E2E_CONFIG_FOLDER="multikueue/baseline" \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		./hack/testing/e2e-multikueue-test.sh

run-test-multikueue-e2e-extended-%: K8S_VERSION = $(@:run-test-multikueue-e2e-extended-%=%)
run-test-multikueue-e2e-extended-%:
	@echo Running extended multikueue e2e for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
		USE_RAY_FOR_TESTS=$(USE_RAY_FOR_TESTS) \
		E2E_TARGET_FOLDER="multikueue/extended" \
		E2E_CONFIG_FOLDER=$(E2E_CONFIG_FOLDER) \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		./hack/testing/e2e-multikueue-test.sh

run-test-tas-e2e-baseline-%: K8S_VERSION = $(@:run-test-tas-e2e-baseline-%=%)
run-test-tas-e2e-baseline-%:
	@echo Running tas e2e baseline for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
		KIND_CLUSTER_FILE="kind-cluster-tas.yaml" E2E_TARGET_FOLDER="singlecluster/tasapi/baseline" \
		E2E_CONFIG_FOLDER="baseline" \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		E2E_EXTRA_KUEUE_FEATURE_GATES="$(E2E_EXTRA_KUEUE_FEATURE_GATES)" \
		./hack/testing/e2e-test.sh

run-test-tas-e2e-deepintegration-%: K8S_VERSION = $(@:run-test-tas-e2e-deepintegration-%=%)
run-test-tas-e2e-deepintegration-%:
	@echo Running tas e2e deep integration for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
		KIND_CLUSTER_FILE="kind-cluster-tas.yaml" E2E_TARGET_FOLDER="singlecluster/tasapi" \
		E2E_CONFIG_FOLDER="tasapi/deepintegration" \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		./hack/testing/e2e-test.sh

run-test-tas-e2e-extended-%: K8S_VERSION = $(@:run-test-tas-e2e-extended-%=%)
run-test-tas-e2e-extended-%:
	@echo Running tas e2e extended for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
		USE_RAY_FOR_TESTS=$(USE_RAY_FOR_TESTS) \
		KIND_CLUSTER_FILE="kind-cluster-tas.yaml" E2E_TARGET_FOLDER="singlecluster/tasapi/extended" \
		E2E_CONFIG_FOLDER="extended" \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		E2E_EXTRA_KUEUE_FEATURE_GATES="$(E2E_EXTRA_KUEUE_FEATURE_GATES)" \
		./hack/testing/e2e-test.sh

run-test-e2e-sequential-baseline-%: K8S_VERSION = $(@:run-test-e2e-sequential-baseline-%=%)
run-test-e2e-sequential-baseline-%:
	@echo Running sequential baseline e2e for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
	ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
	E2E_MODE=$(E2E_MODE) \
	E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
	E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
	KIND_CLUSTER_FILE="kind-cluster.yaml" E2E_TARGET_FOLDER="sequential/baseline" \
	E2E_CONFIG_FOLDER="baseline" \
	E2E_NETWORK_POLICIES=true \
	TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
	E2E_USE_HELM=$(E2E_USE_HELM) \
	./hack/testing/e2e-test.sh

run-test-e2e-sequential-extended-%: K8S_VERSION = $(@:run-test-e2e-sequential-extended-%=%)
run-test-e2e-sequential-extended-%:
	@echo Running sequential extended e2e for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
	ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
	E2E_MODE=$(E2E_MODE) \
	E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
	E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
	KIND_CLUSTER_FILE="kind-cluster.yaml" E2E_TARGET_FOLDER="sequential/extended" \
	E2E_CONFIG_FOLDER="extended" \
	TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
	E2E_USE_HELM=$(E2E_USE_HELM) \
	./hack/testing/e2e-test.sh

run-test-e2e-certmanager-%: K8S_VERSION = $(@:run-test-e2e-certmanager-%=%)
run-test-e2e-certmanager-%:
	@echo Running certmanager e2e for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
		KIND_CLUSTER_FILE="kind-cluster.yaml" E2E_TARGET_FOLDER="certmanager" \
		CERTMANAGER_VERSION=$(CERTMANAGER_VERSION) \
		PROMETHEUS_OPERATOR_VERSION=$(PROMETHEUS_OPERATOR_VERSION) \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		./hack/testing/e2e-test.sh

run-test-e2e-networkpolicy-%: K8S_VERSION = $(@:run-test-e2e-networkpolicy-%=%)
run-test-e2e-networkpolicy-%:
	@echo Running NetworkPolicy e2e for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
		KIND_CLUSTER_FILE="kind-cluster.yaml" E2E_TARGET_FOLDER="networkpolicy" \
		E2E_CONFIG_FOLDER="baseline" \
		E2E_NETWORK_POLICIES=true \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		./hack/testing/e2e-test.sh

run-test-e2e-dra-baseline-%: K8S_VERSION = $(@:run-test-e2e-dra-baseline-%=%)
run-test-e2e-dra-baseline-%:
	@echo Running DRA e2e for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
		KIND_CLUSTER_FILE="kind-cluster.yaml" E2E_TARGET_FOLDER="dra/whole-device" \
		E2E_CONFIG_FOLDER="dra/whole-device" \
		DRA_EXAMPLE_DRIVER_VERSION=$(DRA_EXAMPLE_DRIVER_VERSION) \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		./hack/testing/e2e-test.sh

run-test-e2e-multikueue-dra-%: K8S_VERSION = $(@:run-test-e2e-multikueue-dra-%=%)
run-test-e2e-multikueue-dra-%:
	@echo Running multikueue DRA e2e for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
		DRA_EXAMPLE_DRIVER_VERSION=$(DRA_EXAMPLE_DRIVER_VERSION) \
		E2E_TARGET_FOLDER="multikueue/dra" \
		E2E_CONFIG_FOLDER="dra/whole-device" \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		./hack/testing/e2e-multikueue-test.sh

.PHONY: test-e2e-dra-counter
test-e2e-dra-counter: setup-e2e-env helm run-test-e2e-dra-counter-$(E2E_KIND_VERSION:kindest/node:v%=%)

run-test-e2e-dra-counter-%: K8S_VERSION = $(@:run-test-e2e-dra-counter-%=%)
run-test-e2e-dra-counter-%:
	@echo Running DRA Partitionable Devices e2e for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
		KIND_CLUSTER_FILE="kind-cluster.yaml" E2E_TARGET_FOLDER="dra/counter" \
		E2E_CONFIG_FOLDER="dra/counter" \
		DRA_EXAMPLE_DRIVER_VERSION=$(DRA_EXAMPLE_DRIVER_VERSION) \
		DRA_GPU_PARTITIONS=4 \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		./hack/testing/e2e-test.sh

.PHONY: test-e2e-dra-capacity
test-e2e-dra-capacity: setup-e2e-env helm run-test-e2e-dra-capacity-$(E2E_KIND_VERSION:kindest/node:v%=%)

run-test-e2e-dra-capacity-%: K8S_VERSION = $(@:run-test-e2e-dra-capacity-%=%)
run-test-e2e-dra-capacity-%:
	@echo Running DRA Consumable Capacity e2e for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
		KIND_CLUSTER_FILE="kind-cluster.yaml" E2E_TARGET_FOLDER="dra/capacity" \
		E2E_CONFIG_FOLDER="dra/capacity" \
		DRA_EXAMPLE_DRIVER_VERSION=$(DRA_EXAMPLE_DRIVER_VERSION) \
		DRA_GPU_ALLOW_MULTIPLE_ALLOCATIONS=true \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		./hack/testing/e2e-test.sh

.PHONY: test-e2e-dra-tas
test-e2e-dra-tas: setup-e2e-env helm run-test-e2e-dra-tas-$(E2E_KIND_VERSION:kindest/node:v%=%)

run-test-e2e-dra-tas-%: K8S_VERSION = $(@:run-test-e2e-dra-tas-%=%)
run-test-e2e-dra-tas-%:
	@echo Running DRA device feasibility with TAS e2e for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
		KIND_CLUSTER_FILE="kind-cluster.yaml" E2E_TARGET_FOLDER="dra/tas" \
		E2E_CONFIG_FOLDER="dra/tas" \
		DRA_EXAMPLE_DRIVER_VERSION=$(DRA_EXAMPLE_DRIVER_VERSION) \
		DRA_GPU_NUM_DEVICES=2 \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		./hack/testing/e2e-test.sh

run-test-e2e-multikueue-sequential-%: K8S_VERSION = $(@:run-test-e2e-multikueue-sequential-%=%)
run-test-e2e-multikueue-sequential-%:
	@echo Running multikueue sequential suite of e2e tests for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		E2E_ENFORCE_OPERATOR_UPDATE=$(E2E_ENFORCE_OPERATOR_UPDATE) \
		E2E_TARGET_FOLDER="multikueue/sequential" \
		E2E_CONFIG_FOLDER="multikueue/sequential" \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		CLUSTERPROFILE_VERSION=$(CLUSTERPROFILE_VERSION) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		./hack/testing/e2e-multikueue-test.sh

# Run e2e tests against k/k main (latest CI build) with WAS enabled
K8S_MAIN_NODE_IMAGE ?= k8s-main:latest
.PHONY: test-e2e-k8s-main-was
test-e2e-k8s-main-was: setup-e2e-env kind-k8s-main-image-build run-test-e2e-k8s-main-was

.PHONY: kind-k8s-main-image-build
kind-k8s-main-image-build: kind
	@echo "Fetching latest Kubernetes CI build version..."
	$(eval K8S_CI_VERSION := $(or \
		$(shell $(PROJECT_DIR)/hack/testing/retry.sh -- curl -fsSL https://dl.k8s.io/ci/latest.txt), \
		$(error failed to fetch latest Kubernetes CI version)))
	@echo "Building kind node image from k/k main: $(K8S_CI_VERSION)"
	$(NETWORK_RETRY) $(KIND) build node-image --image=$(K8S_MAIN_NODE_IMAGE) \
		"https://dl.k8s.io/ci/$(K8S_CI_VERSION)/kubernetes-server-linux-$(shell go env GOARCH).tar.gz"

.PHONY: run-test-e2e-k8s-main-was
run-test-e2e-k8s-main-was:
	@echo Running e2e for k8s main with WAS enabled
	E2E_KIND_VERSION="$(K8S_MAIN_NODE_IMAGE)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		KIND_CLUSTER_FILE="kind-cluster.yaml" E2E_TARGET_FOLDER="singlecluster/wasapi" \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		WAS_ENABLED=true \
		./hack/testing/e2e-test.sh

# Complements test-e2e-k8s-main-was: that lane tracks k/k main for early warning,
# this one pins a release to develop WAS features against a stable target.
# The suite needs an API server that serves scheduling.k8s.io/v1beta1, so the lane
# defaults to 1.37 instead of the repo-wide default, while still following
# E2E_K8S_VERSION when a caller picks a version.
ifeq ($(origin E2E_K8S_VERSION),file)
E2E_WAS_K8S_VERSION := 1.37
else
E2E_WAS_K8S_VERSION := $(E2E_K8S_VERSION)
endif
E2E_WAS_K8S_FULL_VERSION := $(or $(filter $(E2E_WAS_K8S_VERSION).%,$(E2E_K8S_VERSIONS)),$(E2E_WAS_K8S_VERSION).0)

.PHONY: test-e2e-was-api
test-e2e-was-api: setup-e2e-env run-test-e2e-was-api-$(E2E_WAS_K8S_FULL_VERSION) ## Run the WAS API e2e test suite on a kind cluster of a released Kubernetes version (follows E2E_K8S_VERSION, defaults to 1.37).

# Backwards compatibility alias for CI/Prow
.PHONY: test-e2e-was
test-e2e-was: test-e2e-was-api

run-test-e2e-was-api-%: K8S_VERSION = $(@:run-test-e2e-was-api-%=%)
run-test-e2e-was-api-%:
	@echo Running WAS API e2e for k8s ${K8S_VERSION}
	E2E_KIND_VERSION="kindest/node:v$(K8S_VERSION)" KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ARTIFACTS="$(ARTIFACTS)/$@" IMAGE_TAG=$(IMAGE_TAG) GINKGO_ARGS="$(E2E_GINKGO_ARGS)" \
		E2E_MODE=$(E2E_MODE) \
		E2E_SKIP_REINSTALL=$(E2E_SKIP_REINSTALL) \
		KIND_CLUSTER_FILE="kind-cluster.yaml" E2E_TARGET_FOLDER="singlecluster/wasapi" \
		TEST_LOG_LEVEL=$(TEST_LOG_LEVEL) \
		E2E_USE_HELM=$(E2E_USE_HELM) \
		WAS_ENABLED=true \
		./hack/testing/e2e-test.sh

SCALABILITY_RUNNER := $(BIN_DIR)/performance-scheduler-runner
.PHONY: performance-scheduler-runner
performance-scheduler-runner:
	$(GO_BUILD_ENV) $(GO_CMD) build -ldflags="$(LD_FLAGS)" -o $(SCALABILITY_RUNNER) test/performance/scheduler/runner/main.go

MINIMALKUEUE_RUNNER := $(BIN_DIR)/minimalkueue
.PHONY: minimalkueue
minimalkueue:
	$(GO_BUILD_ENV) $(GO_CMD) build -ldflags="$(LD_FLAGS)" -o $(MINIMALKUEUE_RUNNER) test/performance/scheduler/minimalkueue/main.go

MULTIKUEUE_PERFORMANCE_RUNNER := $(BIN_DIR)/performance-multikueue
.PHONY: performance-multikueue-runner
performance-multikueue-runner:
	$(GO_BUILD_ENV) $(GO_CMD) build -ldflags="$(LD_FLAGS)" -o $(MULTIKUEUE_PERFORMANCE_RUNNER) ./test/performance/multikueue

ifdef SCALABILITY_CPU_PROFILE
override SCALABILITY_EXTRA_ARGS += --withCPUProfile=true
endif

ifdef SCALABILITY_MEM_PROFILE
override SCALABILITY_EXTRA_ARGS += --withMemProfile=true
endif

ifdef SCALABILITY_ENABLE_FAIR_SHARING
override SCALABILITY_EXTRA_ARGS += --enableFairSharing=true
endif

ifdef SCALABILITY_ENABLE_FAIR_SHARING_REFILL
override SCALABILITY_EXTRA_ARGS += --enableFairSharingRefill=true
endif

ifdef SCALABILITY_REFILL_BUDGET
override SCALABILITY_EXTRA_ARGS += --refillBudget=$(SCALABILITY_REFILL_BUDGET)
endif

ifndef NO_SCALABILITY_KUEUE_LOGS
override SCALABILITY_EXTRA_ARGS += --withLogs=true --logToFile=true
endif

SCALABILITY_SCRAPE_INTERVAL ?= 5s
ifndef NO_SCALABILITY_SCRAPE
SCALABILITY_SCRAPE_ARGS +=  --metricsScrapeInterval=$(SCALABILITY_SCRAPE_INTERVAL)
endif

ifdef SCALABILITY_SCRAPE_URL
SCALABILITY_SCRAPE_ARGS +=  --metricsScrapeURL=$(SCALABILITY_SCRAPE_URL)
endif

SCALABILITY_GENERATOR_CONFIG ?= $(PROJECT_DIR)/test/performance/scheduler/configs/baseline/generator.yaml

.PHONY: run-performance-scheduler
run-performance-scheduler: envtest performance-scheduler-runner minimalkueue
	mkdir -p "$(ARTIFACTS)/$@"
	KUBEBUILDER_ASSETS="$(KUBEBUILDER_ASSETS)" \
	$(SCALABILITY_RUNNER) \
		--o "$(ARTIFACTS)/$@" \
		--crds=$(PROJECT_DIR)/config/components/crd/bases \
		--generatorConfig=$(SCALABILITY_GENERATOR_CONFIG) \
		--minimalKueue=$(MINIMALKUEUE_RUNNER) $(SCALABILITY_EXTRA_ARGS) $(SCALABILITY_SCRAPE_ARGS)

.PHONY: test-performance-scheduler-once
test-performance-scheduler-once: gotestsum run-performance-scheduler
	$(GOTESTSUM) --junitfile $(ARTIFACTS)/junit.xml -- $(GO_TEST_FLAGS) ./test/performance/scheduler/checker  \
		--summary=$(ARTIFACTS)/run-performance-scheduler/summary.yaml \
		--cmdStats=$(ARTIFACTS)/run-performance-scheduler/minimalkueue.stats.yaml \
		--range=$(PROJECT_DIR)/test/performance/scheduler/configs/baseline/rangespec.yaml

PERFORMANCE_RETRY_COUNT?=2
.PHONY: test-performance-scheduler
test-performance-scheduler:
	ARTIFACTS="$(ARTIFACTS)/$@" ./hack/testing/performance-test.sh $(PERFORMANCE_RETRY_COUNT) test-performance-scheduler-once

.PHONY: run-performance-scheduler-in-cluster
run-performance-scheduler-in-cluster: envtest performance-scheduler-runner
	mkdir -p "$(ARTIFACTS)/$@"
	KUBEBUILDER_ASSETS="$(KUBEBUILDER_ASSETS)" \
	$(SCALABILITY_RUNNER) \
		--o "$(ARTIFACTS)/$@" \
		--generatorConfig=$(SCALABILITY_GENERATOR_CONFIG) \
		--qps=1000 --burst=2000 --timeout=15m $(SCALABILITY_SCRAPE_ARGS)

##@ MultiKueue Performance Testing

MULTIKUEUE_PERFORMANCE_CONFIG ?= $(PROJECT_DIR)/test/performance/multikueue/configs/baseline/configuration.yaml
MULTIKUEUE_PERFORMANCE_EXPECTATIONS ?= $(PROJECT_DIR)/test/performance/multikueue/configs/baseline/expectations.yaml
MULTIKUEUE_RECONNECT_PERFORMANCE_CONFIG ?= $(PROJECT_DIR)/test/performance/multikueue/configs/reconnect/configuration.yaml
MULTIKUEUE_RECONNECT_PERFORMANCE_EXPECTATIONS ?= $(PROJECT_DIR)/test/performance/multikueue/configs/reconnect/expectations.yaml

# These tests also run in unit CI; retain a focused target for performance workflows.
.PHONY: test-performance-multikueue-runner
test-performance-multikueue-runner: gotestsum
	mkdir -p $(ARTIFACTS)
	$(GOTESTSUM) --junitfile $(ARTIFACTS)/junit-performance-multikueue-runner.xml -- \
		$(GOFLAGS) $(GO_TEST_FLAGS) ./test/performance/multikueue/...

# Runs one MultiKueue scenario into $(ARTIFACTS)/<target>. $(1): configuration file.
define run-performance-multikueue-scenario
mkdir -p "$(ARTIFACTS)/$@"
KUBEBUILDER_ASSETS="$(KUBEBUILDER_ASSETS)" \
$(MULTIKUEUE_PERFORMANCE_RUNNER) \
	--o "$(ARTIFACTS)/$@" \
	--crds=$(PROJECT_DIR)/config/components/crd/bases \
	--config=$(1) $(MULTIKUEUE_PERFORMANCE_ARGS)
endef

# Checks the summary of one MultiKueue scenario. $(1): run target, $(2): configuration file,
# $(3): expectations file, $(4): JUnit report name.
define check-performance-multikueue-scenario
$(GOTESTSUM) --junitfile $(ARTIFACTS)/junit-$(4).xml -- \
	$(GOFLAGS) $(GO_TEST_FLAGS) ./test/performance/multikueue/checker \
	--summary=$(ARTIFACTS)/$(1)/summary.yaml \
	--config=$(2) \
	--expectations=$(3)
endef

.PHONY: run-performance-multikueue
run-performance-multikueue: envtest performance-multikueue-runner
	$(call run-performance-multikueue-scenario,$(MULTIKUEUE_PERFORMANCE_CONFIG))

.PHONY: test-performance-multikueue-once
test-performance-multikueue-once: test-performance-multikueue-runner run-performance-multikueue
	$(call check-performance-multikueue-scenario,run-performance-multikueue,$(MULTIKUEUE_PERFORMANCE_CONFIG),$(MULTIKUEUE_PERFORMANCE_EXPECTATIONS),performance-multikueue)

.PHONY: test-performance-multikueue
test-performance-multikueue:
	ARTIFACTS="$(ARTIFACTS)/$@" ./hack/testing/performance-test.sh $(PERFORMANCE_RETRY_COUNT) test-performance-multikueue-once

.PHONY: run-performance-multikueue-reconnect
run-performance-multikueue-reconnect: envtest performance-multikueue-runner
	$(call run-performance-multikueue-scenario,$(MULTIKUEUE_RECONNECT_PERFORMANCE_CONFIG))

.PHONY: test-performance-multikueue-reconnect-once
test-performance-multikueue-reconnect-once: test-performance-multikueue-runner run-performance-multikueue-reconnect
	$(call check-performance-multikueue-scenario,run-performance-multikueue-reconnect,$(MULTIKUEUE_RECONNECT_PERFORMANCE_CONFIG),$(MULTIKUEUE_RECONNECT_PERFORMANCE_EXPECTATIONS),performance-multikueue-reconnect)

.PHONY: test-performance-multikueue-reconnect
test-performance-multikueue-reconnect:
	ARTIFACTS="$(ARTIFACTS)/$@" ./hack/testing/performance-test.sh $(PERFORMANCE_RETRY_COUNT) test-performance-multikueue-reconnect-once

##@ Scheduler Performance Testing with TAS

SCALABILITY_TAS_GENERATOR_CONFIG ?= $(PROJECT_DIR)/test/performance/scheduler/configs/tas/generator.yaml
SCALABILITY_TAS_RANGE_FILE ?= $(PROJECT_DIR)/test/performance/scheduler/configs/tas/rangespec.yaml

.PHONY: run-tas-performance-scheduler
run-tas-performance-scheduler: envtest performance-scheduler-runner minimalkueue
	mkdir -p "$(ARTIFACTS)/$@"
	KUBEBUILDER_ASSETS="$(KUBEBUILDER_ASSETS)" \
	$(SCALABILITY_RUNNER) \
		--o "$(ARTIFACTS)/$@" \
		--crds=$(PROJECT_DIR)/config/components/crd/bases \
		--generatorConfig=$(SCALABILITY_TAS_GENERATOR_CONFIG) \
		--minimalKueue=$(MINIMALKUEUE_RUNNER) \
		--enableTAS=true --timeout=20m $(SCALABILITY_EXTRA_ARGS) $(SCALABILITY_SCRAPE_ARGS)

.PHONY: test-tas-performance-scheduler-once
test-tas-performance-scheduler-once: gotestsum run-tas-performance-scheduler
	$(GOTESTSUM) --junitfile $(ARTIFACTS)/junit.xml -- $(GO_TEST_FLAGS) ./test/performance/scheduler/checker  \
		--summary=$(ARTIFACTS)/run-tas-performance-scheduler/summary.yaml \
		--cmdStats=$(ARTIFACTS)/run-tas-performance-scheduler/minimalkueue.stats.yaml \
		--range=$(SCALABILITY_TAS_RANGE_FILE)

.PHONY: test-tas-performance-scheduler
test-tas-performance-scheduler:
	ARTIFACTS="$(ARTIFACTS)/$@" ./hack/testing/performance-test.sh $(PERFORMANCE_RETRY_COUNT) test-tas-performance-scheduler-once

.PHONY: run-tas-performance-scheduler-in-cluster
run-tas-performance-scheduler-in-cluster: envtest performance-scheduler-runner
	mkdir -p "$(ARTIFACTS)/$@"
	KUBEBUILDER_ASSETS="$(KUBEBUILDER_ASSETS)" \
	$(SCALABILITY_RUNNER) \
		--o "$(ARTIFACTS)/$@" \
		--generatorConfig=$(SCALABILITY_TAS_GENERATOR_CONFIG) \
		--enableTAS=true \
		--qps=1000 --burst=2000 --timeout=25m $(SCALABILITY_SCRAPE_ARGS)

##@ Scheduler Performance Testing with TAS and DRA

SCALABILITY_TAS_DRA_GENERATOR_CONFIG ?= $(PROJECT_DIR)/test/performance/scheduler/configs/tas-dra/generator.yaml
SCALABILITY_TAS_DRA_RANGE_FILE ?= $(PROJECT_DIR)/test/performance/scheduler/configs/tas-dra/rangespec.yaml

.PHONY: run-tas-dra-performance-scheduler
run-tas-dra-performance-scheduler: envtest performance-scheduler-runner minimalkueue
	mkdir -p "$(ARTIFACTS)/$@"
	KUBEBUILDER_ASSETS="$(KUBEBUILDER_ASSETS)" \
	$(SCALABILITY_RUNNER) \
		--o "$(ARTIFACTS)/$@" \
		--crds=$(PROJECT_DIR)/config/components/crd/bases \
		--generatorConfig=$(SCALABILITY_TAS_DRA_GENERATOR_CONFIG) \
		--minimalKueue=$(MINIMALKUEUE_RUNNER) \
		--enableTAS=true --enableDRA=true --timeout=20m $(SCALABILITY_EXTRA_ARGS) $(SCALABILITY_SCRAPE_ARGS)

.PHONY: test-tas-dra-performance-scheduler-once
test-tas-dra-performance-scheduler-once: gotestsum run-tas-dra-performance-scheduler
	$(GOTESTSUM) --junitfile $(ARTIFACTS)/junit.xml -- $(GO_TEST_FLAGS) ./test/performance/scheduler/checker  \
		--summary=$(ARTIFACTS)/run-tas-dra-performance-scheduler/summary.yaml \
		--cmdStats=$(ARTIFACTS)/run-tas-dra-performance-scheduler/minimalkueue.stats.yaml \
		--range=$(SCALABILITY_TAS_DRA_RANGE_FILE)

.PHONY: test-tas-dra-performance-scheduler
test-tas-dra-performance-scheduler:
	ARTIFACTS="$(ARTIFACTS)/$@" ./hack/testing/performance-test.sh $(PERFORMANCE_RETRY_COUNT) test-tas-dra-performance-scheduler-once

##@ Scheduler Performance Testing with TAS and DRA devices with attributes

SCALABILITY_TAS_DRA_ATTRIBUTES_GENERATOR_CONFIG ?= $(PROJECT_DIR)/test/performance/scheduler/configs/tas-dra-attributes/generator.yaml
SCALABILITY_TAS_DRA_ATTRIBUTES_RANGE_FILE ?= $(PROJECT_DIR)/test/performance/scheduler/configs/tas-dra-attributes/rangespec.yaml

.PHONY: run-tas-dra-attributes-performance-scheduler
run-tas-dra-attributes-performance-scheduler: envtest performance-scheduler-runner minimalkueue
	mkdir -p "$(ARTIFACTS)/$@"
	KUBEBUILDER_ASSETS="$(KUBEBUILDER_ASSETS)" \
	$(SCALABILITY_RUNNER) \
		--o "$(ARTIFACTS)/$@" \
		--crds=$(PROJECT_DIR)/config/components/crd/bases \
		--generatorConfig=$(SCALABILITY_TAS_DRA_ATTRIBUTES_GENERATOR_CONFIG) \
		--minimalKueue=$(MINIMALKUEUE_RUNNER) \
		--enableTAS=true --enableDRA=true --timeout=20m $(SCALABILITY_EXTRA_ARGS) $(SCALABILITY_SCRAPE_ARGS)

.PHONY: test-tas-dra-attributes-performance-scheduler-once
test-tas-dra-attributes-performance-scheduler-once: gotestsum run-tas-dra-attributes-performance-scheduler
	$(GOTESTSUM) --junitfile $(ARTIFACTS)/junit.xml -- $(GO_TEST_FLAGS) ./test/performance/scheduler/checker  \
		--summary=$(ARTIFACTS)/run-tas-dra-attributes-performance-scheduler/summary.yaml \
		--cmdStats=$(ARTIFACTS)/run-tas-dra-attributes-performance-scheduler/minimalkueue.stats.yaml \
		--range=$(SCALABILITY_TAS_DRA_ATTRIBUTES_RANGE_FILE)

.PHONY: test-tas-dra-attributes-performance-scheduler
test-tas-dra-attributes-performance-scheduler:
	ARTIFACTS="$(ARTIFACTS)/$@" ./hack/testing/performance-test.sh $(PERFORMANCE_RETRY_COUNT) test-tas-dra-attributes-performance-scheduler-once

##@ Scheduler Performance Testing with Admission Fair Sharing

SCALABILITY_AFS_GENERATOR_CONFIG ?= $(PROJECT_DIR)/test/performance/scheduler/configs/afs/generator.yaml
SCALABILITY_AFS_RANGE_FILE ?= $(PROJECT_DIR)/test/performance/scheduler/configs/afs/rangespec.yaml

.PHONY: run-afs-performance-scheduler
run-afs-performance-scheduler: envtest performance-scheduler-runner minimalkueue
	mkdir -p "$(ARTIFACTS)/$@"
	KUBEBUILDER_ASSETS="$(KUBEBUILDER_ASSETS)" \
	$(SCALABILITY_RUNNER) \
		--o "$(ARTIFACTS)/$@" \
		--crds=$(PROJECT_DIR)/config/components/crd/bases \
		--generatorConfig=$(SCALABILITY_AFS_GENERATOR_CONFIG) \
		--minimalKueue=$(MINIMALKUEUE_RUNNER) \
		--enableAdmissionFairSharing=true --timeout=20m $(SCALABILITY_EXTRA_ARGS) $(SCALABILITY_SCRAPE_ARGS)

.PHONY: test-afs-performance-scheduler-once
test-afs-performance-scheduler-once: gotestsum run-afs-performance-scheduler
	$(GOTESTSUM) --junitfile $(ARTIFACTS)/junit.xml -- $(GO_TEST_FLAGS) ./test/performance/scheduler/checker  \
		--summary=$(ARTIFACTS)/run-afs-performance-scheduler/summary.yaml \
		--cmdStats=$(ARTIFACTS)/run-afs-performance-scheduler/minimalkueue.stats.yaml \
		--range=$(SCALABILITY_AFS_RANGE_FILE)

.PHONY: test-afs-performance-scheduler
test-afs-performance-scheduler:
	ARTIFACTS="$(ARTIFACTS)/$@" ./hack/testing/performance-test.sh $(PERFORMANCE_RETRY_COUNT) test-afs-performance-scheduler-once

##@ Scheduler Performance Testing - Large Scale

SCALABILITY_LARGE_SCALE_GENERATOR_CONFIG ?= $(PROJECT_DIR)/test/performance/scheduler/configs/large-scale/generator.yaml
SCALABILITY_LARGE_SCALE_RANGE_FILE ?= $(PROJECT_DIR)/test/performance/scheduler/configs/large-scale/rangespec.yaml

.PHONY: run-large-scale-performance-scheduler
run-large-scale-performance-scheduler: envtest performance-scheduler-runner minimalkueue
	mkdir -p "$(ARTIFACTS)/$@"
	KUBEBUILDER_ASSETS="$(KUBEBUILDER_ASSETS)" \
	$(SCALABILITY_RUNNER) \
		--o "$(ARTIFACTS)/$@" \
		--crds=$(PROJECT_DIR)/config/components/crd/bases \
		--generatorConfig=$(SCALABILITY_LARGE_SCALE_GENERATOR_CONFIG) \
		--minimalKueue=$(MINIMALKUEUE_RUNNER) \
		--timeout=30m $(SCALABILITY_EXTRA_ARGS) $(SCALABILITY_SCRAPE_ARGS)

.PHONY: test-large-scale-performance-scheduler-once
test-large-scale-performance-scheduler-once: gotestsum run-large-scale-performance-scheduler
	$(GOTESTSUM) --junitfile $(ARTIFACTS)/junit.xml -- $(GO_TEST_FLAGS) ./test/performance/scheduler/checker  \
		--summary=$(ARTIFACTS)/run-large-scale-performance-scheduler/summary.yaml \
		--cmdStats=$(ARTIFACTS)/run-large-scale-performance-scheduler/minimalkueue.stats.yaml \
		--range=$(SCALABILITY_LARGE_SCALE_RANGE_FILE)

.PHONY: test-large-scale-performance-scheduler
test-large-scale-performance-scheduler:
	ARTIFACTS="$(ARTIFACTS)/$@" ./hack/testing/performance-test.sh $(PERFORMANCE_RETRY_COUNT) test-large-scale-performance-scheduler-once

.PHONY: run-large-scale-performance-scheduler-in-cluster
run-large-scale-performance-scheduler-in-cluster: envtest performance-scheduler-runner
	mkdir -p "$(ARTIFACTS)/$@"
	KUBEBUILDER_ASSETS="$(KUBEBUILDER_ASSETS)" \
	$(SCALABILITY_RUNNER) \
		--o "$(ARTIFACTS)/$@" \
		--generatorConfig=$(SCALABILITY_LARGE_SCALE_GENERATOR_CONFIG) \
		--qps=1000 --burst=2000 --timeout=30m $(SCALABILITY_SCRAPE_ARGS)

.PHONY: ginkgo-top
ginkgo-top:
# Let Go fetch only this report tool's dependencies rather than every pinned tool.
	cd $(TOOLS_DIR) && $(NETWORK_INSTALL_RETRY) $(GO_BUILD_ENV) $(GO_CMD) build -mod=readonly -ldflags="$(LD_FLAGS)" -o $(BIN_DIR)/ginkgo-top ./ginkgo-top

.PHONY: setup-e2e-env
# helm is added here only for an E2E_USE_HELM=true override; the -helm, Spark operator and DRA targets depend on it directly.
setup-e2e-env: yq dep-crds kind $(if $(filter true,$(E2E_USE_HELM)),helm) ginkgo ginkgo-top kubectl ## Setup environment for e2e tests without running tests.
	@echo "Setting up environment for e2e tests"

.PHONY: test-e2e-kueueviz-local
test-e2e-kueueviz-local: setup-kueueviz-e2e-env ## Run end-to-end tests for kueueviz without running kueue tests.
	CYPRESS_SCREENSHOTS_FOLDER=$(ARTIFACTS)/cypress/screenshots CYPRESS_VIDEOS_FOLDER=$(ARTIFACTS)/cypress/videos \
	ARTIFACTS=$(ARTIFACTS) KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) PROJECT_DIR=$(PROJECT_DIR)/ \
	KIND_CLUSTER_FILE="kind-cluster.yaml" IMAGE_TAG=$(IMAGE_TAG) ${PROJECT_DIR}/hack/testing/e2e-kueueviz-local.sh

# KueueViz uses Cypress and a shell RBAC test, not Ginkgo or external job operators.
.PHONY: setup-kueueviz-e2e-env
setup-kueueviz-e2e-env: yq kind $(if $(filter true,$(E2E_USE_HELM)),helm) kubectl

.PHONY: test-kueueviz-backend
test-kueueviz-backend: ## Run KueueViz backend tests.
	cd $(PROJECT_DIR)/cmd/kueueviz/backend && \
	$(NETWORK_INSTALL_RETRY) $(GO_CMD) mod download && \
	$(GO_CMD) test $(GOFLAGS) $(GO_TEST_FLAGS) ./...

.PHONY: test-e2e-kueueviz
# Export through Make so quoted GOFLAGS are not reinterpreted by the recipe shell.
test-e2e-kueueviz: export KUEUEVIZ_BACKEND_GOFLAGS = $(GOFLAGS) $(filter -race,$(GO_TEST_FLAGS))
test-e2e-kueueviz: export KUEUEVIZ_MAKE = $(MAKE)
test-e2e-kueueviz: export KUEUEVIZ_TEST_GOFLAGS = $(GOFLAGS)
test-e2e-kueueviz: export KUEUEVIZ_TEST_FLAGS = $(GO_TEST_FLAGS)
test-e2e-kueueviz: export KUEUEVIZ_TEST_GO_CMD = $(GO_CMD)
test-e2e-kueueviz: setup-kueueviz-e2e-env ## Run end-to-end tests for kueueviz without running kueue tests.
	@echo Starting kueueviz end to end test in containers
	CYPRESS_SCREENSHOTS_FOLDER=$(ARTIFACTS)/cypress/screenshots CYPRESS_VIDEOS_FOLDER=$(ARTIFACTS)/cypress/videos \
	ARTIFACTS=$(ARTIFACTS) KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) PROJECT_DIR=$(PROJECT_DIR)/ \
	KIND_CLUSTER_FILE="kind-cluster.yaml" IMAGE_TAG=$(IMAGE_TAG) KUEUEVIZ_RUN_BACKEND_TESTS=true \
	${PROJECT_DIR}/hack/testing/e2e-kueueviz-backend.sh

.PHONY: verify-ci-build-times
verify-ci-build-times: ## Verify that CI build times are below threshold.
	python3 ./hack/tools/prow-runtimes/prow_runtimes.py --kueue-presubmits --limit 5 --only-success --only-merge-pool --threshold-stat=second_longest --threshold 14m
