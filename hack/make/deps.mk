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

EXTERNAL_CRDS_DIR ?= $(PROJECT_DIR)/dep-crds

# Read required module versions from go.mod. `go list -m` downloads module
# metadata, and $(shell) ignores its failure, so a proxy timeout used to
# install the tool at module@ with an empty version. $(or) runs $(error)
# only when the lookup prints nothing.
module_version = $(or $(shell GO_CMD="$(GO_CMD)" python3 $(PROJECT_DIR)/hack/tools-installer/module_version.py "$(1)" "$(2)"),$(error failed to resolve $(2) from $(1)/go.mod))

GINKGO_VERSION ?= $(call module_version,$(TOOLS_DIR),github.com/onsi/ginkgo/v2)
GOLANGCI_LINT_VERSION ?= $(call module_version,$(TOOLS_DIR),github.com/golangci/golangci-lint/v2)
CONTROLLER_GEN_VERSION ?= $(call module_version,$(TOOLS_DIR),sigs.k8s.io/controller-tools)
ENVTEST_VERSION ?= $(call module_version,$(TOOLS_DIR),sigs.k8s.io/controller-runtime/tools/setup-envtest)
GOTESTSUM_VERSION ?= $(call module_version,$(TOOLS_DIR),gotest.tools/gotestsum)
GOPHERAGE_VERSION ?= $(call module_version,$(TOOLS_DIR),k8s.io/test-infra)
GOJQ_VERSION ?= $(call module_version,$(TOOLS_DIR),github.com/itchyny/gojq)
KIND_VERSION ?= $(call module_version,$(TOOLS_DIR),sigs.k8s.io/kind)
KUBECTL_VERSION ?= v$(E2E_K8S_FULL_VERSION)
KUBECTL_DOWNLOAD_TIMEOUT ?= 300
# Update the per-platform archive checksums in the lychee target together with this version.
# Linux uses the static musl builds, which run on any glibc or musl distribution.
LYCHEE_VERSION ?= 0.24.2
YQ_VERSION ?= $(call module_version,$(TOOLS_DIR),github.com/mikefarah/yq/v4)
HELM_VERSION ?= $(call module_version,$(TOOLS_DIR),helm.sh/helm/v4)
HELM_UNITTEST_PLUGIN_VERSION ?= $(call module_version,$(TOOLS_DIR),github.com/helm-unittest/helm-unittest)
GENREF_VERSION = $(call module_version,$(TOOLS_DIR),github.com/kubernetes-sigs/reference-docs/genref)
HUGO_VERSION ?= $(call module_version,$(TOOLS_DIR),github.com/gohugoio/hugo)
MDTOC_VERSION ?= $(call module_version,$(TOOLS_DIR),sigs.k8s.io/mdtoc)
HELM_DOCS_VERSION ?= $(call module_version,$(TOOLS_DIR),github.com/norwoodj/helm-docs)
MOCKGEN_VERSION ?= $(call module_version,$(TOOLS_DIR),go.uber.org/mock)

# Versions for external controllers
JOBSET_VERSION = $(call module_version,$(PROJECT_DIR),sigs.k8s.io/jobset)
KUBEFLOW_VERSION = $(call module_version,$(PROJECT_DIR),github.com/kubeflow/training-operator)
KUBEFLOW_TRAINER_VERSION = $(call module_version,$(PROJECT_DIR),github.com/kubeflow/trainer/v2)
KUBEFLOW_MPI_VERSION = $(call module_version,$(PROJECT_DIR),github.com/kubeflow/mpi-operator)
KUBERAY_VERSION = $(call module_version,$(PROJECT_DIR),github.com/ray-project/kuberay/ray-operator)
APPWRAPPER_VERSION = $(call module_version,$(PROJECT_DIR),github.com/project-codeflare/appwrapper)
LEADERWORKERSET_VERSION = $(call module_version,$(PROJECT_DIR),sigs.k8s.io/lws)
CLUSTERPROFILE_VERSION = $(call module_version,$(PROJECT_DIR),sigs.k8s.io/cluster-inventory-api)
# go.mod may pin spark-operator to a commit on its main branch, which has no Helm chart or
# controller image. Dropping the pre-release suffix gives the release that e2e installs.
SPARKOPERATOR_VERSION = $(firstword $(subst -, ,$(call module_version,$(PROJECT_DIR),github.com/kubeflow/spark-operator/v2)))
CERTMANAGER_VERSION = $(call module_version,$(TOOLS_DIR),github.com/cert-manager/cert-manager)
DRA_EXAMPLE_DRIVER_VERSION = $(call module_version,$(TOOLS_DIR),sigs.k8s.io/dra-example-driver)

