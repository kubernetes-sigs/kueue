# Copyright 2026 The Kubernetes Authors.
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

##@ Verify

GO_FMT ?= gofmt
CONTAINER_ENGINE ?= $(shell command -v podman 2>/dev/null || command -v docker 2>/dev/null)
# Map the host UID/GID even when they exceed Podman's default rootless ID range.
ifeq ($(notdir $(CONTAINER_ENGINE)),podman)
ifneq ($(shell id -u),0)
CONTAINER_USERNS_OPTS ?= --userns=keep-id
endif
endif
SKILLSAW_VERSION := $(shell grep '^FROM' "${TESTING_DIR}/skillsaw/Dockerfile" | cut -d: -f2 | cut -d@ -f1)
SKILLSAW_IMAGE := "ghcr.io/stbenjam/skillsaw:${SKILLSAW_VERSION}"
VERIFY_NPROCS ?= 8
# Bound each Go process as well as the number of concurrent build/lint processes.
# These limits apply to verify; standalone artifact builds retain their defaults.
VERIFY_GOMAXPROCS ?= 2
# Root-module lint is the last check to finish, so it gets more CPU than the rest of verify.
VERIFY_CI_LINT_GOMAXPROCS ?= 3
VERIFY_CLI_BUILD_NPROCS ?= 2
# Keep CLI coverage by default; set to 0 only when a required standalone job handles it.
VERIFY_CLI_ARTIFACTS ?= 1
ifneq ($(VERIFY_CLI_ARTIFACTS),0)
ifneq ($(VERIFY_CLI_ARTIFACTS),1)
$(error VERIFY_CLI_ARTIFACTS must be 0 or 1)
endif
endif
# Share CPU capacity with platform builds and documentation generation; 0 is unlimited.
CI_LINT_NPROCS ?= 2
# Output sync mode for parallel verification. Set to empty to disable.
# Requires GNU Make 4.0+. Values: target, line, recurse, or empty.
ifeq ($(shell uname),Darwin)
    VERIFY_OUTPUT_SYNC ?=
    # SELinux :Z relabeling and label confinement are Linux-only.
    VOLUME_FLAGS ?=
    CONTAINER_SECURITY_OPTS ?= --security-opt label=disable
else
    VERIFY_OUTPUT_SYNC ?= target
    VOLUME_FLAGS ?= :Z
    CONTAINER_SECURITY_OPTS ?=
endif
# Paths whose content is expected to be fully reproducible from sources.
# The final step of `make verify` enforces that these paths have:
# - no unstaged/staged diffs (`git diff --exit-code`)
# - no untracked files (e.g. newly generated files not added to git)
PATHS_TO_VERIFY := config/components apis charts/kueue client-go keps site/ netlify.toml test/compatibility_lifecycle $(MOCKS_DIR)

.PHONY: verify
## Main target used by CI and local development.
##
## What it does:
## - Phase 1: regenerate everything that is checked into git (Go code, docs site data, Helm docs/manifests)
## - Phase 2: run checks once their required generated inputs are ready
## - Phase 3: assert the repo is clean for $(PATHS_TO_VERIFY)
##
## Why it matters:
## A PR may compile locally while still missing generated artifacts (CRDs, docs, mocks, etc.).
## `make verify` is the "single command" that ensures you haven't forgotten to run generators and that
## the checked-in output matches what CI will expect.
##
## Notes:
## - The work is parallelized. Override parallelism with `VERIFY_NPROCS=<n> make verify`.
## - `VERIFY_GOMAXPROCS` sets Go runtime concurrency and Go's default build -p.
## - `VERIFY_CI_LINT_GOMAXPROCS` replaces it for module lint only.
## - Verify builds `VERIFY_CLI_BUILD_NPROCS` CLI platforms and lints `CI_LINT_NPROCS` modules concurrently.
## - These per-process limits reduce contention; they are not a global CPU semaphore.
## - Output is grouped by target to make failures easier to find. Disable with `VERIFY_OUTPUT_SYNC= make verify`.
## - Failed targets are listed again at the end, since under -j their output can sit far above it.
##
## How to extend `make verify`
##
## `make verify` tracks generation prerequisites for each check:
## - `verify-tree-prereqs`: targets that *may write to the working tree* (codegen, docs generation, helm docs, etc.)
## - `verify-checks`: checks that wait for the generators of their inputs; Go lint and artifact builds can overlap site generation
##
## To add a new step:
## - If it GENERATES/UPDATES files checked into git: add it under one of the `verify-*-prereqs` targets.
## - If it ONLY VALIDATES without writing files: add it to `verify-checks`.
##
## Implementation location:
## - You can define the target in this file (`hack/make/verify.mk`) if it’s verify-specific,
##   or in another included fragment (`hack/make/test.mk`, etc.) if it logically belongs there.
## - Then, wire it into the appropriate aggregator target below.
verify: ## Ensure repo is clean after generation/formatting.
	@trap 'python3 "$(PROJECT_DIR)/hack/tools-installer/install.py" --collect-logs' EXIT; \
	$(PROJECT_DIR)/hack/make-failure-summary.sh $(MAKE) -j $(VERIFY_NPROCS) $(if $(VERIFY_OUTPUT_SYNC),--output-sync=$(VERIFY_OUTPUT_SYNC)) verify-checks
	git --no-pager diff --exit-code $(PATHS_TO_VERIFY)
	@if git ls-files --exclude-standard --others $(PATHS_TO_VERIFY) | grep -q . ; then \
		echo "ERROR: untracked files found under: $(PATHS_TO_VERIFY)" >&2; \
		git ls-files --exclude-standard --others $(PATHS_TO_VERIFY) >&2; \
		exit 1; \
	fi

