---
title: "Writing tests"
linkTitle: "Writing tests"
weight: 24
description: >
  Choose test levels and write reliable, maintainable tests for Kueue.
type: docs
---

This guide builds on [Go Test Comments](https://go.dev/wiki/TestComments),
the [Google Go Style Guide](https://google.github.io/styleguide/go/),
the [Kubernetes testing overview](https://www.kubernetes.dev/docs/guide/contributing/#testing),
and [Kubernetes E2E best practices](https://www.kubernetes.dev/blog/2023/04/12/e2e-testing-best-practices-reloaded/).
The common guidelines apply to all tests; each level's section adds its own
guidelines and examples.

## Common guidelines

- Choose the lowest test level that can prove the behavior.

- Cover relevant branches, important edge cases, and errors. Test both
  feature-gate states when the gate changes the result.

- Check that each new case fails when the code it targets is removed, and that
  it fails at the assertion meant to catch it. For a bug fix, add a case that
  fails without the fix. Make sure that the assertion doesn't already pass on
  the initial or empty state, or on wrapper defaults. For example, a Workload
  that was just created has no quota reservation yet, so check for a condition
  with its reason instead.

- Keep test bodies declarative. Write out each case's inputs and expected
  results instead of computing them with sorting, branching, or loops. Some
  duplication between cases is fine. A runner can still run each case under
  several settings, such as feature-gate combinations, as long as the expected
  results stay written out.

- Compare whole objects, ignoring the fields that don't matter for the case,
  instead of checking a boolean, a count, or a single field. Use `cmp.Diff` in
  unit tests and `gomega.BeComparableTo` in Ginkgo tests.

- Build fixture objects and their variants with the wrappers in
  `pkg/util/testing` and `pkg/util/testingjobs`, not with helper functions or
  closures. Declare objects in each test case, or clone a shared base object
  per case. Extend the wrappers if needed.
  Keep wrappers focused on constructing objects and setting fields. Avoid
  complex fallback logic or deeply nested conditionals.

- Write each test's steps and assertions in the spec or table case itself,
  even when that repeats code. This follows DAMP (Descriptive And Meaningful
  Phrases). Don't move them into a local closure, a callback, or a test-only
  helper in the same file. Shared helpers, such as `test/util/behavioral` and
  the suite cleanup helpers, are fine. So are the runner of a unit-test table
  and the function literals that Ginkgo, Gomega, `cmp`, or another API
  requires.

- Build fixtures in the state that a real cluster would have, for example with
  the owner references and labels that controllers set. Don't add a case that
  locks in behavior known to be wrong. Leave that input out of the case
  instead.

- Write integration and E2E tests with Ginkgo/Gomega and the shared suite
  setup. Keep independent scenarios in separate `ginkgo.It` blocks; the
  table-driven style applies only to unit tests.
  Webhook and CRD validation tests are the exception: they need an API server
  to run the webhooks and the validation markers, but each case only checks
  whether one create or update is accepted, so you can use
  `ginkgo.DescribeTable` for them.

- When a new or changed integration or E2E test depends on the timing or order
  of asynchronous events, run it locally in a loop, for example 50 times, and
  state the result in the PR description. See
  [Flaky integration/e2e tests]({{< relref "/community/contribution_guidelines/testing.md#flaky-integratione2e-tests" >}}).

## Unit tests

Use unit tests for decisions or helpers with controlled inputs and dependencies.

### Guidelines

- Prefer testing complete operations, such as `Reconcile` or a scheduling cycle,
  or established logic layers. Test all exported functions, but avoid testing
  unexported helpers directly.

- Don't repeat cases that test the details of a function that the code under
  test calls. Those cases belong in that function's own tests, and one case at
  the caller is enough.

- Use Go's `testing` package, with plain Go checks and `cmp` for structured
  comparisons, instead of assertion libraries.

- Extend a suitable map-based table and reuse its runner, assertions, and
  cleanup. If the runner lacks a setting that a case needs, add it rather than
  writing a separate setup. Start a separate table only when the setup differs
  or the runner would need many case-specific branches.

- Check the error details that matter, for example, the error type
  or its structure. Avoid asserting on error/no error by a boolean assert.
  Compare errors with `errors.Is`/`errors.As` or `cmpopts.EquateErrors()`, not
  by the text of `err.Error()`. See [Unit Test Assertions]({{< relref "/community/contribution_guidelines/coding_guidelines.md#unit-test-assertions" >}}).

- Use the existing fake clocks for deadlines, and hooks or channels to
  coordinate concurrent operations. Avoid fixed sleeps and repeated attempts to
  win a timing race.

### Examples

- [TAS placement tests][unit-tas] give the assignment code a fixed topology,
  resource usage, and Pod requests, and check whether placement succeeds, needs
  preemption, or cannot fit.

- [Preemption candidate tests][unit-preemption] take admitted Workloads and a
  preemption policy, and check which Workloads are selected for preemption.

- [Workload name tests][unit-names] check the Workload name generated from a
  job's name and identity, including how long names are shortened.

## Integration tests

Use integration tests for Kueue components working together, or for behavior
that needs a real API server (envtest).

### Guidelines

- Let event handlers trigger the work. Avoid explicitly calling `Reconcile` or
  otherwise triggering the code under test.

- Use an `Eventually` block to retry on transient errors, such as update
  conflicts, and fail on any other error.

- Before the next step, wait until Kueue has observed the previous change,
  instead of relying on timing. A successful API write doesn't mean that
  Kueue's cache or controllers have seen it. Wait on a signal, such as a
  condition, a metric, or a `*AndWaitForActive` helper. For example, after
  `behavioral.ExpectWorkloadsToBeAdmitted`, also wait for
  `behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric` before you update a
  Node, since Kueue updates that metric when it adds an admitted Workload to
  its cache.
  The metric counts admitted Workloads per ClusterQueue.
  When the next step depends on one specific Workload, check for its key in
  `schedulerCache.Snapshot(ctx)`, as the TAS suite does.
  Wait the same way before a `Consistently` block or a single check of an
  outcome.

- Use `Consistently` when a result should stay unchanged over time. Prefer
  a single assertion (for example, on a counter metric) when checking the
  outcome of an operation.

- Clean up resources explicitly, reusing the suite's cleanup helpers, so that
  the same test can be rerun in a loop. Register cleanup with
  `ginkgo.DeferCleanup` right after the create, or in `AfterEach`, as the file
  already does, rather than with a Go `defer`. Cleanup at the end of the spec
  doesn't run when the spec fails midway.

### Examples

- A [preemption and admission test][integration-preemption] checks victim
  selection, eviction requests, and admission of the waiting Workload after
  quota is freed. It simulates eviction completion through the API.

- A [TAS node hot swap test][integration-hot-swap] marks a Node as `NotReady`
  and starts deleting its Pod through the API. It then checks that Kueue detects
  the failure and replaces the unhealthy node in the Workload's topology
  assignment.

- A [CEL validation test][cel-rules-verification] checks that the API server
  allows changing Topology levels only when hostname stays the lowest level.

## E2E tests

Use E2E tests when behavior needs real components beyond envtest, such as
kubelets, kube-scheduler, or job controllers.

### Guidelines

- Check compatibility with real cluster components. These tests catch
  regressions when Kubernetes or an operator changes its behavior, for example,
  by creating an extra Job.

- Add E2E tests only when necessary: they use a lot of CI resources and are the
  hardest to debug when they fail or flake.

- Put tests that change shared Kueue configuration in a sequential suite,
  because such changes can disrupt unrelated tests.

### Examples

- A [FailureRecoveryPolicy test][e2e-failure] stops a real kubelet and checks
  foreground deletion, which also relies on `kube-controller-manager`.

- A [Kubernetes Job test][e2e-job] checks that a Job is admitted and finishes
  with the Job controller in `kube-controller-manager` and real kubelets.

- Tests with custom controllers, such as [KubeRay][e2e-rayjob],
  [JobSet][e2e-jobset], or LeaderWorkerSet, run the real operator. For example,
  an admitted RayJob must run to completion with the KubeRay operator. Where
  relevant, they also cover objects the operator creates, such as KubeRay's
  [Redis cleanup Job][e2e-ray-cleanup].

[unit-tas]: https://github.com/kubernetes-sigs/kueue/blob/f1e8ace456bfcc656abf6aa33341c1b3aa99ff2a/pkg/scheduler/flavorassigner/flavorassigner_test.go#L7865-L8212
[unit-preemption]: https://github.com/kubernetes-sigs/kueue/blob/f1e8ace456bfcc656abf6aa33341c1b3aa99ff2a/pkg/scheduler/preemption/config/evaluator_test.go#L780-L980
[unit-names]: https://github.com/kubernetes-sigs/kueue/blob/f1e8ace456bfcc656abf6aa33341c1b3aa99ff2a/pkg/controller/jobframework/workload_names_test.go#L32-L138
[integration-preemption]: https://github.com/kubernetes-sigs/kueue/blob/f1e8ace456bfcc656abf6aa33341c1b3aa99ff2a/test/integration/singlecluster/scheduler/preemption_test.go#L258-L304
[integration-hot-swap]: https://github.com/kubernetes-sigs/kueue/blob/f1e8ace456bfcc656abf6aa33341c1b3aa99ff2a/test/integration/singlecluster/tas/tas_test.go#L2650-L2731
[cel-rules-verification]: https://github.com/kubernetes-sigs/kueue/blob/f1e8ace456bfcc656abf6aa33341c1b3aa99ff2a/test/integration/singlecluster/tas/tas_test.go#L670-L700
[e2e-failure]: https://github.com/kubernetes-sigs/kueue/blob/f1e8ace456bfcc656abf6aa33341c1b3aa99ff2a/test/e2e/sequential/baseline/failure_recovery_policy_test.go#L151-L189
[e2e-rayjob]: https://github.com/kubernetes-sigs/kueue/blob/f1e8ace456bfcc656abf6aa33341c1b3aa99ff2a/test/e2e/singlecluster/extended/kuberay_test.go#L144-L223
[e2e-ray-cleanup]: https://github.com/kubernetes-sigs/kueue/blob/f1e8ace456bfcc656abf6aa33341c1b3aa99ff2a/test/e2e/singlecluster/extended/kuberay_test.go#L888-L997
[e2e-jobset]: https://github.com/kubernetes-sigs/kueue/blob/f1e8ace456bfcc656abf6aa33341c1b3aa99ff2a/test/e2e/singlecluster/extended/jobset_test.go#L75-L101
[e2e-job]: https://github.com/kubernetes-sigs/kueue/blob/f1e8ace456bfcc656abf6aa33341c1b3aa99ff2a/test/e2e/singlecluster/baseline/job_test.go#L214-L229