GOLANGCI_LINT = $(BIN_DIR)/golangci-lint
GOLANGCI_LINT_KAL = $(BIN_DIR)/golangci-lint-kube-api-linter
CONTROLLER_GEN = $(BIN_DIR)/controller-gen
GINKGO = $(BIN_DIR)/ginkgo
GOTESTSUM = $(BIN_DIR)/gotestsum
GOPHERAGE = $(BIN_DIR)/gopherage
GOJQ = $(BIN_DIR)/gojq
KIND = $(BIN_DIR)/kind
KUBECTL = $(BIN_DIR)/kubectl
LYCHEE = $(BIN_DIR)/lychee
ENVTEST = $(BIN_DIR)/setup-envtest
YQ = $(BIN_DIR)/yq
HELM = $(BIN_DIR)/helm
GENREF = $(BIN_DIR)/genref
HUGO = $(BIN_DIR)/hugo
DART_SASS_DIR = $(BIN_DIR)/dart-sass
MDTOC = $(BIN_DIR)/mdtoc
HELM_DOCS = $(BIN_DIR)/helm-docs
MOCKGEN = $(BIN_DIR)/mockgen

MPI_ROOT = $(shell $(GO_CMD) list -m -mod=readonly -f "{{.Dir}}" github.com/kubeflow/mpi-operator)
KF_TRAINING_ROOT = $(shell $(GO_CMD) list -m -mod=readonly -f "{{.Dir}}" github.com/kubeflow/training-operator)
KF_TRAINER_ROOT = $(shell $(GO_CMD) list -m -mod=readonly -f "{{.Dir}}" github.com/kubeflow/trainer/v2)
RAY_ROOT = $(shell $(GO_CMD) list -m -mod=readonly -f "{{.Dir}}" github.com/ray-project/kuberay/ray-operator)
JOBSET_ROOT = $(shell $(GO_CMD) list -m -mod=readonly -f "{{.Dir}}" sigs.k8s.io/jobset)
CLUSTER_AUTOSCALER_ROOT = $(shell $(GO_CMD) list -m -mod=readonly -f "{{.Dir}}" k8s.io/autoscaler/cluster-autoscaler/apis)
APPWRAPPER_ROOT = $(shell $(GO_CMD) list -m -mod=readonly -f "{{.Dir}}" github.com/project-codeflare/appwrapper)
LEADERWORKERSET_ROOT = $(shell $(GO_CMD) list -m -mod=readonly -f "{{.Dir}}" sigs.k8s.io/lws)
CLUSTERPROFILE_ROOT = $(shell $(GO_CMD) list -m -mod=readonly -f "{{.Dir}}" sigs.k8s.io/cluster-inventory-api)
SPARKOPERATOR_ROOT = $(shell $(GO_CMD) list -m -mod=readonly -f "{{.Dir}}" github.com/kubeflow/spark-operator/v2)

##@ Tools

HELM_UNITTEST_PLUGIN_URL = https://github.com/helm-unittest/helm-unittest.git
HELM_UNITTEST_PLUGIN_DIR = $(BIN_DIR)/helm-plugins/$(notdir $(HELM_UNITTEST_PLUGIN_URL))

NETWORK_RETRY = $(PROJECT_DIR)/hack/testing/retry.sh --stream
NETWORK_INSTALL_RETRY = $(NETWORK_RETRY) -- env

# Sets an image in a kustomization.yaml with yq: $(KUSTOMIZATION_SET_IMAGE) DIR NAME=NEW_NAME[:NEW_TAG][@DIGEST]
KUSTOMIZATION_SET_IMAGE = YQ="$(YQ)" $(PROJECT_DIR)/hack/kustomization-set-image.sh

.PHONY: golangci-lint
golangci-lint: ## Download the pinned upstream golangci-lint binary if necessary.
	GO_CMD="$(GO_CMD)" python3 $(PROJECT_DIR)/hack/tools-installer/install.py golangci-lint "$(GOLANGCI_LINT_VERSION)" "$(GOLANGCI_LINT)"

