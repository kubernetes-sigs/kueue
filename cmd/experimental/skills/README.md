# Skills

| Skill | Triggers on |
|---|---|
| [kueue-go-lint](kueue-go-lint/SKILL.md) | "lint my Go changes", "run Go lint", final lint validation after modifying Kueue Go code |
| [kueue-verify](kueue-verify/SKILL.md) | final validation before pushing changes or opening/updating a PR |
| [kueue-pr-issue-workflow](kueue-pr-issue-workflow/SKILL.md) | "open a pull request", "open an issue", "what template, labels, or title should I use", "before the PR is ready for review", "release note", "useful notes", PR/issue contribution workflow |
| [kueue-test-writing](kueue-test-writing/SKILL.md) | "write a test", "add a regression test", adding or changing a unit, integration, or e2e test |
| [kueue-who-preempted](kueue-who-preempted/SKILL.md) | "who preempted my workload", "why was my workload evicted", "what kicked out my job", preemption investigation |
| [kueue-why-pending](kueue-why-pending/SKILL.md) | "why is my workload pending", "why is my job not starting", "why isn't my job admitted", "my job is stuck in the queue", pending/admission investigation |
| [kueue-lineage](kueue-lineage/SKILL.md) | "what pods are running for my workload", "trace workload to pods", "show me the jobs for this workload", lineage/ownership questions |
| [kueue-flake-debugger](kueue-flake-debugger/SKILL.md) | "debug a flake", "investigate test failure", "test timed out", "CI flake" |
| [kueue-release-notes](kueue-release-notes/SKILL.md) | Review or propose a concise PR release note focused on the user-observable change. |
| [kep-review](kep-review/SKILL.md) | Reviewing new or updated Kueue enhancement proposals (KEPs). |
| [kep-writing](kep-writing/SKILL.md) | "write a KEP", "update this KEP", "make this KEP easier to review", before opening or pushing a KEP PR |
| [kueue-doc-writing](kueue-doc-writing/SKILL.md) | "write Kueue docs", "update the documentation", or turn a KEP or feature into a concept, task, tutorial, reference, or troubleshooting page |
| [was-cluster](was-cluster/SKILL.md) | "set up WAS cluster", "build WAS kind cluster", "run WAS e2e tests", "tear down WAS cluster", Workload-Aware Scheduling cluster management |
| [kueue-e2e-cluster-singlecluster](kueue-e2e-cluster-singlecluster/SKILL.md) | "spin up an e2e cluster", "get a kind cluster ready for e2e", single-cluster e2e suite setup (baseline, extended, sequential, TAS, cert-manager, DRA) |
| [kueue-e2e-cluster-multikueue](kueue-e2e-cluster-multikueue/SKILL.md) | "spin up MultiKueue e2e clusters", "set up manager/worker kind clusters", MultiKueue e2e suite setup (baseline, extended, sequential, DRA) |
| [maintainers-review](maintainers-review/SKILL.md) | "check my change before I push", "what will maintainers ask for", "address review comments", self-review before opening or updating a PR |
| [reviewer/](reviewer/README.md) | "review this PR", "review this code", "evaluate this diff", "score these commits", "review the changes between", "code quality evaluation", any code review of kueue changes |
| [kueue-pr-evidence-common](kueue-pr-evidence-common/SKILL.md) | an evidence skill publishes its block, "preview the evidence block", "refresh the reviewer notes", shared conventions for kueue-pr-evidence-* skills |
| [kueue-pr-evidence-state-diff](kueue-pr-evidence-state-diff/SKILL.md) | "show the state change in this PR", "before/after Kueue state", scheduling, preemption, admission, MultiKueue, metrics, or TAS |
| [kueue-pr-evidence-red-green](kueue-pr-evidence-red-green/SKILL.md) | "show red/green for this PR", "fails before, passes after", proof that a new or changed test catches the bug |
| [kueue-pr-evidence-perf-delta](kueue-pr-evidence-perf-delta/SKILL.md) | "did this change scheduler performance" or "perf delta for this PR" for changes under `pkg/scheduler/`, `pkg/cache/`, `pkg/resources/`, `pkg/workload/`, `pkg/controller/core/`, or `test/performance/scheduler/` |
| [kueue-pr-evidence-contract-delta](kueue-pr-evidence-contract-delta/SKILL.md) | "what changes for users in this PR", "before/after user-facing contract", "does this need ACTION REQUIRED", API, CRD, flags, config, or metrics |

---

## Agent-readable references

> Tip: keep them separated with blank lines, for a nicer human-eye rendering.
>
> Do **not** make this a bulleted list; each `@` should come at the start of a line.

@kueue-go-lint/SKILL.md

@kueue-verify/SKILL.md

@kueue-pr-issue-workflow/SKILL.md

@kueue-test-writing/SKILL.md

@kueue-who-preempted/SKILL.md

@kueue-lineage/SKILL.md

@kueue-why-pending/SKILL.md

@kueue-flake-debugger/SKILL.md

@kueue-release-notes/SKILL.md

@kep-review/SKILL.md

@kep-writing/SKILL.md

@kueue-doc-writing/SKILL.md

@was-cluster/SKILL.md

@kueue-e2e-cluster-singlecluster/SKILL.md

@kueue-e2e-cluster-multikueue/SKILL.md

@reviewer/README.md

@kueue-pr-evidence-common/SKILL.md

@kueue-pr-evidence-state-diff/SKILL.md

@kueue-pr-evidence-red-green/SKILL.md

@kueue-pr-evidence-perf-delta/SKILL.md

@kueue-pr-evidence-contract-delta/SKILL.md
