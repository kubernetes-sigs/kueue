---
name: kueue-pr-evidence-timeline
description: >-
  Show reviewers the scheduling decision order for a kueue PR. The author's coding agent
  reads a state-diff capture from each side and writes who preempted whom, the admit,
  evict, and requeue order, and TAS placement. Use for preemption, fair sharing,
  admission order, or TAS.
license: Apache-2.0
metadata:
  copyright: The Kubernetes Authors
---

# Skill: Scheduling decision timeline for a PR

The PR author's coding agent writes the order of scheduling decisions on the
merge base and on the head, and for TAS where Kueue assigned the pods.
Human reviewers read it. The PR's own test remains the regression test.

Publishing follows
[kueue-pr-evidence-common](../kueue-pr-evidence-common/SKILL.md). The
per-side capture comes from
[kueue-pr-evidence-state-diff](../kueue-pr-evidence-state-diff/SKILL.md).

## When to use

Use this when the PR changes preemption, fair sharing, admission order, or
TAS placement. For a before/after table of object fields, use
[kueue-pr-evidence-state-diff](../kueue-pr-evidence-state-diff/SKILL.md).
When neither side recorded a scheduling decision, publish no block.

## How to capture

Reuse the state-diff run: the same steps on the merge base and the head,
with a dump at each key assertion, and one capture file per side under the
evidence output directory. Verify each capture's origin against the agent's
own state-diff run for the current scenario, even when the SHAs match.
Discard captures of unknown origin and rerun state-diff. This skill starts
no cluster of its own.

Each checkpoint records its `index`, a stable `name`, the assertion text, the
Workload state (priority, conditions, admission with `topologyAssignment`,
`requeueState`), and the `events.k8s.io/v1` Events since the previous
checkpoint. Use an ordered recorder trace when available to capture
observation order within each Workload stream. Retain scheduler trace entries
or other evidence that ties causally related decisions together. Treat an API
List as an unordered collection. Leave timestamps, including those encoded in
Event names, out of the timeline. Both files record the runner, Kubernetes
version, feature gates, scenario, and the same base and head SHAs, each file's
own SHA matching its side. The recorded head SHA must be the current PR head,
and the recorded base SHA must be the merge base resolved in the common skill.
Discard a file that fails a check, or whose checkpoints lack an index, name,
assertion text, Workload state, or Events, and run state-diff again with them
in its dump. An optional Workload field that the object omits, such as
`admission` on a pending Workload, is absent, not missing.

Record each side's outcome from the run, beside its capture. State-diff's
capture has no outcome field. Write `passed` or `stopped on a failed
assertion`. Publish nothing for a failed or incomplete head, and fix the
steps or the PR. A passed head with fewer checkpoints still publishes. Keep
a base that stopped on a failed assertion, and the checkpoints it wrote.

## How to derive decisions

Order checkpoints by index. Within a checkpoint, use recorded observation
order per Workload and proven causal edges between Workloads. If a capture
only has API List order or timestamps, or Events aggregate unobserved
occurrences, mark that order unknown. Compare independent Workload streams
separately. Report an order change only when both sides establish the
order, and show unknown order in the table, text, and diagram. A causal
edge requires evidence tying the specific occurrences together.

- For whole preemption, read the victim's `Preempted` event note (see
  `pkg/scheduler/preemption/preemption.go`). Resolve its preemptor UID against
  captured Workloads when unambiguous, or use the name from the configurable
  preemption note. Read available effective priorities from the same victim
  note. Treat the preemptor-side `PreemptedWorkload` Event as a summary
  because the broadcaster can aggregate it across distinct victims.
  Match the note's `due to` phrase exactly against
  `HumanReadablePreemptionReasons` in that revision. A recognized
  `Preempted by ... because of preemption config ... rule ...` note also
  identifies `ConfigurablePreemption`. Use the victim's `Preempted` condition
  reason only when the capture ties it to this specific occurrence. Write
  `?` for unavailable or ambiguous fields, including an `UNKNOWN` reason.
- For `PartiallyPreempted`, take the victim from the event's Workload and the
  preemptor, PodSet, and target count from its note:
  `Requested scale-down of PodSet %q to %d to accommodate workload %s`
  (see `pkg/scheduler/preemption/partial_preemption.go`). Mark the decision
  `partial`. Use the victim's `PartiallyPreempted` condition reason only if
  tied to that specific occurrence. Use priority evidence from that
  occurrence when available. Write `?` for any other unavailable field.