.PHONY: golangci-lint-kal
golangci-lint-kal: golangci-lint ## Build golangci-lint-kal from custom configuration.
	# The custom builder runs in golangci-lint's module; keep Kueue's selected Go toolchain.
	@identity=$$( { $(GO_CMD) env GOVERSION GOHOSTOS GOHOSTARCH; echo $(GOLANGCI_LINT_VERSION); cat hack/testing/kal-linter/.custom-gcl.yaml; $(GOLANGCI_LINT) version; } | cksum); \
	marker="$(GOLANGCI_LINT_KAL).source-version"; \
	if [ -x "$(GOLANGCI_LINT_KAL)" ] && [ -f "$$marker" ] && [ "$$(cat "$$marker")" = "$$identity" ]; then exit 0; fi; \
	(cd hack/testing/kal-linter && $(NETWORK_INSTALL_RETRY) GOTOOLCHAIN=$(shell $(GO_CMD) env GOVERSION) $(GOLANGCI_LINT) custom --version $(GOLANGCI_LINT_VERSION)) && \
	mv hack/testing/kal-linter/bin/golangci-lint-kube-api-linter "$(GOLANGCI_LINT_KAL)" && \
	printf '%s\n' "$$identity" > "$$marker"

.PHONY: controller-gen
controller-gen: ## Build and reuse the pinned controller-gen tool.
	GO_CMD="$(GO_CMD)" bash $(PROJECT_DIR)/hack/tools-installer/source.sh "$(CONTROLLER_GEN)" "sigs.k8s.io/controller-tools" "$(CONTROLLER_GEN_VERSION)" "sigs.k8s.io/controller-tools/cmd/controller-gen"

.PHONY: envtest
envtest: ## Build and reuse the pinned setup-envtest tool.
	GO_CMD="$(GO_CMD)" bash $(PROJECT_DIR)/hack/tools-installer/source.sh "$(ENVTEST)" "sigs.k8s.io/controller-runtime/tools/setup-envtest" "$(ENVTEST_VERSION)" "sigs.k8s.io/controller-runtime/tools/setup-envtest"

# Fail in CI when cmd/go auto-downloaded a toolchain (lagging golang image).
# Wire only into golang-image Prow entry points (test, test-fuzz,
# test-integration, performance wrappers, ...). Do not attach to tool installers
# such as ginkgo or gotestsum: setup-e2e-env installs them on kubekins, whose Go
# we do not control.
.PHONY: verify-go-toolchain
verify-go-toolchain: ## Report Go toolchain; in CI fail if auto-downloaded.
	GO_CMD="$(GO_CMD)" GO_MOD="$(PROJECT_DIR)/go.mod" bash $(PROJECT_DIR)/hack/testing/verify-go-toolchain.sh

.PHONY: ginkgo
ginkgo: ## Build and reuse the pinned Ginkgo test runner.
	GO_CMD="$(GO_CMD)" bash $(PROJECT_DIR)/hack/tools-installer/source.sh "$(GINKGO)" "github.com/onsi/ginkgo/v2" "$(GINKGO_VERSION)" "github.com/onsi/ginkgo/v2/ginkgo"

.PHONY: gotestsum
gotestsum: ## Download the pinned upstream gotestsum binary if necessary.
	GO_CMD="$(GO_CMD)" python3 $(PROJECT_DIR)/hack/tools-installer/install.py gotestsum "$(GOTESTSUM_VERSION)" "$(GOTESTSUM)"

.PHONY: gopherage
gopherage: ## Build and reuse the pinned gopherage coverage-profile merger.
	GO_CMD="$(GO_CMD)" bash $(PROJECT_DIR)/hack/tools-installer/source.sh "$(GOPHERAGE)" "k8s.io/test-infra" "$(GOPHERAGE_VERSION)" "k8s.io/test-infra/gopherage"

.PHONY: gojq
gojq: ## Build and reuse the pinned gojq JSON processor.
	GO_CMD="$(GO_CMD)" bash $(PROJECT_DIR)/hack/tools-installer/source.sh "$(GOJQ)" "github.com/itchyny/gojq" "$(GOJQ_VERSION)" "github.com/itchyny/gojq/cmd/gojq"