.PHONY: verify-go-prereqs
verify-go-prereqs: ## Prerequisites for Go-only checks.
verify-go-prereqs: generate-code generate-mocks

.PHONY: verify-docs-prereqs
verify-docs-prereqs: ## Prerequisites for docs/site checks.
verify-docs-prereqs: generate-apiref generate-kueuectl-docs generate-metrics-tables generate-featuregates sync-hugo-version toc-update

.PHONY: verify-helm-prereqs
verify-helm-prereqs: ## Prerequisites for Helm checks.
# Release preparation renders Helm docs after updating chart versions and values.
verify-helm-prereqs: compile-crd-manifests update-helm prepare-release-branch

.PHONY: verify-tree-prereqs
verify-tree-prereqs: ## Prerequisites to ensure repo is fully regenerated.
verify-tree-prereqs: verify-go-prereqs verify-docs-prereqs verify-helm-prereqs

.PHONY: verify-checks
# Propagate the budget to generators, tools, builds, and linter subprocesses.
# The unit/race jobs and standalone build targets keep their existing settings.
verify-checks: export GOMAXPROCS = $(VERIFY_GOMAXPROCS)
verify-checks: CI_LINT_GOMAXPROCS = $(VERIFY_CI_LINT_GOMAXPROCS)
## Read-only verification targets that should not mutate the repo.
## Add new check-only targets here.
verify-checks: ## Phase 2 (parallel): checks that wait for their generated inputs.
verify-checks: \
	verify-artifacts \
	verify-ci-lint \
	verify-lint-api \
	verify-fmt-verify \
	verify-e2e-common-test \
	verify-release-utils-test \
	verify-milestone-pull-test \
	verify-cherry-pick-pull-test \
	verify-unit-test-selection \
	verify-integration-test-selection \
	verify-make-failure-summary \
	verify-generation-order \
	verify-ci-tools \
	verify-retry-test \
	verify-commit-subjects \
	verify-commit-subjects-test \
	verify-kustomization-set-image-test \
	verify-kind-k8s-main-image-build \
	verify-generate-code \
	verify-merge-unit-coverage \
	verify-fetch-prow-merged-coverage \
	verify-image-build-test \
	verify-issue-assignee-cap-test \
	verify-markdown-links \
	verify-shell-lint \
	verify-helm-verify \
	verify-helm-unit-test \
	verify-npm-depcheck \
	verify-npm-lint \
	verify-npm-format-check \
	verify-npm-typecheck \
	verify-kustomize-build \
	verify-rbac-role-coverage \
	verify-kustomization-resources \
	verify-skills-lint \
	verify-ray-version

# ---- Shared check recipes -------------------------------------------------
# Each recipe is stored in a variable so that both the lightweight standalone
# target (for local dev) and the verify-* wrapper (for `make verify`) share
# the exact same commands.  Only the prerequisites differ:
#
#   standalone  →  tool binary only          (fast, for local use)
#   verify-*    →  required generation prerequisites + …
#
# A recipe-less wrapper like
#
#     verify-ci-lint: verify-tree-prereqs ci-lint   # WRONG – races under -j!
#
# lets ci-lint start while generate-code is still deleting / rewriting
# client-go/ files, because Make builds sibling prerequisites in parallel.
# Giving the wrapper its own recipe body is the only way to enforce ordering
# without recursive $(MAKE).

