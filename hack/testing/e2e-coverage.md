# Manager e2e coverage

This implements opt-in manager instrumentation, per-run collection, and a
separate e2e layer in the existing Prow coverage merger for
[issue 18430](https://github.com/kubernetes-sigs/kueue/issues/18430).

## Build and run

Set the option on the invocation that builds the image **and** runs the suite:

```shell
E2E_COVERAGE=true make kind-image-build test-e2e-baseline
E2E_COVERAGE=true make kind-image-build test-multikueue-e2e-baseline
```

The default is `false`. The Docker build forwards the option to `make build`,
which uses `-cover -covermode=atomic -coverpkg=sigs.k8s.io/kueue/...`.
Only the manager is instrumented; the kueueviz backend is a separate module.
The regular and Helm single-cluster and MultiKueue runners share collection.
Coverage requires `E2E_MODE=ci`, since teardown stops the manager; it is rejected
in `dev` mode before creating or modifying a cluster.

## Collection design

1. Prepare `/var/lib/kueue-e2e-coverage` on every kind node. The test-only
   directory is writable by the distroless nonroot manager. No container shell,
   privileged manager, or change to release manifests is needed.
2. Patch the test Deployment with `GOCOVERDIR`, a hostPath volume mounted with
   a pod UID `subPathExpr`, and a 60-second termination grace period. Kubelet
   creates each subdirectory with the prepared parent's writable permissions.
   Wait for the patched rollout before starting tests. Each pod has a separate
   directory, retaining counters across container restarts and pod replacements.
3. Collect diagnostic logs, then scale the manager Deployment to zero and wait
   up to 120 seconds for an empty manager pod selector and for every matching
   ReplicaSet to observe zero replicas. Recheck the selector during scale-down,
   including pods created after the first list. The manager handles SIGTERM and
   returns from `main`, allowing Go to flush counters. Require counters and
   metadata in each pod's directory, and at least one counter file per process
   implied by observed manager restart counts. Another replica's data cannot
   conceal a manager killed before flushing.
4. Copy each node's data with `docker cp` before deleting the cluster. MultiKueue
   collects the management cluster and both worker clusters into separate
   directories. All three are attempted even when one fails. API or shutdown
   errors still attempt every node copy, but prevent profile publication.
5. Merge process counters using `go tool covdata textfmt`, apply the existing
   `UNIT_COVERAGE_EXCLUDE` expression, and publish `filtered.cov`,
   `filtered.html` (best effort), and `junit_coverage.xml` under `ARTIFACTS`.
   JUnit case names start with `E2E `, including `E2E OVERALL`.

Raw data is retained under a fresh `ARTIFACTS/e2e-coverage.XXXXXX` directory.
Each cluster must contribute counters. A shutdown, copy, conversion, or reporter
failure fails an otherwise successful suite and still attempts to delete all clusters.
An existing suite failure keeps its original exit status. Missing, empty, or
non-atomic profiles are errors; previous runs cannot supply stale coverage.
Cluster deletion errors are warnings and do not change the suite's exit status,
regardless of whether coverage is enabled.
Coverage flushed before an unexpected manager crash remains useful, but this
does not recover counters from a process killed before it could flush them.

## Prow aggregation and rollout

The existing coverage jobs can opt into an additional layer by setting
`E2E_COVERAGE_JOBS` to the complete, space-separated list of instrumented
presubmits. `make test-unit-coverage-merge` then runs the same merger a second
time for e2e. It leaves unit artifacts at the root and writes the e2e artifacts
under `ARTIFACTS/e2e/`, including a separate `coverage-sources.json`.
`make test-e2e-coverage-merge` runs just that second layer.

The e2e merger requires `E2E_COVERAGE=true` in every selected build's recorded
Prow pod environment. It uses the existing exact-ref matching for presubmits
and tested-tree matching for main postsubmits. It rejects failed or
uninstrumented builds, duplicate job names, missing profiles, and profiles from
different refs. A job that never ran on those refs is recorded as skipped;
the diagnostic lists the jobs to trigger together on one base.

CI activation belongs in `kubernetes/test-infra`, after this tooling lands:

- Start with one Kubernetes version of the baseline, all extended shards for
  that version, and the MultiKueue baseline. For example, the current baseline
  names are `pull-kueue-test-e2e-baseline-main-1-36` and
  `pull-kueue-test-e2e-multikueue-baseline-main`. These are proposed candidates,
  not jobs enabled by this change.
- Set `E2E_COVERAGE=true` in those jobs' pod environments so their image builds,
  test runs, and recorded Prow metadata agree.
- Set the same `E2E_COVERAGE_JOBS` list on the coverage presubmit and postsubmit.
  Keep the producer and aggregator skip filters aligned. Allow the aggregator
  enough time for the slowest selected suite; tune `WAIT_SECONDS` if necessary.
- Compare matched instrumented and normal runs for build time, suite time, peak
  memory, and artifact size before expanding coverage to more jobs. No overhead
  claim is made without those measurements.

Periodic collection also works, but cross-job aggregation currently supports
presubmit/postsubmit refs, just like the unit merger. Independently resolved
periodic `main` SHAs must not be combined as if they tested the same commit.
The Codecov `e2e` upload is tracked separately by
[issue 18933](https://github.com/kubernetes-sigs/kueue/issues/18933).
This change does not require a Kubernetes API change or feature gate.

## Validation

```shell
make verify-e2e-coverage verify-merge-unit-coverage verify-image-build-test
make verify
```

The first target tests collection, cleanup failures, default behavior, and a
real instrumented Go process that handles SIGTERM. It merges counters from
two separate runs and verifies both branches were exercised. These checks run
in `verify-checks`, selected by the existing verify presubmit. Cluster testing
must additionally exercise the opt-in commands above, including Helm and
MultiKueue, before broad CI activation.