.PHONY: kind
kind: ## Download the pinned upstream kind binary if necessary.
	GO_CMD="$(GO_CMD)" python3 $(PROJECT_DIR)/hack/tools-installer/install.py kind "$(KIND_VERSION)" "$(KIND)"

.PHONY: kubectl
kubectl: ## Download kubectl locally if necessary.
	@if [ "$$($(KUBECTL) version --client 2>/dev/null | sed -n 's/^Client Version: //p')" = "$(KUBECTL_VERSION)" ]; then exit 0; fi; \
	echo "Downloading kubectl $(KUBECTL_VERSION) locally..."; \
	case "$$($(GO_CMD) env GOOS)/$$($(GO_CMD) env GOARCH)" in \
		linux/amd64|linux/arm64|linux/ppc64le|linux/s390x|darwin/amd64|darwin/arm64) ;; \
		*) echo "Unsupported kubectl platform: $$($(GO_CMD) env GOOS)/$$($(GO_CMD) env GOARCH)" >&2; exit 1 ;; \
	esac; \
	command -v curl >/dev/null || { echo "curl is required to download kubectl" >&2; exit 1; }; \
	{ command -v sha256sum >/dev/null || command -v shasum >/dev/null; } || { echo "sha256sum or shasum is required to verify kubectl" >&2; exit 1; }; \
	tmp_dir=$$(mktemp -d); \
	trap 'rm -r "$$tmp_dir"' EXIT; \
	kubectl_url="https://dl.k8s.io/release/$(KUBECTL_VERSION)/bin/$$($(GO_CMD) env GOOS)/$$($(GO_CMD) env GOARCH)/kubectl"; \
	$(NETWORK_RETRY) curl -fsSL --connect-timeout 10 --max-time "$(KUBECTL_DOWNLOAD_TIMEOUT)" -o "$$tmp_dir/kubectl" "$$kubectl_url"; \
	$(NETWORK_RETRY) curl -fsSL --connect-timeout 10 --max-time "$(KUBECTL_DOWNLOAD_TIMEOUT)" -o "$$tmp_dir/kubectl.sha256" "$$kubectl_url.sha256"; \
	if command -v sha256sum >/dev/null; then \
		(cd "$$tmp_dir" && echo "$$(cat kubectl.sha256)  kubectl" | sha256sum --check -); \
	else \
		(cd "$$tmp_dir" && echo "$$(cat kubectl.sha256)  kubectl" | shasum -a 256 --check -); \
	fi; \
	mkdir -p "$(BIN_DIR)"; \
	install -m 0755 "$$tmp_dir/kubectl" "$(KUBECTL)"

.PHONY: lychee
lychee: ## Download the pinned lychee link checker if necessary.
	@if [ "$$($(LYCHEE) --version 2>/dev/null)" = "lychee $(LYCHEE_VERSION)" ]; then exit 0; fi; \
	echo "Downloading lychee $(LYCHEE_VERSION) locally..."; \
	case "$$($(GO_CMD) env GOOS)/$$($(GO_CMD) env GOARCH)" in \
		linux/amd64) target=x86_64-unknown-linux-musl; sha256=73657a111819a30c47c08352896796f23d64e4eb2b3ed39b6d32149241566fc5 ;; \
		linux/arm64) target=aarch64-unknown-linux-musl; sha256=5d0b0e3aeab240f41920c633a6eaf97599be6eedda034b36e858ede7dba5e535 ;; \
		darwin/amd64) target=x86_64-apple-darwin; sha256=887503a9cff667d322b8d0892b40bf49976eb9507af8483220a3706cdad55978 ;; \
		darwin/arm64) target=aarch64-apple-darwin; sha256=c9d3740ea2d891854d37116c9fba840f37b6e7c89d330e7db84ac333631c4977 ;; \
		*) echo "Unsupported lychee platform: $$($(GO_CMD) env GOOS)/$$($(GO_CMD) env GOARCH)" >&2; exit 1 ;; \
	esac; \
	command -v curl >/dev/null || { echo "curl is required to download lychee" >&2; exit 1; }; \
	{ command -v sha256sum >/dev/null || command -v shasum >/dev/null; } || { echo "sha256sum or shasum is required to verify lychee" >&2; exit 1; }; \
	tmp_dir=$$(mktemp -d); \
	trap 'rm -r "$$tmp_dir"' EXIT; \
	archive="lychee-$$target.tar.gz"; \
	$(NETWORK_RETRY) curl -fsSL --connect-timeout 10 --max-time 300 -o "$$tmp_dir/$$archive" "https://github.com/lycheeverse/lychee/releases/download/lychee-v$(LYCHEE_VERSION)/$$archive" || exit 1; \
	if command -v sha256sum >/dev/null; then \
		(cd "$$tmp_dir" && echo "$$sha256  $$archive" | sha256sum --check -); \
	else \
		(cd "$$tmp_dir" && echo "$$sha256  $$archive" | shasum -a 256 --check -); \
	fi || exit 1; \
	tar -xzf "$$tmp_dir/$$archive" -C "$$tmp_dir" || exit 1; \
	mkdir -p "$(BIN_DIR)"; \
	install -m 0755 "$$tmp_dir/lychee-$$target/lychee" "$(LYCHEE)" || exit 1