# Check Markdown links and the published inbound links offline with lychee.
# The inbound list must have the strict form "<kueue URL on main> | <source note>" on every non-comment line.
# Links to github.com/kubernetes-sigs/kueue (blob/tree/main) are remapped to the checked-out tree,
# so links to files and headings added by the same change pass.
# Files come from git ls-files so ignored directories (bin/, _output/) and nested clones are not scanned.
# Pass 1 checks every Markdown file outside site/ and the inbound links list.
# Pass 2 checks site/ pages, where links such as /docs/... and ../page are Hugo paths rather than
# repository paths, so only the repository URLs are checked: they are remapped through a symlink to the
# tree, and --include accepts only that symlink prefix.
define _markdown_links_recipe
@cd "$(PROJECT_DIR)" && \
inbound=hack/testing/markdown-links/inbound-links.txt; \
bad=$$(grep -nvE '^[[:space:]]*(#.*)?$$|^https://github\.com/kubernetes-sigs/kueue(/?([#?][^[:space:]]*)?|/(blob|tree)/main([/#?][^[:space:]]*)?) \| .*[^[:space:]].*$$' "$$inbound"; [ $$? -le 1 ]) || exit 1; \
if [ -n "$$bad" ]; then \
	printf '%s\n' "$$bad" | sed "s|^|$$inbound:|" >&2; \
	echo "$$inbound: each line must be a kubernetes-sigs/kueue URL on main, ' | ' and a source note" >&2; exit 1; \
fi; \
$(call _ls_repo_files,md_files,'*.md' ':!:site/' ':!:vendor/' ':!:**/node_modules/**'); \
$(call _ls_repo_files,site_files,'site/*.md' ':!:**/node_modules/**'); \
tmp_dir=$$(mktemp -d); \
trap 'rm -r "$$tmp_dir"' EXIT; \
ln -s "$(PROJECT_DIR)" "$$tmp_dir/repo"; \
printf '%s\n' "$$md_files" hack/testing/markdown-links/inbound-links.txt > "$$tmp_dir/pass1.txt"; \
printf '%s\n' "$$site_files" > "$$tmp_dir/pass2.txt"; \
check() { \
	self="$$1"; shift; \
	"$(LYCHEE)" --offline --include-fragments --no-progress --root-dir "$(PROJECT_DIR)" --index-files 'README.md,.' \
		--remap '^https://github\.com/kubernetes-sigs/kueue(?:/(?:blob|tree)/main)?/?(?:\?[^#]*)?(#.*)?$$ file://'"$$self"'/README.md$$1' \
		--remap '^https://github\.com/kubernetes-sigs/kueue/(?:blob|tree)/main/([^?#]+)(?:\?[^#]*)?(#.*)?$$ file://'"$$self"'/$$1$$2' \
		"$$@"; \
}; \
status=0; \
check "$(PROJECT_DIR)" --files-from "$$tmp_dir/pass1.txt" || status=1; \
check "$$tmp_dir/repo" --include "^file://$$tmp_dir/repo/" --files-from "$$tmp_dir/pass2.txt" || status=1; \
exit $$status
endef

# Store in shell variable $(1) the tracked and untracked, non-ignored files
# matching pathspecs $(2), one per line.
# Unlike find, git ls-files does not descend into nested Git worktrees or clones
# under the repo, so local checkouts there are not linted or formatted.
# Files deleted from the working tree but still tracked are skipped.
# Fail when git ls-files fails or nothing matches, so a check never passes
# without inspecting any file. Exit explicitly: GNU Make 3.81 ignores .SHELLFLAGS.
_ls_repo_files = $(1)=$$(git -c core.quotePath=false ls-files --cached --others --exclude-standard -- $(2)) || exit 1; \
	$(1)=$$(printf '%s\n' "$$$(1)" | while IFS= read -r f; do if [ -e "$$f" ]; then printf '%s\n' "$$f"; fi; done); \
	if [ -z "$$$(1)" ]; then echo "No files match: $(2)" >&2; exit 1; fi

# Lint each module in parallel; drop generated packages (client-go/, internal/mocks/) and vendored npm packages (node_modules/)
# from the target list — golangci-lint's path/generated exclusions only filter reported
# issues, not the analysis work, so they must be excluded before the linter runs.
# Label module totals and command timings so parallel workers remain distinguishable.
# Export CI_LINT_GOMAXPROCS here: a target-specific export would also reach lint's generation prerequisites.
# Sort so the root module, the slowest to lint, starts first instead of waiting for a free worker.
define _ci_lint_recipe
@$(if $(CI_LINT_GOMAXPROCS),export GOMAXPROCS=$(CI_LINT_GOMAXPROCS); )echo "Module lint concurrency: processes=$(CI_LINT_NPROCS), GOMAXPROCS=$${GOMAXPROCS:-default}"; \
	$(call _ls_repo_files,modules,'go.mod' '**/go.mod' ':!:site/' ':!:bin/' ':!:vendor/'); \
	printf '%s\n' "$$modules" \
	| xargs -n 1 dirname \
	| LC_ALL=C sort \
	| xargs -P $(CI_LINT_NPROCS) -n 1 sh -c ' \
		MAKE_TIMING_LABEL="lint module=$$2" MAKE_TIMING_COMMANDS=1 \
			exec "$(PROJECT_DIR)/hack/make-timed-shell.sh" -c "$$1" sh "$$2"' sh ' \
		cd "$$1" || exit 1; \
		dirs=$$($(GO_CMD) list -f "{{.Dir}}" ./... \
			| grep -vE "/(client-go|internal/mocks|node_modules)(/|$$)" \
			| sed "s|^$$(pwd)/|./|"); \
		[ -n "$$dirs" ] || exit 0; \
		$(GOLANGCI_LINT) run -v $(GOLANGCI_LINT_FIX) \
			--allow-parallel-runners \
			--timeout 15m0s \
			--config "$(PROJECT_DIR)/.golangci.yaml" \
			$$dirs'
