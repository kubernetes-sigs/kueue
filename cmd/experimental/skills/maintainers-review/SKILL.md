---
name: maintainers-review
description: Write and self-review Kueue changes against the review bar of Kueue maintainers, distilled from their real review comments. Use before pushing or opening a PR, when addressing review comments, or when asked to review a PR "like a maintainer".
license: Apache-2.0
metadata:
  copyright: The Kubernetes Authors
---

# Skill: Maintainers Review

The checklist below holds the requests that Kueue maintainers repeat most often in PR
reviews. Apply it to your diff before you push, so the reviewer can spend their time on
design. Each rule is in [rules/](rules/), one file per section. Where another skill or
guideline already says a rule, the checklist links it in place of a copy.
[precedents.md](precedents.md) is for people: it links the review comments behind each
rule. You don't need it to apply a rule.

## How to use

- **Designing a feature or changing core logic** (scheduler, cache, controllers, KEPs).
  Start with section K, the invariants behind most blocking design feedback.
- **Before pushing.** Check only the sections that the changed paths select:

  | Changed paths | Sections |
  |---|---|
  | Every diff | A, I |
  | Go code (`apis/`, `pkg/`, `cmd/`, `test/`) | B, C, D, E, H |
  | `pkg/controller/`, `pkg/scheduler/`, `pkg/cache/`, `pkg/workload/`, `pkg/webhooks/`, `pkg/dra/`, `pkg/workloadslicing/` | F, K |
  | `apis/`, `pkg/features/`, `pkg/config/`, `pkg/webhooks/`, `cmd/kueuectl/`, and any change to validation or a feature gate check | G |
  | `site/`, `config/components/`, `charts/` | D |
  | `keps/` | J, and K when the KEP changes the design |
  | `hack/`, `Makefile`, `.github/`, `go.mod` | `MR-H12`, `MR-I9` |

  Fix `[simple]` items directly. For the other rules, change the code or explain your
  choice in the PR description.
- **When a checklist line is not enough.** Open only the file for that section (for
  example [rules/K.md](rules/K.md)) and read only the rule's entry. Search for its heading,
  for example `### MR-K4`.
- **Reviewing a PR.** Report a violation with its rule ID (for example `MR-H4`) and the file
  and line, only where the diff breaks the rule. Cite the rule and its precedent in place of
  claiming that a named maintainer would object. Don't read all of
  [precedents.md](precedents.md): search it for the rule's heading, for example `### MR-H4`.
- **Checks.** Run [kueue-go-lint](../kueue-go-lint/SKILL.md) and
  [kueue-verify](../kueue-verify/SKILL.md). The checklist leaves out what they already
  check.

## Where the rules come from

The rules come from the public review comments of current Kueue maintainers (2022 to
2026). Each comment was read with its diff and thread. A rule is here when maintainers
ask for it in two or more PRs, or when it states an explicit project policy.
[precedents.md](precedents.md) links the comments that each rule comes from.

## Add or change a rule

- Add a rule when maintainers ask for the same change in two or more PRs, or when a
  maintainer states it as project policy. Give it the next ID in its section, a line in
  the checklist, an entry in `rules/<section>.md`, and one to three links to the exact
  comments in [precedents.md](precedents.md), with the quotes copied from them.
- If another skill or a guideline in `site/content/en/community/contribution_guidelines/`
  already says it, link it in place of the text, and keep only what it doesn't say. If a
  linter checks it, leave it out.
- If a rule no longer matches `main` or the guidelines, change it or remove it.

## Checklist

### A. Diff and scope

- [ ] `MR-A1` [simple] Change only the lines the fix needs; move code unchanged.
- [ ] `MR-A2` Send side fixes and refactors as separate PRs; land prep PRs first.
- [ ] `MR-A3` [simple] Add code with its first user; export only what other packages use.
- [ ] `MR-A4` Take API changes and new mechanisms through a KEP first.
- [ ] `MR-A5` Change only the case the issue names; keep every other case as on `main`, unless the change is declared with a release note (and gated when `MR-G1` asks).

### B. Simplicity and reuse