.PHONY: yq
yq: ## Download the pinned upstream yq binary if necessary.
	GO_CMD="$(GO_CMD)" python3 $(PROJECT_DIR)/hack/tools-installer/install.py yq "$(YQ_VERSION)" "$(YQ)"

.PHONY: helm
helm: ## Download helm locally if necessary.
	@if [ "$$($(HELM) version --template '{{.Version}}' 2>/dev/null)" = "$(HELM_VERSION)" ]; then exit 0; fi; \
	echo "Downloading helm $(HELM_VERSION) locally..."; \
	platform="$$($(GO_CMD) env GOOS)-$$($(GO_CMD) env GOARCH)"; \
	case "$$platform" in \
		linux-amd64|linux-arm64|linux-ppc64le|linux-s390x|darwin-amd64|darwin-arm64) ;; \
		*) echo "Unsupported helm platform: $$platform" >&2; exit 1 ;; \
	esac; \
	tmp_dir=$$(mktemp -d); \
	trap 'rm -r "$$tmp_dir"' EXIT; \
	archive="helm-$(HELM_VERSION)-$$platform.tar.gz"; \
	$(NETWORK_RETRY) curl -fsSL --connect-timeout 10 --max-time 300 -o "$$tmp_dir/$$archive" "https://get.helm.sh/$$archive"; \
	$(NETWORK_RETRY) curl -fsSL --connect-timeout 10 --max-time 300 -o "$$tmp_dir/$$archive.sha256sum" "https://get.helm.sh/$$archive.sha256sum"; \
	if command -v sha256sum >/dev/null; then \
		(cd "$$tmp_dir" && sha256sum -c "$$archive.sha256sum"); \
	else \
		(cd "$$tmp_dir" && shasum -a 256 -c "$$archive.sha256sum"); \
	fi || exit 1; \
	tar -xzf "$$tmp_dir/$$archive" -C "$$tmp_dir"; \
	mkdir -p "$(BIN_DIR)"; \
	install -m 0755 "$$tmp_dir/$$platform/helm" "$(HELM)"

.PHONY: helm-unittest-plugin
helm-unittest-plugin: helm ## Download helm-unittest locally if necessary.
	@# Helm registers the plugin before running its install hook, so plugin list can include an unusable plugin.
	@if ! HELM_PLUGINS=$(BIN_DIR)/helm-plugins $(HELM) unittest --help >/dev/null 2>&1; then \
		if ! $(NETWORK_RETRY) \
			--cleanup 'rm -rf "$(HELM_UNITTEST_PLUGIN_DIR)"' \
			-- env HELM_PLUGINS=$(BIN_DIR)/helm-plugins \
			$(HELM) plugin install $(HELM_UNITTEST_PLUGIN_URL) --version $(HELM_UNITTEST_PLUGIN_VERSION) --verify=false; then \
			rm -rf "$(HELM_UNITTEST_PLUGIN_DIR)"; \
			exit 1; \
		fi; \
	fi

.PHONY: genref
genref: ## Build and reuse the pinned reference documentation generator.
	GO_CMD="$(GO_CMD)" bash $(PROJECT_DIR)/hack/tools-installer/source.sh "$(GENREF)" "github.com/kubernetes-sigs/reference-docs/genref" "$(GENREF_VERSION)" "github.com/kubernetes-sigs/reference-docs/genref"