endef

define _lint_api_recipe
$(GOLANGCI_LINT_KAL) run -v \
	--config $(PROJECT_DIR)/.golangci-kal.yaml $(GOLANGCI_LINT_FIX) \
	./apis/kueue/...
endef

define _fmt_verify_recipe
@$(call _ls_repo_files,go_files,'*.go' ':!:vendor/' ':!:bin/'); \
out=`$(GO_FMT) -l -d $$go_files` || [ -n "$$out" ] || exit 1; \
if [ -n "$$out" ]; then \
    echo "$$out"; \
    exit 1; \
fi
endef

define _shell_lint_recipe
$(PROJECT_DIR)/hack/testing/shellcheck/verify.sh
endef

define _e2e_common_test_recipe
YQ=$(YQ) bash $(PROJECT_DIR)/hack/testing/e2e-common_test.sh
endef

define _kustomization_set_image_test_recipe
YQ=$(YQ) bash $(PROJECT_DIR)/hack/testing/kustomization-set-image_test.sh
endef

define _release_utils_test_recipe
@venv_dir=$$(mktemp -d); \
trap 'rm -r "$$venv_dir"' EXIT; \
python3 -m venv "$$venv_dir"; \
"$$venv_dir/bin/python" -m pip install \
	--disable-pip-version-check \
	--no-deps \
	--only-binary=:all: \
	--require-hashes \
	--requirement $(PROJECT_DIR)/hack/releasing/requirements.txt; \
PYTHONPATH=$(PROJECT_DIR)/hack/releasing "$$venv_dir/bin/python" -m unittest discover \
	-s $(PROJECT_DIR)/hack/releasing \
	-p '*_test.py'
endef

define _milestone_pull_test_recipe
bash $(PROJECT_DIR)/hack/testing/milestone_pull_test.sh
endef

define _cherry_pick_pull_test_recipe
bash $(PROJECT_DIR)/hack/testing/cherry_pick_pull_test.sh
endef

define _helm_verify_recipe
$(HELM) lint charts/kueue
$(HELM) template charts/kueue > /dev/null
$(HELM) template charts/kueue --set enableAlphaAPIs=true > /dev/null
$(HELM) template charts/kueue --set enableKueueViz=true --set enableCertManager=true --set enablePrometheus=true > /dev/null
$(HELM) template charts/kueue --set managerConfig.controllerManagerConfigYaml="managedJobsNamespaceSelector:\n  matchExpressions:\n    - key: kubernetes.io/metadata.name\n      operator: In\n      values: [ kube-system ]" > /dev/null
$(HELM) template charts/kueue --set controllerManager.manager.priorityClassName="system-cluster-critical" > /dev/null
$(HELM) template charts/kueue --set controllerManager.nodeSelector.nodetype=infra --set 'controllerManager.tolerations[0].key=node-role.kubernetes.io/master' --set 'controllerManager.tolerations[0].operator=Exists' --set 'controllerManager.tolerations[0].effect=NoSchedule' > /dev/null
$(HELM) template charts/kueue --set enableKueueViz=true --set kueueViz.backend.nodeSelector.nodetype=infra --set 'kueueViz.backend.tolerations[0].key=node-role.kubernetes.io/master' --set 'kueueViz.backend.tolerations[0].operator=Exists' --set 'kueueViz.backend.tolerations[0].effect=NoSchedule' > /dev/null
$(HELM) template charts/kueue --set enableKueueViz=true --set kueueViz.frontend.nodeSelector.nodetype=infra --set 'kueueViz.frontend.tolerations[0].key=node-role.kubernetes.io/master' --set 'kueueViz.frontend.tolerations[0].operator=Exists' --set 'kueueViz.frontend.tolerations[0].effect=NoSchedule' > /dev/null
$(HELM) template charts/kueue --set enableKueueViz=true --set kueueViz.backend.priorityClassName="system-cluster-critical" > /dev/null
$(HELM) template charts/kueue --set enableKueueViz=true --set kueueViz.frontend.priorityClassName="system-cluster-critical" > /dev/null
$(HELM) template charts/kueue --set networkPolicy.enabled=true --set enableKueueViz=true > /dev/null
endef