- [ ] `MR-B1` [simple] Reuse existing helpers; two components that decide the same thing call one function.
- [ ] `MR-B2` [simple] Delete guards, variables and parameters that change nothing; derive state.
- [ ] `MR-B3` [simple] Use early returns and named functions, not anonymous functions, for logic.
- [ ] `MR-B4` Same bug in a sibling integration: fix it in this PR, or open a follow-up issue and link it in the PR.
- [ ] `MR-B5` [simple] Use named constants, `workload.Reference`, `sets.Set` and typed keys.
- [ ] `MR-B6` Put feature code in its own file or type; extend `jobframework` hooks before new interfaces.
- [ ] `MR-B7` Write the simpler code first; back performance claims with numbers.

### C. Naming and Go style

- [ ] `MR-C1` [simple] Give names that match the behaviour; rename when it changes.
- [ ] `MR-C2` [simple] Follow local naming: getters without `Get`, setters without `Set`.
- [ ] `MR-C3` Use existing Kueue terms and PascalCase kinds; spell names out for users.
- [ ] `MR-C4` [simple] Use `len()`, `ptr.Deref`, `cmp.Or` and the established import aliases.

### D. Comments and docs

- [ ] `MR-D1` [simple] Write comments that explain why; delete ones that restate code. See [comments](../reviewer/comments/SKILL.md).
- [ ] `MR-D2` [simple] Update comments, `By` texts and docs that the change made stale.
- [ ] `MR-D3` [simple] Mark temporary code with a tracking issue and its removal condition.
- [ ] `MR-D4` Document new fields, enums and exported symbols with user-facing semantics.
- [ ] `MR-D5` [simple] Update the site docs in the same PR; extend existing pages.
- [ ] `MR-D6` [simple] Mirror mechanical fixes into zh-CN; leave new prose to its owners.
- [ ] `MR-D7` [simple] Edit the source of generated manifests (Go types, `processing-plan.yaml`), then regenerate; Helm-only options go in `values.yaml`.

### E. Logging, errors, events

- [ ] `MR-E1` [simple] Pick log verbosity from the Logging Policy table. See [wrong-log-verbosity](../reviewer/code-style/wrong-log-verbosity/SKILL.md).
- [ ] `MR-E2` [simple] Use the propagated logger and `ctx`, with structured key/values.
- [ ] `MR-E3` Return or log every error once; wrap it with `%w` and context.
- [ ] `MR-E4` Panic only on internal contract breaks; validate user input.
- [ ] `MR-E5` [simple] Emit events, conditions and state metrics only on change; name the cause, truncate user text.

### F. Controllers and API calls

- [ ] `MR-F1` Patch only on change, one request per object part unless order matters, and select with indexes.
- [ ] `MR-F2` Clean up in-memory state on every delete or finish path; deep-copy shared objects only to change them.
- [ ] `MR-F3` Handle `Create` after restarts and know the leader-election behaviour.
- [ ] `MR-F4` Keep event handlers to filtering; retry by returning errors from `Reconcile`.
- [ ] `MR-F5` Keep webhooks free of API calls, and check UPDATE as well as CREATE.
- [ ] `MR-F6` Handle pod groups (`ComposableJob`) in `jobframework` changes that reach them.
- [ ] `MR-F7` Keep queue-manager and cache locks short; never drop the only trigger of a reconcile.

### G. Feature gates, API, upgrades

- [ ] `MR-G1` Gate new Alpha logic and changes to existing objects; check the gate first. See [feature-gated-code](../reviewer/feature-gated-code/SKILL.md).
- [ ] `MR-G2` [simple] Alpha off, Beta on; one versioned gate line named by scope.
- [ ] `MR-G3` Add the smallest API a user story needs; one mechanism per user story.
- [ ] `MR-G4` Follow Kubernetes API conventions; one representation per Workload state.
- [ ] `MR-G5` Validate strictly; rejecting what worked before needs a restoring gate (CRDs: in the webhook; configuration: in startup validation) and ACTION REQUIRED.
- [ ] `MR-G6` Keep users working across upgrades, downgrades and gate-off, by stage.
- [ ] `MR-G7` Plan each feature gate's exit: GA, an API or config field, or removal.
- [ ] `MR-G8` Per-workload overrides only tighten what the admin configured.
- [ ] `MR-G9` Use only Kubernetes APIs every supported Kubernetes version has.
- [ ] `MR-G10` [simple] Make kueuectl behave like kubectl.