.PHONY: hugo
hugo: gomod-download-tools ## Download hugo locally if necessary.
	@$(NETWORK_INSTALL_RETRY) GOBIN=$(BIN_DIR) CGO_ENABLED=1 $(GO_CMD) install -tags extended github.com/gohugoio/hugo@$(HUGO_VERSION)

.PHONY: dart-sass
dart-sass: ## Download the pinned Dart Sass required by hugo to build the site.
	$(NETWORK_INSTALL_RETRY) $(PROJECT_DIR)/site/scripts/install-dart-sass.sh $(DART_SASS_DIR)

.PHONY: mdtoc
mdtoc: ## Download the pinned upstream mdtoc binary if necessary.
	GO_CMD="$(GO_CMD)" python3 $(PROJECT_DIR)/hack/tools-installer/install.py mdtoc "$(MDTOC_VERSION)" "$(MDTOC)"

.PHONY: helm-docs
helm-docs: ## Download the pinned upstream helm-docs binary if necessary.
	GO_CMD="$(GO_CMD)" python3 $(PROJECT_DIR)/hack/tools-installer/install.py helm-docs "$(HELM_DOCS_VERSION)" "$(HELM_DOCS)"

.PHONY: mockgen
mockgen: ## Build and reuse the pinned mock generator.
	CGO_ENABLED=1 GO_CMD="$(GO_CMD)" bash $(PROJECT_DIR)/hack/tools-installer/source.sh "$(MOCKGEN)" "go.uber.org/mock" "$(MOCKGEN_VERSION)" "go.uber.org/mock/mockgen"

##@ External CRDs