define _helm_unit_test_recipe
HELM_PLUGINS=$(BIN_DIR)/helm-plugins $(HELM) unittest charts/kueue --strict --debug
cd $(PROJECT_DIR)/test/helm && $(GO_CMD) test -count=1 ./...
endef

define _npm_depcheck_recipe
$(PROJECT_DIR)/hack/testing/npm/verify.sh check-unused $(PROJECT_DIR)/cmd/kueueviz/frontend
$(PROJECT_DIR)/hack/testing/npm/verify.sh check-unused $(PROJECT_DIR)/test/e2e/kueueviz
endef

define _npm_lint_recipe
$(PROJECT_DIR)/hack/testing/npm/verify.sh lint $(PROJECT_DIR)/cmd/kueueviz/frontend
$(PROJECT_DIR)/hack/testing/npm/verify.sh lint $(PROJECT_DIR)/test/e2e/kueueviz
endef

define _npm_format_check_recipe
$(PROJECT_DIR)/hack/testing/npm/verify.sh format:check $(PROJECT_DIR)/cmd/kueueviz/frontend
$(PROJECT_DIR)/hack/testing/npm/verify.sh format:check $(PROJECT_DIR)/test/e2e/kueueviz
endef

define _npm_typecheck_recipe
$(PROJECT_DIR)/hack/testing/npm/verify.sh typecheck $(PROJECT_DIR)/cmd/kueueviz/frontend
endef

define _kustomize_build_verify_recipe
$(KUBECTL) kustomize config/alpha-enabled > /dev/null
$(KUBECTL) kustomize config/components/crd/alpha > /dev/null
endef

define _rbac_role_coverage_verify_recipe
YQ=$(YQ) $(PROJECT_DIR)/hack/testing/rbac/verify.sh
endef

define _kustomization_resources_verify_recipe
YQ=$(YQ) $(PROJECT_DIR)/hack/testing/kustomization/verify.sh
endef

# Validates skills against https://agentskills.io/specification
define _skills_lint_recipe
mkdir -p $(ARTIFACTS)
$(CONTAINER_ENGINE) image inspect $(SKILLSAW_IMAGE) >/dev/null 2>&1 || $(NETWORK_RETRY) -- $(CONTAINER_ENGINE) pull $(SKILLSAW_IMAGE)
$(CONTAINER_ENGINE) run --rm $(CONTAINER_USERNS_OPTS) --user "$(shell id -u):$(shell id -g)" $(CONTAINER_SECURITY_OPTS) -v $(PROJECT_DIR):/workspace$(VOLUME_FLAGS) -v $(ARTIFACTS):/out$(VOLUME_FLAGS) $(SKILLSAW_IMAGE) -q --config /workspace/cmd/experimental/skills/.skillsaw.yaml --output /out/skillsaw-summary.html
endef

# ray-project-mini-image-build pip-installs ray==RAY_VERSION, but rayproject/ray also tags
# X.Y.Z.<short-sha> release-branch builds, which Dependabot can propose and PyPI lacks.
define _ray_version_verify_recipe
@printf '%s\n' "$${RAY_VERSION}" | grep -qE '^[0-9]+\.[0-9]+\.[0-9]+$$' || { \
	printf 'ERROR: RAY_VERSION=%s from hack/testing/ray/Dockerfile must be a plain X.Y.Z ray release published on PyPI\n' "$${RAY_VERSION}" >&2; \
	exit 1; \
}
endef


# ---- verify-* wrappers (generation prereqs + shared recipe) ---------------

.PHONY: verify-artifacts
verify-artifacts: DEST_CHART_DIR="$(ARTIFACTS)"
verify-artifacts: CLI_BUILD_NPROCS = $(VERIFY_CLI_BUILD_NPROCS)
# Artifacts consume Go code and Helm manifests, but not generated site pages.
verify-artifacts: ## Build artifacts after their generated inputs are ready.
verify-artifacts: \
	verify-go-prereqs \
	verify-helm-prereqs \
	gomod-verify \
	verify-git-tag \
	clean-artifacts \
	kubectl \
	helm \
	yq
	@echo "Artifact build concurrency: platforms=$(if $(filter 1,$(VERIFY_CLI_ARTIFACTS)),$(CLI_BUILD_NPROCS),skipped), GOMAXPROCS=$${GOMAXPROCS:-default}"
	$(_helm_chart_package_recipe)
	$(_prepare_manifests_recipe)
	$(_artifacts_recipe)
	$(if $(filter 1,$(VERIFY_CLI_ARTIFACTS)),$(_cli_artifacts_recipe))