- Some transitions have no event. Derive them from the state change against
  the previous checkpoint: an admission that appeared, a TAS re-placement
  while the workload stays admitted, an un-admission, a requeue. Mark such
  a transition `(state)`: its order against that checkpoint's events is
  unknown unless the capture shows it. A requeue for an earlier eviction
  still comes before that workload's next reserve or admit, because the
  workload stays inadmissible until it is requeued.
- `WorkloadSliceReplaced` is a finish of the old elastic slice, not a
  preemption.
- For a whole preemption, when a victim is evicted and admitted again while
  its preemptor stays pending, warn:
  `<side> '<checkpoint>': <victim> re-admitted after preemption by
  <preemptor>, which stays pending (likely preemption loop)`. A victim that
  stays admitted after a partial preemption is not re-admitted.

## Block shape

Follow the 25 visible-line budget from the common skill. Lines inside
`<details>` do not count. When the block does not fit, move the Mermaid
diagram into `<details>`, then the tables. When it still does not fit, fail
and report that instead of truncating.

The block holds, in order: a verdict sentence with the checkpoint count and
the changed counts (`preemptions 1 → 0`, including whole and partial), one
warning line per likely loop,
a `Runner: ... · gates: ... · scenario: ...` line, the checkpoint table
(`#`, `checkpoint`, `base`, `head`), the preemption table when either side
preempted (distinguishing whole and partial), the TAS table when either side
has a topology assignment, and a
Mermaid `sequenceDiagram`. When a failed base stops early, say where. A
passed head with fewer checkpoints still publishes. A failed or incomplete
head publishes nothing.

Every decision in the tables appears in the diagram and in the text
timeline. Compare checkpoints using per-Workload streams and proven causal
edges. Draw a checkpoint that is identical on both sides once. Otherwise use
`par base` / `and head`. Within a side, group independent streams with
`par` / `and` or annotate their order as unknown. Drop `:`, `;`, `#`, and quotes from Mermaid
message text. The TAS table lists the pod counts that `topologyAssignment`
assigns per domain, per workload and podset, at each side's last
checkpoint. For v1beta2, expand compact `slices` with
[`tas.InternalSeqFrom`](../../../../pkg/util/tas/tas_assignment.go). Pair
each expanded domain's values with `levels` and report its count, including
universal and individual encodings. Skip `Finished` workloads and released
admissions.

## Example

Shape only. This example assumes the capture establishes the low stream
order, including the state transition. Derive the rows from the capture in
front of you.

````markdown
<!-- pr-evidence:kueue-pr-evidence-timeline:start -->
**kueue-pr-evidence-timeline** base 602de8f1b432 -> head e691e542aa87

**Scheduling decisions differ** from 'high-pending': preemptions 1 → 0,
requeues 1 → 0, admissions 2 → 1.

base 'high-pending': low re-admitted after preemption by high,
which stays pending (likely preemption loop)

Runner: envtest (k8s 1.34.1) · gates: defaults · scenario: preempt within one ClusterQueue

| # | checkpoint | base | head |
|---|---|---|---|
| 0 | `low-admitted` | admit low | same |
| 1 | `high-pending` ≠ | low: preempt high→low → requeue → admit; high: pending (relative order unknown) | high: pending |

| preemptor → preemptee | reason | priority | base | head |
|---|---|---|---|---|
| high → low | InClusterQueue | 1000 > 100 | 1 | 0 |

<details><summary>Mermaid timeline (base vs head)</summary>

```mermaid
sequenceDiagram
    participant K as kueue
    participant W0 as low p100
    participant W1 as high p1000
    Note over K,W1: 0 low-admitted - base = head
    K->>W0: admit low
    Note over K,W1: 1 high-pending - differs
    par base
        par low stream
            W1-xW0: preempt InClusterQueue prio 1000 over 100
            Note over W0: requeue low (state)
            K->>W0: admit low
        and high stream - relative order unknown
            K--)W1: pending no quota cpu
        end
    and head
        K--)W1: pending no quota cpu
    end
```

</details>

<details><summary>Text timeline (per-Workload order)</summary>

```text
[0] low-admitted — low is admitted
  base  e0 admit low
  head  = base
[1] high-pending — high is pending
  base  low: preempt high → low InClusterQueue prio 1000 > 100
             → requeue low (state) → admit low
        high: pending no quota: cpu (order relative to low unknown)
  head  high: pending no quota: cpu
```

</details>
<!-- pr-evidence:kueue-pr-evidence-timeline:end -->
````

## Publish

Follow [kueue-pr-evidence-common](../kueue-pr-evidence-common/SKILL.md). The
skill name in the markers is `kueue-pr-evidence-timeline`. Fetch the PR
body, show the diff, and run `gh pr edit` only after the user explicitly
approves.
