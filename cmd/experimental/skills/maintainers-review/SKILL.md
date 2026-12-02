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
design. Each rule, with its reason and linked precedents, is in [rules.md](rules.md).

## How to use

- **Designing a feature or changing core logic** (scheduler, cache, controllers, KEPs).
  Start with section K, the invariants behind most blocking design feedback.
- **Writing code or preparing a PR.** Walk the checklist for your diff. Fix `[simple]`
  items directly. For the other rules, change the code or explain your choice in the PR
  description.
- **Reviewing a PR.** Report a violation with its rule ID (for example `MR-H1`) and the file
  and line, only where the diff breaks the rule. Cite the rule and its precedent from
  [rules.md](rules.md) in place of claiming that a named maintainer would object.
- **Before pushing**, run `make lint-fix`, `make ci-lint`, `make lint-api` and `make verify`,
  and regenerate generated files (`make generate manifests update-helm`) from their
  sources. The checklist leaves out what these already check.

## Where the rules come from

The rules come from the public review comments of current Kueue maintainers (2022 to
2026). Each comment was read with its diff and thread. A rule is here when maintainers
ask for it in more than one PR, and each rule in [rules.md](rules.md) links the comments
it comes from.

## Add or change a rule

- Add a rule when maintainers ask for the same change in two or more PRs. Give it the
  next ID in its section, a line in the checklist, and one to three links to the exact
  comments, with the quotes copied from them.
- If a guideline in `site/content/en/community/contribution_guidelines/` already says it,
  link that section in place of the text. If a linter checks it, leave it out.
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
- [ ] `MR-B4` [simple] Apply each change to sibling integrations and every similar place.
- [ ] `MR-B5` [simple] Use named constants, `workload.Reference`, `sets.Set` and typed keys.
- [ ] `MR-B6` Put feature code in its own file or type; extend `jobframework` hooks before new interfaces.
- [ ] `MR-B7` Write the simpler code first; back performance claims with numbers.

### C. Naming and Go style

- [ ] `MR-C1` [simple] Give names that match the behaviour; rename when it changes.
- [ ] `MR-C2` [simple] Follow local naming: getters without `Get`, setters without `Set`.
- [ ] `MR-C3` Use existing Kueue terms and PascalCase kinds; spell names out for users.
- [ ] `MR-C4` [simple] Use `len()`, `ptr.Deref`, `cmp.Or` and the established import aliases.

### D. Comments and docs

- [ ] `MR-D1` [simple] Write comments that explain why; delete ones that restate code.
- [ ] `MR-D2` [simple] Update comments, `By` texts and docs that the change made stale.
- [ ] `MR-D3` [simple] Mark temporary code with a tracking issue and its removal condition.
- [ ] `MR-D4` Document new fields, enums and exported symbols with user-facing semantics.
- [ ] `MR-D5` [simple] Update the site docs in the same PR; extend existing pages.
- [ ] `MR-D6` [simple] Mirror mechanical fixes into zh-CN; leave new prose to its owners.
- [ ] `MR-D7` [simple] Change generated install manifests in `config/components/` (Helm-only options in `values.yaml`); keep kustomize and Helm in step.

### E. Logging, errors, events

- [ ] `MR-E1` [simple] Pick log verbosity from the Logging Policy table.
- [ ] `MR-E2` [simple] Use the propagated logger and `ctx`, with structured key/values.
- [ ] `MR-E3` Return or log every error once; wrap it with `%w` and context.
- [ ] `MR-E4` Panic only on internal contract breaks; validate user input.
- [ ] `MR-E5` [simple] Emit events, conditions and state metrics only on change; name the cause, truncate user text.

### F. Controllers and API calls

- [ ] `MR-F1` Patch only on change, once per object, and select with indexes.
- [ ] `MR-F2` Clean up in-memory state on every delete or finish path; deep-copy shared objects only to change them.
- [ ] `MR-F3` Handle `Create` after restarts and know the leader-election behaviour.
- [ ] `MR-F4` Keep event handlers to filtering; retry by returning errors from `Reconcile`.
- [ ] `MR-F5` Keep webhooks free of API calls, and check UPDATE as well as CREATE.
- [ ] `MR-F6` Handle pod groups (`ComposableJob`) in `jobframework` changes that reach them.
- [ ] `MR-F7` Keep queue-manager and cache locks short; never drop the only trigger of a reconcile.

### G. Feature gates, API, upgrades