.PHONY: verify-cli-artifacts
# Build after Go generation, module verification, and Git-tag verification finish.
verify-cli-artifacts: verify-go-prereqs gomod-verify verify-git-tag ## Verify CLI builds and packaging for all configured platforms.
	$(_cli_artifacts_recipe)

.PHONY: verify-ci-lint
# Site and manifest generators do not rewrite the Go sources that lint reads.
verify-ci-lint: verify-go-prereqs gomod-verify golangci-lint ## CI-style golangci-lint (includes generation + go.mod checks)
	$(_ci_lint_recipe)

.PHONY: verify-lint-api
verify-lint-api: verify-tree-prereqs gomod-verify golangci-lint-kal ## CI-style API lint (includes generation + go.mod checks)
	$(_lint_api_recipe)

.PHONY: verify-fmt-verify
verify-fmt-verify: verify-tree-prereqs ## Verify formatting after generation
	$(_fmt_verify_recipe)

.PHONY: verify-shell-lint
verify-shell-lint: verify-tree-prereqs ## Shell lint after generation
	$(_shell_lint_recipe)

.PHONY: verify-e2e-common-test
verify-e2e-common-test: verify-tree-prereqs yq ## e2e-common shell helper tests after generation
	python3 $(PROJECT_DIR)/hack/testing/kueueviz-e2e_test.py
	$(_e2e_common_test_recipe)

.PHONY: verify-release-utils-test
verify-release-utils-test: verify-tree-prereqs ## Release utility Python unit tests after generation
	$(_release_utils_test_recipe)

.PHONY: verify-milestone-pull-test
verify-milestone-pull-test: verify-tree-prereqs ## milestone_pull shell tests after generation
	$(_milestone_pull_test_recipe)

.PHONY: verify-cherry-pick-pull-test
verify-cherry-pick-pull-test: verify-tree-prereqs ## cherry_pick_pull shell tests after generation
	$(_cherry_pick_pull_test_recipe)

.PHONY: verify-unit-test-selection
verify-unit-test-selection: ## Validate unit-test selection and sharding without compiling Go.
	bash $(PROJECT_DIR)/hack/testing/unit-test-selection_test.sh

.PHONY: verify-integration-test-selection
verify-integration-test-selection: ## Validate weighted integration sharding and duration refresh without compiling Go.
	python3 $(PROJECT_DIR)/hack/testing/integration-test-selection_test.py
	python3 $(PROJECT_DIR)/hack/testing/update-integration-test-durations_test.py

.PHONY: verify-make-failure-summary
verify-make-failure-summary: ## Validate the verify failure summary.
	bash $(PROJECT_DIR)/hack/testing/make-failure-summary_test.sh

.PHONY: verify-retry-test
verify-retry-test: ## Validate retry.sh defaults and overrides without network or waiting.
	bash $(PROJECT_DIR)/hack/testing/retry_test.sh

.PHONY: verify-commit-subjects
verify-commit-subjects: ## Fail when a commit of the pull request under test has "(#<number>)" in its subject.
	bash $(PROJECT_DIR)/hack/testing/verify-commit-subjects.sh

.PHONY: verify-commit-subjects-test
verify-commit-subjects-test: ## Validate verify-commit-subjects.sh without network.
	bash $(PROJECT_DIR)/hack/testing/verify-commit-subjects_test.sh

.PHONY: verify-kustomization-set-image-test
verify-kustomization-set-image-test: verify-tree-prereqs yq ## kustomization-set-image.sh tests after generation
	$(_kustomization_set_image_test_recipe)

.PHONY: verify-kind-k8s-main-image-build
verify-kind-k8s-main-image-build: ## Validate download retries in kind-k8s-main-image-build without network.
	bash $(PROJECT_DIR)/hack/testing/kind-k8s-main-image-build_test.sh

.PHONY: verify-generate-code
verify-generate-code: ## Validate go install retries in generate-code without network.
	bash $(PROJECT_DIR)/hack/testing/generate-code_test.sh

.PHONY: verify-merge-unit-coverage
verify-merge-unit-coverage: ## Test the unit-shard coverage merge script offline.
	bash $(PROJECT_DIR)/hack/testing/merge-unit-coverage_test.sh

.PHONY: verify-fetch-prow-merged-coverage
verify-fetch-prow-merged-coverage: ## Validate the Prow merged-coverage fetch script with stubbed GitHub and GCS data.
	bash $(PROJECT_DIR)/hack/testing/fetch-prow-merged-coverage_test.sh

.PHONY: verify-generation-order
verify-generation-order: ## Validate generation barriers and overlap without compiling Go.
	bash $(PROJECT_DIR)/hack/testing/verify-generation-order_test.sh