### H. Tests

- [ ] `MR-H1` Show that each new test and branch fails without the change (gate-off: with the gate check forced on).
- [ ] `MR-H2` Test at the cheapest level, through the entry point, in a realistic setup.
- [ ] `MR-H3` [simple] Add rows to the existing table test; keep existing cases unchanged. See [table-driven-tests](../reviewer/table-driven-tests/SKILL.md).
- [ ] `MR-H4` [simple] Use map tables, `want*` literals last, `featureGates` and `cmp.Diff`.
- [ ] `MR-H5` [simple] Compare errors by identity, Kubernetes API errors by value.
- [ ] `MR-H6` [simple] Build minimal objects inline with the testing wrappers, not test-only helpers; use telling values.
- [ ] `MR-H7` [simple] Write one `ginkgo.It` per scenario; `DescribeTable` only for validation tests. See [Writing tests](../../../../site/content/en/community/contribution_guidelines/writing_tests.md#common-guidelines).
- [ ] `MR-H8` [simple] Use `ginkgo.By` steps, `behavioral` timeouts and cleanup that runs on failure.
- [ ] `MR-H9` [simple] Assert with `g.Expect` and matchers that print the value, not a `bool` helper with `BeTrue()`.
- [ ] `MR-H10` Test both gate states; set gates per case; use a fake clock.
- [ ] `MR-H11` Loop-run flake fixes and timing-dependent tests; fix flakes at the root cause, in the test or in production code.
- [ ] `MR-H12` Run new CI checks in `make verify`, test `hack/` scripts, and fail loudly.

### I. PR, release note, review loop

- [ ] `MR-I1` [simple] Write `<Area>: <effect>` or `NONE`, and set `/kind` by user impact. See [kueue-release-notes](../kueue-release-notes/SKILL.md).
- [ ] `MR-I2` [simple] State the problem, the chosen approach and how you verified it.
- [ ] `MR-I3` [simple] Match the title to the diff; use `Fixes #N` only for full fixes.
- [ ] `MR-I4` [simple] Keep issue refs and AI trailers out of commits; squash when asked.
- [ ] `MR-I5` Plan cherry-picks; check each branch has the bug and its gate default.
- [ ] `MR-I6` [simple] Link a flake issue when you `/retest`.
- [ ] `MR-I7` [simple] Reply to every thread, resolve after pushing, and rebase on conflicts.
- [ ] `MR-I8` Disclose AI use, write your replies yourself, say if a real workload hit the bug.
- [ ] `MR-I9` Pin each dependency once; never raise the `go` minimum in a patch release.

### J. KEPs

- [ ] `MR-J1` Describe the design, with the API as Go types in Design Details. See [kep-writing](../kep-writing/SKILL.md).
- [ ] `MR-J2` Keep Alpha minimal; write yes-or-no graduation criteria.
- [ ] `MR-J3` Decide every feature combination: support, reject in validation, or document.
- [ ] `MR-J4` [simple] Keep `kep.yaml` milestones, gates and reviewers current.
- [ ] `MR-J5` Design for all Job integrations, not one. See [kep-writing](../kep-writing/SKILL.md).
- [ ] `MR-J6` Check every claim about today's behaviour against `main`.

### K. Kueue invariants and scope

- [ ] `MR-K1` Charge quota exactly; refuse what Kueue can't charge.
- [ ] `MR-K2` Write only what Kueue owns, one writer per field; patch strictly, and give each new loose patch a reason.
- [ ] `MR-K3` Release every finalizer, gate and reservation; give every wait an exit.
- [ ] `MR-K4` Assume no event order and no fresh cache; walk the interleavings.
- [ ] `MR-K5` Persist the conditions and values later code relies on.
- [ ] `MR-K6` Keep the scheduling-equivalence hash in step with its inputs.
- [ ] `MR-K7` Show a new eviction or preemption trigger can't loop or storm.
- [ ] `MR-K8` Prevent a bad state where it starts, not downstream.
- [ ] `MR-K9` MultiKueue: design for both the manager and the worker copy.
- [ ] `MR-K10` Agree with kube-scheduler, the DRA allocator and core Kubernetes semantics.
- [ ] `MR-K11` Keep Kueue to queueing and quota; prefer extension points.
