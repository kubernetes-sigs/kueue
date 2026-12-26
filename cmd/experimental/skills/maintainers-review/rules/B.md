# B. Simplicity and reuse

### MR-B1 [simple] Reuse before you write

Follow [reinvented-helpers][reinvented-helpers] and [duplicated-logic][duplicated-logic].
Search `pkg/util`, the test wrappers, `test/util/behavioral` and the sibling integrations.
In addition, when two components must reach the same answer (a webhook and a controller,
core Kueue and MultiKueue), put the check in one function in `pkg/workload` or `pkg/util`
and call it from both: a drift between the copies is a correctness bug, not a style issue.

### MR-B2 [simple] Every guard, variable and parameter earns its place

Follow [unnecessary-guard-conditions][unnecessary-guards] and
[pointless-intermediate-variables][pointless-vars]. In addition, delete parameters that
always get the same value and empty implementations of optional interfaces. Rely on
Kueue's own API validation for its invariants; read external APIs (KubeRay, TrainJob)
defensively, and keep a guard that protects quota accounting from a future caller. Derive
values from existing state rather than storing a second copy. Pass a new optional
dependency as a functional option (`...Option`).

### MR-B3 [simple] Keep control flow flat and named

Use guard clauses and early `return`/`continue`, and test the positive case first. Move
compound conditions and non-trivial blocks (loop bodies, lock sections) into small
named functions in the same file, in place of anonymous functions (local closures)
that hold logic. In tests, chain wrapper methods or `Clone()` in place of closures.

### MR-B4 Fix the same bug in sibling places, or track it

When you change one integration, controller or test, check its siblings (the other Job
integrations, MultiKueue adapters, controllers). If a sibling has the same bug, fix it in
this PR, or open a follow-up issue and link it in the PR. If a sibling differs on purpose,
say why in the PR. A wider PR breaks MR-A1, MR-A2 and MR-A5, so decide which way before
you push. When a reviewer flags one line, fix every occurrence of that pattern in the
lines your PR changes.

### MR-B5 [simple] Named constants and typed keys

Replace magic numbers and string literals with named constants, existing API constants
(`corev1.ResourceCPU`) or the object's own field (`lq.Name`). Key workload state by
`workload.Reference`, use `sets.Set[T]` for membership, and give other keys and reasons
a dedicated type.

### MR-B6 Put code where it belongs

Put feature-specific code in its own file (`tas_spreading.go`) or type with its own
lock, in place of new loose fields on big structs. Keep generic code generic: put
integration-specific behaviour in the integration's package. When generic code needs it,
extend an existing `jobframework` hook (`PodsReady`, `Skip`, …) first, and add an
optional `JobWith…` interface only when none fits; an integration-specific `if` in the
generic reconciler is the last resort. A new required method on `GenericJob` or
`ComposableJob` breaks out-of-tree integrations.

### MR-B7 Start simple, and back performance claims with numbers

Choose the simpler code until a profile or perf test shows a bottleneck. In the
scheduler, caches and reconcilers, keep per-workload work cheap: no full scans or
allocations per call. Put before/after numbers in the PR for performance work.

[reinvented-helpers]: ../../reviewer/code-style/reinvented-helpers/SKILL.md
[duplicated-logic]: ../../reviewer/architectural-decisions/duplicated-logic/SKILL.md
[unnecessary-guards]: ../../reviewer/buggy-behavior/unnecessary-guard-conditions/SKILL.md
[pointless-vars]: ../../reviewer/architectural-decisions/pointless-intermediate-variables/SKILL.md
