# H. Tests

MR-H3 and MR-H7 have no entry here: the skill and the guideline that the checklist
links cover them.

### MR-H1 Prove that every new test and branch can fail

Break the code each new test covers (revert the fix, or delete a line it exercises) and
check that the new test goes red, not only some older one. For a gate-off test that keeps the old behaviour, force the new
gate check to its enabled value (for example `features.Enabled(features.X)` → `true`).
Say in the PR which assert fails without the change. Cover every new non-error path: the
coverage report shows that a branch runs, and breaking it shows that an assert checks its
effect.

### MR-H2 Test at the cheapest level, through the entry point, in a realistic setup

Pick the level and the entry point as [Writing tests][wt] says: the lowest level that
proves the behaviour, through `Reconcile`, predicates, `schedule()` or `Validate()`, not
inner helpers. In addition, let the controller under test set state, build inputs in
their production shape, and inject errors with [interceptors][cg-mocking] in place of
hand-written stubs.

### MR-H4 [simple] Keep the table shape standard and lean

Follow [map-table-tests][map-table-tests] and [cmp-diff-assertions][cmp-diff]. In
addition, put setup fields first and `want*` literals last, set gates with a per-case
`featureGates` map, and drop fields that are the same in every row.

### MR-H5 [simple] Compare errors by identity

Compare errors as [Unit Test Assertions][cg-unit-asserts] says. The section and
[cmp-diff-assertions][cmp-diff] do not cover Kubernetes API errors: `EquateErrors` matches a Kubernetes API error (`*StatusError`) only by pointer, so build
the expected error (`apierrors.NewNotFound(...)`) and compare it with plain `cmp.Diff`.
Do this also where older tests in the file compare `err.Error()` strings. Prefer a
specific expected error; `cmpopts.AnyError` fits only where which error it is
doesn't matter.

### MR-H6 [simple] Explicit, minimal test objects

Follow [test-fixture-wrappers][fixture-wrappers] and [inline-test-steps][inline-steps].
In addition, set only the fields the case exercises, with values that tell the feature apart (not equal values that hide
the branch under test).

### MR-H8 [simple] Ginkgo steps, timeouts and cleanup

Follow [Integration/E2E Test Lifecycle][cg-lifecycle], and use the smallest
`behavioral` timeout constant that works. Make cleanup run even when a spec fails: `behavioral.DeleteNamespace`
in `AfterEach` removes namespaced objects, and each object outside the test namespace
gets a `ginkgo.DeferCleanup` right after its create, or a delete in `AfterEach`. Never
use Go `defer` or cleanup steps at the end of an `It`.

### MR-H9 [simple] Debuggable assertions

Assert as [Integration Test Assertions][cg-gomega] shows, with `g.Expect` and the
`pkg/util/testing` matchers. `ginkgolinter` already rejects `Expect(a == b).To(BeTrue())`
and `Expect(len(x))`. In addition, don't wrap a check in a helper that returns a `bool`
and then assert `BeTrue()`: use a matcher that prints the actual value. Wrap mutating calls
in `Eventually`, reuse the `behavioral` helpers, and start shared
assertion helpers with `ginkgo.GinkgoHelper()`.

### MR-H10 Test both gate states, and scope test state

Keep cases for gate on and gate off while the gate exists, and name the case after the
state. Set a gate only in the cases that need it (`SetFeatureGateDuringTest`), and leave
default-on gates alone. Use a fake clock and `t.Setenv`, and create per-case state inside
`t.Run`.

### MR-H11 Show new tests are stable, and fix flakes at the root

When the PR fixes a flake, or adds or changes an integration or e2e test that depends
on timing or ordering, run that test in a loop about 50 times, as [Writing tests][wt]
says, and post the result. Other tests need no repeated runs. For a flake, follow
[kueue-flake-debugger][flake-debugger], find the root cause in the logs, and fix it
there: in the test when the test is wrong, in production code when the logs show a real race. Change a
timeout only when the logs show latency outside
Kueue's control (say so). Make ordering deterministic with priorities or steps.

### MR-H12 CI and release scripts run in `make verify`, have tests, and fail loudly

Put a new consistency check in `make verify` (the Prow presubmit) in place of a new
GitHub Actions job, give a `hack/` script a `verify-*-test` target, and never report
success for a failed or partial result: no `|| true` that hides errors, no success
message for dropped input, and bounded network calls.

[cg-gomega]: ../../../../../site/content/en/community/contribution_guidelines/coding_guidelines.md#integration-test-assertions-gomega
[cg-lifecycle]: ../../../../../site/content/en/community/contribution_guidelines/coding_guidelines.md#integratione2e-test-lifecycle
[cg-mocking]: ../../../../../site/content/en/community/contribution_guidelines/coding_guidelines.md#mocking-and-error-injection
[cg-unit-asserts]: ../../../../../site/content/en/community/contribution_guidelines/coding_guidelines.md#unit-test-assertions
[wt]: ../../../../../site/content/en/community/contribution_guidelines/writing_tests.md
[map-table-tests]: ../../reviewer/map-table-tests/SKILL.md
[cmp-diff]: ../../reviewer/cmp-diff-assertions/SKILL.md
[fixture-wrappers]: ../../reviewer/test-fixture-wrappers/SKILL.md
[inline-steps]: ../../reviewer/inline-test-steps/SKILL.md
[flake-debugger]: ../../kueue-flake-debugger/SKILL.md
