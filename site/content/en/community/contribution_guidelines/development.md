---
title: "Development"
linkTitle: "Development"
weight: 20
description: >
  Setting up a local development environment for Kueue
type: docs
---

## Prerequisites

- Go (version declared in `go.mod`)
- Docker (required for shell-lint, npm-depcheck, npm-lint, npm-format-check and npm-typecheck)
- Node.js (only for npm-lint-fix and npm-format)
- `kubectl`
- GNU sed (macOS: `brew install gnu-sed`)
- Python 3.9 or later (tool installation and installer tests)

## Building presubmit images

Run `make image-presubmit` to build the manager for all configured `PLATFORMS`
and load host-platform importer, KueueViz backend/frontend, populator, and
priority-booster images. The target uses one temporary BuildKit builder so Go
compilation caches are shared across the builds, and removes the builder and
its cache when the command finishes or a build fails. Existing image targets
remain available for building individual images. Run `make verify-image-build-test`
to check builder cleanup and platform selection without Docker.

## Running lint

Run Go linting across all modules:
```shell
make ci-lint
```

Run API-specific linting:
```shell
make lint-api
```

Verify Go code formatting (read-only, no auto-fix):
```shell
make fmt-verify
```

Run shell script linting (requires Docker):
```shell
make shell-lint
```

Validate Helm chart rendering:
```shell
make helm-verify
```

Run Helm unit tests:
```shell
make helm-unit-test
```

Verify frontend npm dependencies (requires Docker):
```shell
make npm-depcheck
```

Run ESLint on the KueueViz frontend and e2e tests (requires Docker):
```shell
make npm-lint
```

Check Prettier formatting of the KueueViz frontend and e2e tests (requires Docker):
```shell
make npm-format-check
```

Type-check the KueueViz frontend with TypeScript (requires Docker):
```shell
make npm-typecheck
```

## Fixing lint

Auto-fix Go lint issues where possible:
```shell
make lint-fix
```

Auto-fix API lint issues:
```shell
make lint-api-fix
```

Auto-format Go code:
```shell
make fmt
```

Auto-fix ESLint issues and format the KueueViz frontend and e2e tests with
Prettier. These targets run the local npm, so run `npm install` in
`cmd/kueueviz/frontend` and `test/e2e/kueueviz` first:
```shell
make npm-lint-fix
make npm-format
```

## Running verify

`make verify` is the single command that CI enforces. It regenerates all checked-in artifacts, runs all linters and checks, then asserts the repo is clean.

```shell
make verify
```

Run individual phases:
```shell
# Phase 1 only: regenerate all checked-in artifacts
make verify-tree-prereqs

# Phase 2 only: run all checks (linters, formatting, Helm, etc.)
make verify-checks
```

Common individual checks:
```shell
make ci-lint           # golangci-lint across all modules
make fmt-verify        # Go formatting check
make helm-verify       # Helm chart rendering
make helm-unit-test    # Helm unit tests
make shell-lint        # shellcheck (requires Docker)
make npm-depcheck      # frontend dependency check (requires Docker)
make npm-lint          # frontend and e2e ESLint (requires Docker)
make npm-format-check  # frontend and e2e Prettier check (requires Docker)
make npm-typecheck     # frontend TypeScript type check (requires Docker)
make gomod-verify      # go.mod / go.sum tidy check
```

Tool versions come from `hack/tools/go.mod`. The installer downloads and verifies
pinned upstream binaries for golangci-lint, gotestsum, kind, yq, mdtoc, and
helm-docs, then reuses them until the version or host platform changes.
Unavailable releases or host binaries fall back to cached source builds;
checksum mismatches fail installation. Controller-gen and other source tools
are rebuilt when their version or Go build settings change. The custom API
linter also tracks its configuration and base linter.

Release metadata is declared in `hack/tools-installer/data.json`. Run
`make verify-ci-tools` to check installation, reuse, and failure handling offline.
Console output includes installation summaries; detailed per-tool logs are
overwritten on each invocation in `INSTALL_LOG_DIR` (default:
`.cache/tool-installation`). Prow collects these logs as job artifacts, separately
from generated release files.

Limit parallelism if needed:
```shell
VERIFY_NPROCS=4 make verify
```

{{% alert title="Note" color="primary" %}}
`make verify` requires Docker for the `shell-lint`, `npm-depcheck`, `npm-lint`, `npm-format-check` and `npm-typecheck` steps.
If Docker is unavailable, run `make verify-checks` and skip those five targets, or run `make ci-lint fmt-verify helm-verify gomod-verify` as a lighter substitute.
{{% /alert %}}

## Running tests

For running unit, integration, and E2E tests, see the [Running and debugging tests](../testing) guide.

## Running test coverage

`make test` automatically collects coverage and writes the report to `artifacts/cover.out`. To view it:

```shell
# Open an HTML report in a browser
go tool cover -html=artifacts/cover.out

# Print a per-function summary
go tool cover -func=artifacts/cover.out
```

`make test` also writes `artifacts/filtered.cov`, the same profile without generated, client-go, mock, and kueuectl test helper code, and `artifacts/filtered.html`, an HTML report of that profile.

### Coverage on pull requests

Prow runs the unit tests in shards, as the `pull-kueue-test-unit-shard-*` jobs. Each job shows the coverage reached by the tests in its own shard. Each shard's percentage counts only that shard's tests against all packages, so it is a lower bound rather than the project's overall coverage. To view it, open the job's **Details** link from the pull request status checks and scroll to the coverage section of the job page. The coverage of the shards is not merged.