.PHONY: verify-ci-tools
verify-ci-tools: ## Validate tool installation without network or containers.
	python3 $(PROJECT_DIR)/hack/tools-installer/install_test.py

.PHONY: verify-image-build-test
verify-image-build-test: ## Validate image builder lifetime and platform coverage without Docker.
	python3 $(PROJECT_DIR)/hack/testing/image-build_test.py

.PHONY: verify-markdown-links
verify-markdown-links: lychee verify-docs-prereqs verify-helm-prereqs ## Check repository Markdown links and inbound anchors after generation.
	$(_markdown_links_recipe)

.PHONY: verify-issue-assignee-cap-test
verify-issue-assignee-cap-test: ## Validate issue assignee cap logic without network.
	python3 $(PROJECT_DIR)/hack/testing/issue_assignee_cap_test.py

.PHONY: verify-helm-verify
verify-helm-verify: verify-tree-prereqs helm ## Helm verification after generation
	$(_helm_verify_recipe)

.PHONY: verify-helm-unit-test
verify-helm-unit-test: verify-tree-prereqs helm yq helm-unittest-plugin ## Helm unit tests after generation
	$(_helm_unit_test_recipe)

.PHONY: verify-npm-depcheck
verify-npm-depcheck: verify-tree-prereqs prepare-release-branch ## Depcheck after generation
	$(_npm_depcheck_recipe)

.PHONY: verify-npm-lint
verify-npm-lint: verify-tree-prereqs prepare-release-branch ## ESLint checks after generation
	$(_npm_lint_recipe)

.PHONY: verify-npm-format-check
verify-npm-format-check: verify-tree-prereqs prepare-release-branch ## Prettier checks after generation
	$(_npm_format_check_recipe)

.PHONY: verify-npm-typecheck
verify-npm-typecheck: verify-tree-prereqs prepare-release-branch ## TypeScript type checks after generation
	$(_npm_typecheck_recipe)

.PHONY: verify-kustomize-build
verify-kustomize-build: verify-tree-prereqs kubectl ## Verify alpha-enabled manifests render after generation
	$(_kustomize_build_verify_recipe)

.PHONY: verify-rbac-role-coverage
verify-rbac-role-coverage: verify-tree-prereqs yq ## Verify every resource granted to the manager has editor and viewer ClusterRoles after generation
	$(_rbac_role_coverage_verify_recipe)

.PHONY: verify-kustomization-resources
verify-kustomization-resources: verify-tree-prereqs yq ## Verify manifests shipped by the Helm chart are listed in kustomizations after generation
	$(_kustomization_resources_verify_recipe)

.PHONY: verify-skills-lint
verify-skills-lint: ## Lint agent skills with skillsaw
	$(_skills_lint_recipe)

.PHONY: verify-ray-version
verify-ray-version: export RAY_VERSION := $(RAY_VERSION)
verify-ray-version: ## Verify the rayproject/ray tag is a plain X.Y.Z release
	$(_ray_version_verify_recipe)

# ---- Standalone targets (lightweight, for local use) ----------------------

.PHONY: markdown-links
markdown-links: lychee ## Check repository Markdown links and inbound anchors.
	$(_markdown_links_recipe)

.PHONY: gomod-verify
gomod-verify: ## Verify go.mod / go.sum are tidy and unchanged.
gomod-verify: verify-go-prereqs
	$(NETWORK_INSTALL_RETRY) $(GO_CMD) mod tidy
	git --no-pager diff --exit-code go.mod go.sum

.PHONY: ci-lint
ci-lint: ## Run golangci-lint across all Go modules.
ci-lint: golangci-lint
	$(_ci_lint_recipe)

.PHONY: lint-fix
lint-fix: ## Fix issues found by golangci-lint where possible.
lint-fix: GOLANGCI_LINT_FIX=--fix
lint-fix: ci-lint

# The npm fix targets run the local npm, not the container: the container
# checks cannot write their changes back to the source tree.
.PHONY: npm-lint-fix
npm-lint-fix: ## Fix ESLint findings in the KueueViz frontend and e2e tests where possible. Requires Node.js and installed npm dependencies.
	npm --prefix $(PROJECT_DIR)/cmd/kueueviz/frontend run lint:fix
	npm --prefix $(PROJECT_DIR)/test/e2e/kueueviz run lint:fix

.PHONY: npm-format
npm-format: ## Format the KueueViz frontend and e2e tests with Prettier. Requires Node.js and installed npm dependencies.
	npm --prefix $(PROJECT_DIR)/cmd/kueueviz/frontend run format
	npm --prefix $(PROJECT_DIR)/test/e2e/kueueviz run format

.PHONY: lint-api
lint-api: golangci-lint-kal ## Run API-specific linting with custom config.
	$(_lint_api_recipe)