.PHONY: mpi-operator-crd
mpi-operator-crd: ## Copy the CRDs from the mpi-operator to the dep-crds directory.
mpi-operator-crd: gomod-download
	@echo "→ Copying the CRDs from the mpi-operator to the dep-crds directory..."
	mkdir -p $(EXTERNAL_CRDS_DIR)/mpi-operator/
	cp -f $(MPI_ROOT)/manifests/base/* $(EXTERNAL_CRDS_DIR)/mpi-operator/

.PHONY: kf-training-operator-crd
kf-training-operator-crd: ## Copy the CRDs from the training-operator to the dep-crds directory.
kf-training-operator-crd: gomod-download
	@echo "→ Copying the CRDs from the training-operator to the dep-crds directory..."
	@## Removing kubeflow.org_mpijobs.yaml is required as the version of MPIJob is conflicting between training-operator and mpi-operator - in integration tests.
	mkdir -p $(EXTERNAL_CRDS_DIR)/training-operator-crds/
	find $(KF_TRAINING_ROOT)/manifests/base/crds/* -type f -not -name "kubeflow.org_mpijobs.yaml" -exec cp -pf {} $(EXTERNAL_CRDS_DIR)/training-operator-crds/ \;

.PHONY: kf-training-operator-manifests
kf-training-operator-manifests: ## Copy whole manifests folder from the training-operator to the dep-crds directory.
kf-training-operator-manifests: gomod-download
	@echo "→ Copying whole manifests folder from the training-operator to the dep-crds directory..."
	@## Full version of the manifest is required for e2e multikueue tests.
	if [ -d "$(EXTERNAL_CRDS_DIR)/training-operator" ]; then \
		chmod -R u+w "$(EXTERNAL_CRDS_DIR)/training-operator" && \
		rm -rf "$(EXTERNAL_CRDS_DIR)/training-operator"; \
	fi
	mkdir -p "$(EXTERNAL_CRDS_DIR)/training-operator"
	cp -rf "$(KF_TRAINING_ROOT)/manifests" "$(EXTERNAL_CRDS_DIR)/training-operator"

.PHONY: kf-trainer-runtimes
kf-trainer-runtimes: ## Copy the kubeflow trainer runtimes manifests to the dep-crds directory.
kf-trainer-runtimes: gomod-download
	@echo "→ Copying the kubeflow trainer runtimes manifests to the dep-crds directory..."
	mkdir -p $(EXTERNAL_CRDS_DIR)/kf-trainer-runtimes/
	cp -rf $(KF_TRAINER_ROOT)/manifests/base/runtimes/*_distributed.yaml $(EXTERNAL_CRDS_DIR)/kf-trainer-runtimes/

.PHONY: kf-trainer-crd
kf-trainer-crd: ## Copy the CRDs of the kubeflow trainer to the dep-crds directory.
kf-trainer-crd: gomod-download
	@echo "→ Copying the CRDs of the kubeflow trainer to the dep-crds directory..."
	mkdir -p $(EXTERNAL_CRDS_DIR)/kf-trainer-crds/
	cp -rf $(KF_TRAINER_ROOT)/manifests/base/crds/* $(EXTERNAL_CRDS_DIR)/kf-trainer-crds/

.PHONY: kf-trainer-manifests
kf-trainer-manifests: ## Copy whole manifests folder of the kubeflow trainer to the dep-crds directory.
kf-trainer-manifests: gomod-download
	@echo "→ Copying whole manifests folder of the kubeflow trainer to the dep-crds directory..."
	if [ -d "$(EXTERNAL_CRDS_DIR)/kf-trainer" ]; then \
		chmod -R u+w "$(EXTERNAL_CRDS_DIR)/kf-trainer" && \
		rm -rf "$(EXTERNAL_CRDS_DIR)/kf-trainer"; \
	fi
	mkdir -p "$(EXTERNAL_CRDS_DIR)/kf-trainer"
	cp -rf "$(KF_TRAINER_ROOT)/manifests" "$(EXTERNAL_CRDS_DIR)/kf-trainer"

.PHONY: ray-operator-crd
ray-operator-crd: ## Copy the CRDs from the ray-operator to the dep-crds directory.
ray-operator-crd: gomod-download
	@echo "→ Copying the CRDs from the ray-operator to the dep-crds directory..."
	mkdir -p $(EXTERNAL_CRDS_DIR)/ray-operator-crds/
	cp -f $(RAY_ROOT)/config/crd/bases/* $(EXTERNAL_CRDS_DIR)/ray-operator-crds/

.PHONY: ray-operator-manifests
ray-operator-manifests: ## Copy the whole manifests content from the ray-operator to the dep-crds directory.
ray-operator-manifests: gomod-download
	@echo "→ Copying the whole manifests content from the ray-operator to the dep-crds directory..."
	@## Full version of the manifest is required for e2e multikueue tests.
	if [ -d "$(EXTERNAL_CRDS_DIR)/ray-operator" ]; then \
		chmod -R u+w "$(EXTERNAL_CRDS_DIR)/ray-operator" && \
		rm -rf "$(EXTERNAL_CRDS_DIR)/ray-operator"; \
	fi
	mkdir -p "$(EXTERNAL_CRDS_DIR)/ray-operator"; \
	cp -rf "$(RAY_ROOT)/config/crd" "$(EXTERNAL_CRDS_DIR)/ray-operator"
	cp -rf "$(RAY_ROOT)/config/default" "$(EXTERNAL_CRDS_DIR)/ray-operator"
	cp -rf "$(RAY_ROOT)/config/rbac" "$(EXTERNAL_CRDS_DIR)/ray-operator"
	cp -rf "$(RAY_ROOT)/config/manager" "$(EXTERNAL_CRDS_DIR)/ray-operator"

.PHONY: jobset-operator-crd
jobset-operator-crd: ## Copy the CRDs from the jobset-operator to the dep-crds directory.
jobset-operator-crd: gomod-download
	@echo "→ Copying the CRDs from the jobset-operator to the dep-crds directory..."
	mkdir -p $(EXTERNAL_CRDS_DIR)/jobset-operator/
	cp -f $(JOBSET_ROOT)/config/components/crd/bases/* $(EXTERNAL_CRDS_DIR)/jobset-operator/

.PHONY: cluster-autoscaler-crd
cluster-autoscaler-crd: ## Copy the CRDs from the cluster-autoscaler to the dep-crds directory.
cluster-autoscaler-crd: gomod-download
	@echo "→ Copying the CRDs from the cluster-autoscaler to the dep-crds directory..."
	mkdir -p $(EXTERNAL_CRDS_DIR)/cluster-autoscaler/
	cp -f $(CLUSTER_AUTOSCALER_ROOT)/config/crd/* $(EXTERNAL_CRDS_DIR)/cluster-autoscaler/

.PHONY: appwrapper-crd
appwrapper-crd: ## Copy the CRDs from the appwrapper to the dep-crds directory.
appwrapper-crd: gomod-download
	@echo "→ Copying the CRDs from the appwrapper to the dep-crds directory..."
	mkdir -p $(EXTERNAL_CRDS_DIR)/appwrapper-crds/
	cp -f $(APPWRAPPER_ROOT)/config/crd/bases/* $(EXTERNAL_CRDS_DIR)/appwrapper-crds/

.PHONY: appwrapper-manifests
appwrapper-manifests: yq ## Copy whole manifests folder from the appwrapper controller to the dep-crds directory.
	@echo "→ Copy the CRDs from the appwrapper to the dep-crds directory...."
	@## Full version of the manifest required for e2e tests.
	if [ -d "$(EXTERNAL_CRDS_DIR)/appwrapper" ]; then \
		chmod -R u+w "$(EXTERNAL_CRDS_DIR)/appwrapper" && \
		rm -rf "$(EXTERNAL_CRDS_DIR)/appwrapper"; \
	fi
	mkdir -p "$(EXTERNAL_CRDS_DIR)/appwrapper"
	cp -rf "$(APPWRAPPER_ROOT)/config" "$(EXTERNAL_CRDS_DIR)/appwrapper"
	chmod u+w "$(EXTERNAL_CRDS_DIR)/appwrapper/config/manager/kustomization.yaml" && \
		$(KUSTOMIZATION_SET_IMAGE) "$(EXTERNAL_CRDS_DIR)/appwrapper/config/manager" controller=quay.io/ibm/appwrapper:${APPWRAPPER_VERSION} && \
		chmod u-w "$(EXTERNAL_CRDS_DIR)/appwrapper/config/manager/kustomization.yaml"

.PHONY: leaderworkerset-operator-crd
leaderworkerset-operator-crd: ## Copy the CRDs from the leaderworkerset-operator to the dep-crds directory.
leaderworkerset-operator-crd: gomod-download
	@echo "→ Copying the CRDs from the leaderworkerset-operator to the dep-crds directory..."
	mkdir -p $(EXTERNAL_CRDS_DIR)/leaderworkerset-operator/
	cp -f $(LEADERWORKERSET_ROOT)/config/crd/bases/* $(EXTERNAL_CRDS_DIR)/leaderworkerset-operator/

.PHONY: clusterprofile-crd
clusterprofile-crd: ## Copy the CRDs from the clusterprofile to the dep-crds directory.
clusterprofile-crd: gomod-download
	@echo "→ Copy the CRDs from the clusterprofile to the dep-crds directory."
	mkdir -p $(EXTERNAL_CRDS_DIR)/clusterprofile/
	cp -f $(CLUSTERPROFILE_ROOT)/config/crd/bases/* $(EXTERNAL_CRDS_DIR)/clusterprofile/

.PHONY: spark-operator-crd
spark-operator-crd: ## Copy the CRDs from the spark-operator to the dep-crds directory.
	mkdir -p $(EXTERNAL_CRDS_DIR)/spark-operator-crds/
	cp -rf $(SPARKOPERATOR_ROOT)/config/crd/bases/* $(EXTERNAL_CRDS_DIR)/spark-operator-crds/

.PHONY: dep-crds
dep-crds: ## Copy the CRDs from the external operators to the dep-crds directory.
dep-crds: \
	mpi-operator-crd \
	kf-training-operator-crd \
	kf-trainer-crd \
	kf-trainer-runtimes \
	ray-operator-crd \
	jobset-operator-crd \
	leaderworkerset-operator-crd \
	cluster-autoscaler-crd \
	appwrapper-crd \
	appwrapper-manifests \
	kf-training-operator-manifests \
	ray-operator-manifests \
	kf-trainer-manifests \
	clusterprofile-crd \
	spark-operator-crd
	@echo "Copying CRDs from external operators to dep-crds directory"

KUEUECTL_DOCS = $(BIN_DIR)/kueuectl-docs

.PHONY: kueuectl-docs
kueuectl-docs: generate-code ## kueuectl-docs imports generated packages (apis/config, client-go).
# Match the CLI's CGO setting so host-platform dependencies can share build-cache entries.
	CGO_ENABLED=$(CGO_ENABLED) $(GO_BUILD_ENV) $(GO_CMD) build -ldflags="$(LD_FLAGS)" -o $(KUEUECTL_DOCS) ./cmd/kueuectl-docs/main.go