- [ ] `MR-G1` Gate new Alpha logic and changes to existing objects; check the gate first.
- [ ] `MR-G2` [simple] Alpha off, Beta on; one versioned gate line named by scope.
- [ ] `MR-G3` Add the smallest API a user story needs; one mechanism per user story.
- [ ] `MR-G4` Follow Kubernetes API conventions; one representation per Workload state.
- [ ] `MR-G5` Validate strictly; rejecting what worked before needs a restoring gate (in the webhook, not CRD markers) and ACTION REQUIRED.
- [ ] `MR-G6` Keep users working across upgrades, downgrades and gate-off, by stage.
- [ ] `MR-G7` Plan each feature gate's exit: GA, an API or config field, or removal.
- [ ] `MR-G8` Per-workload overrides only tighten what the admin configured.
- [ ] `MR-G9` Use only Kubernetes APIs every supported Kubernetes version has.
- [ ] `MR-G10` [simple] Make kueuectl behave like kubectl.

### H. Tests

- [ ] `MR-H1` Show that each new test and branch fails without the change (gate-off: with the gate check forced on).
- [ ] `MR-H2` Test at the cheapest level, through the entry point, in a realistic setup.
- [ ] `MR-H3` [simple] Add rows to the existing table test; keep existing cases unchanged.
- [ ] `MR-H4` [simple] Use `map[string]struct`, `want*` literals, `featureGates` and `cmp.Diff`.
- [ ] `MR-H5` [simple] Compare errors by identity, Kubernetes API errors by value.
- [ ] `MR-H6` [simple] Build minimal objects inline with the wrappers, using telling values.
- [ ] `MR-H7` [simple] Write one `ginkgo.It` per scenario; `DescribeTable` only for validation tests.
- [ ] `MR-H8` [simple] Use `ginkgo.By` steps, `behavioral` timeouts and cleanup that runs on failure.
- [ ] `MR-H9` [simple] Assert with `g.Expect` and object matchers in place of booleans.
- [ ] `MR-H10` Test both gate states; set gates per case; use a fake clock.
- [ ] `MR-H11` Loop-run new integration and e2e tests; fix flakes at the root cause, in the test or in production code.
- [ ] `MR-H12` Run new CI checks in `make verify`, test `hack/` scripts, and fail loudly.

### I. PR, release note, review loop

- [ ] `MR-I1` [simple] Write `<Area>: <effect>` or `NONE`, and set `/kind` by user impact.
- [ ] `MR-I2` [simple] State the problem, the chosen approach and how you verified it.
- [ ] `MR-I3` [simple] Match the title to the diff; use `Fixes #N` only for full fixes.
- [ ] `MR-I4` [simple] Keep issue refs and AI trailers out of commits; squash when asked.
- [ ] `MR-I5` Plan cherry-picks; check each branch has the bug and its gate default.
- [ ] `MR-I6` [simple] Link a flake issue when you `/retest`.
- [ ] `MR-I7` [simple] Reply to every thread, resolve after pushing, and rebase on conflicts.
- [ ] `MR-I8` Disclose AI use, write your replies yourself, say if a real workload hit the bug.
- [ ] `MR-I9` Pin each dependency once; never raise the `go` minimum in a patch release.

### J. KEPs

- [ ] `MR-J1` Describe the design, with the API as Go types in Design Details.
- [ ] `MR-J2` Keep Alpha minimal; write yes-or-no graduation criteria.
- [ ] `MR-J3` Decide every feature combination: support, reject in validation, or document.
- [ ] `MR-J4` [simple] Keep `kep.yaml` milestones, gates and reviewers current.
- [ ] `MR-J5` Design for all Job integrations, not one.
- [ ] `MR-J6` Check every claim about today's behaviour against `main`.

### K. Kueue invariants and scope

- [ ] `MR-K1` Charge quota exactly; refuse what Kueue can't charge.
- [ ] `MR-K2` Write only what Kueue owns, one writer per field; patch strictly.
- [ ] `MR-K3` Release every finalizer, gate and reservation; give every wait an exit.
- [ ] `MR-K4` Assume no event order and no fresh cache; walk the interleavings.
- [ ] `MR-K5` Persist the conditions and values later code relies on.
- [ ] `MR-K6` Keep the scheduling-equivalence hash in step with its inputs.
- [ ] `MR-K7` Show a new eviction or preemption trigger can't loop or storm.
- [ ] `MR-K8` Prevent a bad state where it starts, not downstream.
- [ ] `MR-K9` MultiKueue: design for both the manager and the worker copy.
- [ ] `MR-K10` Agree with kube-scheduler, the DRA allocator and core Kubernetes semantics.
- [ ] `MR-K11` Keep Kueue to queueing and quota; prefer extension points.