.PHONY: lint-api-fix
lint-api-fix: GOLANGCI_LINT_FIX=--fix
lint-api-fix: lint-api ## Fix API linting issues where possible.

.PHONY: fmt-verify
fmt-verify: ## Verify Go code formatting (no changes allowed).
	$(_fmt_verify_recipe)

.PHONY: shell-lint
shell-lint: ## Run shell script linting (via shellcheck).
	$(_shell_lint_recipe)

.PHONY: e2e-common-test
e2e-common-test: yq ## Run e2e-common shell helper tests.
	$(_e2e_common_test_recipe)

.PHONY: kustomization-set-image-test
kustomization-set-image-test: yq ## Run kustomization-set-image.sh tests.
	$(_kustomization_set_image_test_recipe)

.PHONY: release-utils-test
release-utils-test: ## Run release utility Python unit tests.
	$(_release_utils_test_recipe)

.PHONY: milestone-pull-test
milestone-pull-test: ## Run milestone_pull shell tests.
	$(_milestone_pull_test_recipe)

.PHONY: cherry-pick-pull-test
cherry-pick-pull-test: ## Run cherry_pick_pull shell tests.
	$(_cherry_pick_pull_test_recipe)

.PHONY: helm-verify
helm-verify: helm helm-lint ## Validate Helm chart rendering with various configuration combinations.
	$(_helm_verify_recipe)

.PHONY: helm-unit-test
helm-unit-test: helm yq helm-unittest-plugin ## Run Helm unit tests for the kueue chart.
	$(_helm_unit_test_recipe)

.PHONY: npm-depcheck
npm-depcheck: ## Verify frontend and e2e npm dependencies.
	$(_npm_depcheck_recipe)

.PHONY: npm-lint
npm-lint: ## Run ESLint checks for the KueueViz frontend and e2e tests.
	$(_npm_lint_recipe)

.PHONY: npm-format-check
npm-format-check: ## Run Prettier checks for the KueueViz frontend and e2e tests.
	$(_npm_format_check_recipe)

.PHONY: npm-typecheck
npm-typecheck: ## Run TypeScript type checks for the KueueViz frontend.
	$(_npm_typecheck_recipe)

.PHONY: kustomize-build-verify
kustomize-build-verify: kubectl ## Validate alpha-enabled manifests render.
	$(_kustomize_build_verify_recipe)

.PHONY: rbac-role-coverage-verify
rbac-role-coverage-verify: yq ## Validate every resource granted to the manager has editor and viewer ClusterRoles.
	$(_rbac_role_coverage_verify_recipe)

.PHONY: kustomization-resources-verify
kustomization-resources-verify: yq ## Validate manifests shipped by the Helm chart are listed in kustomizations.
	$(_kustomization_resources_verify_recipe)

.PHONY: trivy-scan
trivy-scan: PLATFORMS=$(HOST_IMAGE_PLATFORM)
trivy-scan: PUSH=--load
trivy-scan: image-build ## Build the manager image and scan it for fixed vulnerabilities with Trivy.
	$(PROJECT_DIR)/hack/testing/trivy/scan.sh $(IMAGE_TAG)

.PHONY: verify-website-links
verify-website-links: ## Check for broken internal links on the public website.
	$(PROJECT_DIR)/hack/testing/linkchecker/verify.sh

.PHONY: verify-website-links-preview
verify-website-links-preview: ## Check links on a PR Netlify deploy preview.
	$(PROJECT_DIR)/hack/testing/linkchecker/verify-preview.sh

.PHONY: i18n-verify
i18n-verify: ## Verify localized docs are in sync with English. Usage: make i18n-verify [TARGET_LANG=zh-CN]
	@if [ -n "$(TARGET_LANG)" ]; then \
		if [ ! -d "$(PROJECT_DIR)/site/content/$(TARGET_LANG)/docs" ]; then \
			echo "Error: $(PROJECT_DIR)/site/content/$(TARGET_LANG)/docs does not exist"; \
			exit 1; \
		fi; \
		echo "Checking $(TARGET_LANG) docs sync status..."; \
		$(PROJECT_DIR)/site/scripts/lsync.sh "$(PROJECT_DIR)/site/content/$(TARGET_LANG)/docs/"; \
	else \
		for lang_dir in $(PROJECT_DIR)/site/content/*/; do \
			lang_code=$$(basename "$$lang_dir"); \
			if [ "$$lang_code" != "en" ] && [ -d "$$lang_dir/docs" ]; then \
				echo "Checking $$lang_code docs sync status..."; \
				$(PROJECT_DIR)/site/scripts/lsync.sh "$(PROJECT_DIR)/site/content/$$lang_code/docs/"; \
			fi; \
		done; \
	fi
