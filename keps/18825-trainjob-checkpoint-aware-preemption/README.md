# KEP-18825: Checkpoint-aware Preemption for TrainJobs

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: prefer victims that just saved a checkpoint](#story-1-prefer-victims-that-just-saved-a-checkpoint)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [<code>lastUpdatedTime</code> is not always a checkpoint time](#lastupdatedtime-is-not-always-a-checkpoint-time)
    - [The TrainJob controls the input](#the-trainjob-controls-the-input)
    - [A script stops reporting](#a-script-stops-reporting)
    - [Write load](#write-load)
    - [The label understates the lost work](#the-label-understates-the-lost-work)
    - [Clock skew](#clock-skew)
    - [Users or tools edit the label](#users-or-tools-edit-the-label)
- [Design Details](#design-details)
  - [The label](#the-label)
  - [The value](#the-value)
    - [Seconds, not GPU-seconds](#seconds-not-gpu-seconds)
  - [When Kueue writes the label](#when-kueue-writes-the-label)
  - [Waking a waiting preemptor](#waking-a-waiting-preemptor)
  - [Test Plan](#test-plan)
    - [Prerequisite testing updates](#prerequisite-testing-updates)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha](#alpha)
    - [Beta](#beta)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [GPU-seconds](#gpu-seconds)
  - [A label on the TrainJob, copied by <code>labelKeysToCopy</code>](#a-label-on-the-trainjob-copied-by-labelkeystocopy)
  - [A checkpoint timestamp and a time constraint in PreemptionConfig](#a-checkpoint-timestamp-and-a-time-constraint-in-preemptionconfig)
  - [A status field on the Workload instead of a label](#a-status-field-on-the-workload-instead-of-a-label)
  - [A priority boost from the TrainJob controller](#a-priority-boost-from-the-trainjob-controller)
  - [An external controller](#an-external-controller)
  - [Write the label on every status update](#write-the-label-on-every-status-update)
  - [Write the label only when it crosses a configured threshold](#write-the-label-only-when-it-crosses-a-configured-threshold)
<!-- /toc -->

## Summary

Kueue publishes, on the Workload of a TrainJob, how many seconds of training the TrainJob would lose if it were preempted now.
The value is a numeric label.
An admin uses it with the `numericLabels` selector of a [PreemptionConfig](../13396-configurable-preemptions/README.md)
to prefer victims that lose the least work.
Kueue derives the value from `status.trainerStatus.lastUpdatedTime` of the TrainJob.
The feature is behind the `TrainJobCheckpointAwarePreemption` feature gate.

## Motivation

Kueue chooses preemption victims by priority and admission recency.
It ignores how much work a preemption discards.
A TrainJob that saved a checkpoint 30 seconds ago and one that saved 3 hours ago look the same to Kueue.

Kubeflow Trainer reports runtime status in the TrainJob's
[`status.trainerStatus`](https://trainer.kubeflow.org/en/latest/user-guides/trainjob-progress.html),
including `lastUpdatedTime`, `progressPercentage` and `estimatedRemainingSeconds`.
Configurable Preemptions can already filter candidates by a numeric Workload label.
What is missing is a label that tracks the lost work and stays current on the Workload.
Without it, every user who wants this policy builds an external controller.

The idea of using the last checkpoint in victim selection goes back to
[#477](https://github.com/kubernetes-sigs/kueue/issues/477).
[#18825](https://github.com/kubernetes-sigs/kueue/issues/18825) proposes a first phase for TrainJobs.

### Goals

- Publish, as a numeric label on the Workload, the seconds of training a TrainJob would lose if it were preempted.
- Keep the label usable by the existing `numericLabels` selector, with no change to the PreemptionConfig API.
- Bound the rate of Workload writes.
- Keep the label from understating the lost work between two refreshes, up to a bounded clock skew.
- Let a waiting preemptor retry when a candidate saves a checkpoint.

### Non-Goals

- Order candidates by the label.
  Rules group candidates into tiers, and the default ordering applies within a tier.
  A numeric ordering key belongs to the
  [Configurable Candidate Ordering](../13396-configurable-preemptions/FUTURE_WORK.md#configurable-candidate-ordering) work.
- Add a checkpoint timestamp to the Trainer API. This is a later phase.
- Ask a TrainJob to checkpoint before Kueue preempts it
  ([kubeflow/trainer#2777](https://github.com/kubeflow/trainer/issues/2777)).
- Scale down elastic TrainJobs instead of preempting them.
- Support MultiKueue in Alpha.
- Support job kinds other than TrainJob.
  The label key does not name the job kind, so a later KEP can reuse it.
- Define a cost policy inside Kueue.
  Kueue publishes an observed duration, and the admin's PreemptionConfig is the policy.

## Proposal

When the feature gate is on, Kueue maintains the label `kueue.x-k8s.io/unsaved-seconds`
on the Workload of each TrainJob outside MultiKueue that has quota reserved, opts in and reports `trainerStatus`.
The value is the number of seconds since the TrainJob last saved its work,
rounded up to the next multiple of the refresh period, plus one refresh period.

In this phase, Kueue treats `trainerStatus.lastUpdatedTime` as the time of the last checkpoint,
as discussed in [#18825](https://github.com/kubernetes-sigs/kueue/issues/18825).
A training script that reports status only after it saves a checkpoint makes this true.
See [Risks and Mitigations](#risks-and-mitigations) for scripts that report more often.

### User Stories

#### Story 1: prefer victims that just saved a checkpoint

A platform team runs a ClusterQueue for fine-tuning TrainJobs.
The training scripts report status after each checkpoint, and the TrainJobs opt in.
When a higher-priority TrainJob arrives, the admin wants Kueue to preempt TrainJobs that saved in the last 10 minutes.
Kueue should preempt other lower-priority TrainJobs only when that is not enough.

```yaml
apiVersion: kueue.x-k8s.io/v1alpha1
kind: PreemptionConfig
metadata:
  name: least-unsaved-work-first
spec:
  rules:
  - name: saved-in-last-10-minutes
    activationPolicy:
      trigger: Always
    candidateSelectors:
    - scope: WithinClusterQueue
      priority:
        mode: Base
        comparison: LessThan
      numericLabels:
      - key: kueue.x-k8s.io/unsaved-seconds
        maxValue: 660
        fallbackValue: 0
  - name: any-lower-priority
    activationPolicy:
      trigger: InsufficientQuota
    candidateSelectors:
    - scope: WithinClusterQueue
      priority:
        mode: Base
        comparison: LessThan
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: training-cq
  annotations:
    kueue.x-k8s.io/preemption-config-name: least-unsaved-work-first
spec:
  preemption:
    reclaimWithinCohort: Never
    withinClusterQueue: Never
```

A TrainJob reported `lastUpdatedTime` 100 seconds ago.
Its Workload carries `kueue.x-k8s.io/unsaved-seconds: "180"`: the 100 seconds rounded up to 120, plus one refresh period of 60 seconds.
The first rule selects it.
`maxValue: 660` is 10 minutes plus one refresh period.
It selects TrainJobs whose last report, or quota reservation if later, is less than 10 minutes old.
`fallbackValue: 0` makes the first rule treat a Workload without the label as cheap,
so a TrainJob gains nothing by not opting in or not reporting.

The second rule has no `maxValue` on purpose.
A `maxValue` on the last tier would make every TrainJob past it unpreemptible in this ClusterQueue.
See [The TrainJob controls the input](#the-trainjob-controls-the-input).

### Notes/Constraints/Caveats

- **Tiers.** PreemptionConfig appends candidates tier by tier, one tier per trigger,
  and orders them by the default ordering within a tier.
  Two rules with the same trigger therefore form one tier.
  A policy has at most three tiers, and only `Always` and `InsufficientQuota` apply outside topology-aware scheduling.
- **Classical candidates come first.** Kueue tries classical and fair sharing candidates before PreemptionConfig candidates.
  For the label to drive the choice, the ClusterQueue sets the classical policies to `Never`, as in Story 1.
- **Cohorts.** A preemptor in another ClusterQueue of the cohort reclaims by its own `reclaimWithinCohort` policy and ignores the label.
  For the label to apply to those preemptions too, each ClusterQueue that can reclaim from this one
  sets `reclaimWithinCohort: Never` and uses a PreemptionConfig with the label,
  with the scope `WithinParentCohort` or `WithinCohortTree`.
- **Kueue feature gates.** PreemptionConfig needs Kueue's `ConfigurablePreemptions` feature gate, Alpha and off by default since v0.20,
  and its Alpha CRD, which Kueue does not install by default.
  `TrainJobCheckpointAwarePreemption` depends on it, as `ConfigurablePreemptionLimits` does.
- **Workloads without the label.** `numericLabels` excludes a Workload that lacks the label unless the selector sets `fallbackValue`.
  So a TrainJob that does not opt in or reports no status is never selected by a rule with this key.
  An admin who wants such TrainJobs to be selected sets `fallbackValue: 0`.
- **Workloads past every threshold.** A TrainJob past the `maxValue` of every rule with this key is not selected by those rules.
  So the last tier should not set a `maxValue`, as in Story 1.
- **Label floor.** The label is never below two refresh periods.
  A `maxValue` below that selects only Workloads without the label, through `fallbackValue`.
- **Trainer requirement.** `trainerStatus` requires the `TrainJobStatus` feature gate of Kubeflow Trainer.
  It is Alpha and off by default in Trainer v2.2.0 to v2.4.0, and Beta and on by default on Trainer master.
  Kueue already depends on Trainer v2.4.0, which has `trainerStatus`.
- **MultiKueue.** In Alpha, Kueue writes the label on neither side of MultiKueue.
  On the manager, it skips a Workload with a MultiKueue admission check,
  found with `admissioncheck.ShouldSkipLocalExecution` as jobframework does.
  The manager's `trainerStatus` is a copy of the worker's, so it lags.
  On the worker, it skips a Workload with the `kueue.x-k8s.io/multikueue-origin` label.

### Risks and Mitigations

#### `lastUpdatedTime` is not always a checkpoint time

Trainer documents `lastUpdatedTime` as the time the runtime status was observed.
The Hugging Face Transformers integration reports status at each logging step,
and the Kubeflow SDK allows an update every 5 seconds.
For such a TrainJob the label stays at its floor of two refresh periods.
It then becomes the cheapest victim, while it can lose all the work since its real checkpoint.

Mitigation options, to be decided in review:

1. Kueue writes the label only for a TrainJob that opts in
   with the annotation `kueue.x-k8s.io/checkpoint-aware-preemption: "true"`. The key is open to review.
   The TrainJob author knows whether the script reports after checkpoints.
   With `fallbackValue: 0`, as in Story 1, a TrainJob that does not opt in is always in the first tier.
   Opting in is a statement by the author, and Kueue cannot check it.
   See [The TrainJob controls the input](#the-trainjob-controls-the-input).
2. Trainer adds a checkpoint timestamp to `trainerStatus`, and Kueue reads it instead.
   This removes the convention but waits for a Trainer release.
3. Document the convention only.

This KEP proposes option 1 for Alpha, and option 2 when Trainer has the field.

Kueue reads the annotation on every reconcile.
Users can add or remove it at any time.
When it is removed, Kueue removes the label at the next reconcile.

#### The TrainJob controls the input

The TrainJob's own pods send `lastUpdatedTime`,
and Trainer's status server stores the value as sent.
So the label is cooperative input.
A TrainJob that opts in and then reports rarely, or stops reporting, looks expensive.
If the last tier had a `maxValue`, such a TrainJob would pass it and become unpreemptible in its ClusterQueue, whatever its priority.
[#477](https://github.com/kubernetes-sigs/kueue/issues/477) raised this incentive in 2023:
"Although that might give an incentive to publish one checkpoint and never do it again."

Mitigation:

- The last tier sets no `maxValue`, as in Story 1.
  A TrainJob past every threshold stays a candidate there, ordered by the default ordering.
- Kueue uses the quota reservation time when `lastUpdatedTime` is older.
  So an old `lastUpdatedTime` cannot make a TrainJob look expensive right after admission.

#### A script stops reporting

A TrainJob whose script reports once and then stops looks like a TrainJob with a long epoch.
Once its value passes the first `maxValue`, only the last tier selects it.
Kueue cannot tell the two apart from `lastUpdatedTime`.
A checkpoint timestamp that Trainer writes itself, in a later phase, narrows this gap.
Configurable Candidate Ordering would let the last tier order its candidates by the label too.

#### Write load

The value grows with time, so Kueue rewrites the label periodically.
With a refresh period of 60 seconds and 1,000 TrainJobs with quota reserved that report status,
Kueue makes about 17 Workload patches per second.
Each patch reaches the Workload informers of the scheduler and the controllers.
It also starts reconciles of the Workload, its ClusterQueue and LocalQueue, and the TrainJob itself.
A first label, a decrease or a removal also requeues the inadmissible Workloads of a cohort tree,
as described in [Waking a waiting preemptor](#waking-a-waiting-preemptor).
Kueue batches these requeues per root cohort over one second.
With 600 TrainJobs that save every 10 minutes, the cohort's inadmissible Workloads return to the queue about once per second.

Mitigation:

- Kueue rounds the value up to the refresh period, as described in [The value](#the-value).
  The value then grows at most once per refresh period, and drops when a new `lastUpdatedTime` lowers it.
  A script that reports every few seconds keeps the value constant, at two refresh periods.
- Kueue skips the write when the value has not changed.
  So the TrainJob reconcile that Kueue's own patch starts writes nothing, unless a period boundary passed in between.
  After a restart, Kueue writes only the labels whose value changed while it was down.
  After a downtime of one refresh period or more, that can be all of them.
- Kueue requeues inadmissible Workloads only when a PreemptionConfig of the ClusterQueue or its cohort tree uses this key.
- Kueue writes the label only for TrainJobs with quota reserved that opt in and report status.
- The scheduling performance test measures the write load and the requeue rate before Beta.

#### The label understates the lost work

Between two refreshes, the lost work keeps growing.
A label that understates it makes a TrainJob look cheaper than it is.
Kueue therefore adds one refresh period to the rounded value,
so the label overstates the lost work until the next refresh.
Overstating can only make a TrainJob pass a `maxValue` early.
The TrainJob then moves to a later tier less than two refresh periods early,
plus the skew of a node that runs behind Kueue's clock.

The label never understates the lost work
while the refresh delay plus the clock skew stays under one refresh period.
After kueue-controller-manager restarts, the scheduler can run before the first refresh.
The window lasts until Kueue reconciles the TrainJobs once.

#### Clock skew

If `lastUpdatedTime` is later than Kueue's clock, Kueue uses its own clock instead.
A smaller skew, where the TrainJob's node runs ahead of real time, still lowers the label by the skew.
The margin of one refresh period absorbs it.
A node that runs behind Kueue's clock raises the label by the skew,
so the TrainJob can pass a `maxValue` that much earlier.
The skew between nodes is usually seconds, and the refresh period is 60 seconds.

#### Users or tools edit the label

The label is on the Workload, which Kueue owns.
Users and GitOps tools that manage the TrainJob do not write it.
Kueue overwrites any other value at the next refresh.
Kueue adds the key to `nonInheritableLabels`, so it never copies the key from the TrainJob,
even when it is listed in `labelKeysToCopy`.
The documentation that lists those keys lists this one too.

## Design Details

### The label

- **Key:** `kueue.x-k8s.io/unsaved-seconds`.
- **Value:** a decimal integer, from two refresh periods to 2147483647, the `int32` maximum that `numericLabels` parses.
- **Object:** the Workload of the TrainJob, not the TrainJob.
  - The scheduler reads labels from the Workload.
    `labelKeysToCopy` copies labels only when Kueue creates the Workload,
    so a label on the TrainJob would go stale on the Workload.
  - Kueue owns the Workload, so nothing else needs to own the key.

### The value

```
base            = max(lastUpdatedTime, quotaReservedTime)
unsaved-seconds = P * (floor((now - base) / P) + 2)
```

- `P`: the refresh period, 60 seconds in Alpha.
- `P * (floor((now - base) / P) + 1)`: the time since `base`, rounded up to the next multiple of `P`.
  A time of exactly 120 seconds rounds up to 180.
  The value grows once per period, at `base + P`, `base + 2P`, and so on.
  It drops only when `base` moves later.
- `+ P`: a margin of one period.
  The label stays until the next refresh, so it must not fall below the lost work before then.
  See [The label understates the lost work](#the-label-understates-the-lost-work).
- `quotaReservedTime`: the `lastTransitionTime` of the Workload's `QuotaReserved` condition while it is `True`.
  Candidate ordering already uses this time.
  A TrainJob preempted earlier restarts from its checkpoint,
  so it cannot lose work done before its current admission.
  Pods start after this time, so the value overstates the loss by the startup time.
- If `lastUpdatedTime` is later than `now`, Kueue uses `now` instead.
  The value is then the floor of two periods, as for a fresh report.
  A node that runs ahead of Kueue's clock cannot make the label alternate.
- Kueue clamps the result to the `int32` range.
- Kueue requeues the TrainJob for the time the value next changes: `base` plus the next multiple of `P` above `now - base`.
  This time is always in the future.

#### Seconds, not GPU-seconds

[#18825](https://github.com/kubernetes-sigs/kueue/issues/18825) proposed GPU-seconds,
the seconds multiplied by the GPUs the TrainJob requests.
This KEP proposes seconds alone.

A preemptor needs a fixed amount of quota.
Each victim frees its accelerators and loses its unsaved seconds on each of them.
So the loss per accelerator freed is the victim's unsaved seconds.
A seconds threshold `T` caps the loss at `T` per accelerator freed, whatever the job sizes.
A GPU-seconds threshold caps the loss per victim, so small victims pass with old checkpoints and large victims are excluded right after a checkpoint.
Kueue does not bound the overshoot.
A victim larger than the need also loses up to `T` on the accelerators the preemptor does not use.

For example, a preemptor needs 64 GPUs, and the threshold is 4,800 GPU-seconds, which is 10 minutes of an 8-GPU job.
A 64-GPU job that saved 80 seconds ago is excluded, at 5,120.
Sixty-four 1-GPU jobs that saved 79 minutes ago are included, at 4,740 each.
Preempting them loses 303,360 GPU-seconds, 59 times as much as the 64-GPU job.
With a 600-second threshold, the 64-GPU job is included and the 1-GPU jobs are not.

Seconds also need no list of accelerator resource names, and the same threshold means the same thing for every job size.

### When Kueue writes the label

Kueue writes the label when all of these hold:

- The `TrainJobCheckpointAwarePreemption` feature gate is on.
- The TrainJob's Workload has quota reserved and is not finished.
- The Workload has no MultiKueue admission check and no `kueue.x-k8s.io/multikueue-origin` label.
- The TrainJob has the opt-in annotation from [the first risk](#lastupdatedtime-is-not-always-a-checkpoint-time).
- The TrainJob has `status.trainerStatus`.

While they hold, Kueue writes the label whenever the value changes:
when it grows, at most once per refresh period, and when a new `lastUpdatedTime` lowers it.
Kueue removes the label when any of them stops holding, except the feature gate.

Disabling the feature gate stops the writes and the removals.
Labels already written stay and go stale, also across evictions.
Admins remove the rules that use the key before they disable the gate.

### Waking a waiting preemptor

Under `BestEffortFIFO`, a preemptor that finds no candidates waits as inadmissible.
Kueue retries inadmissible Workloads after events such as a Workload finishing or a priority change.
A label change on a Workload with quota reserved is not one of these events today.
So when a candidate saves a checkpoint and its label drops into a tier, the preemptor would keep waiting.

When the feature gate is on, and the label of a Workload with quota reserved is added, decreases or is removed,
Kueue requeues the inadmissible Workloads of its ClusterQueue and cohort tree, as it does for a priority change.
It does this only when the ClusterQueue, or a ClusterQueue in its cohort tree, uses a PreemptionConfig with a `numericLabels` entry on this key.
An added label can enter a tier whose selector has no `fallbackValue`.
A removed label can enter a tier whose `fallbackValue` is at or below its `maxValue`.
An increase can add a candidate only to a selector with a `minValue` on this key.
Such a selector picks the TrainJobs with the most to lose, so Kueue does not requeue on an increase.
Labels are added about once per admission,
so the requeues follow the checkpoint rate, not the refresh rate.
`StrictFIFO` ClusterQueues are not affected, because they requeue the preemptor at once.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Prerequisite testing updates

None.

#### Unit tests

- `pkg/controller/jobs/trainjob`: `2026-12-04` - `71.1%`.
  The value, including the rounding at exact multiples of the period, the margin, the quota reservation time,
  a `lastUpdatedTime` in the future, the next refresh time and the `int32` clamp.
  When the label is written, skipped, refreshed and removed, with and without the opt-in annotation.
  No label on a Workload with a MultiKueue admission check or the MultiKueue origin label.
- `pkg/controller/jobframework`: `2026-12-04` - `71.6%`.
  The key is not copied by `labelKeysToCopy`.
- `pkg/controller/core`: `2026-12-04` - `75.7%`.
  An addition, a decrease or a removal of the label requeues inadmissible Workloads, and an increase does not.
  No requeue when no PreemptionConfig in the cohort tree uses the key.

#### Integration tests

The tests give the TrainJob reconciler a fake clock with `jobframework.WithClock`,
so a candidate can pass a threshold without waiting.

- A TrainJob that opts in and reports `trainerStatus` gets the label once it has quota reserved, and the label is refreshed.
- A TrainJob without the opt-in annotation gets no label.
- A newer `lastUpdatedTime` lowers the label at once.
- Eviction removes the label.
- With the PreemptionConfig of Story 1, Kueue preempts the TrainJob below the threshold and keeps the one above it.
- With a PreemptionConfig whose only rule has `maxValue: 660` and no `fallbackValue`, a preemptor waits while every candidate is above 660.
  One candidate reports a newer `lastUpdatedTime`.
  Kueue preempts that candidate with no other event, and admits the preemptor after the eviction.
- The same, where the candidate had no label and gets its first one.

#### e2e tests

For Alpha, the integration tests cover the behavior with a `trainerStatus` that the test sets.
An e2e test needs Trainer with `TrainJobStatus` on,
which is off by default in Trainer v2.4.0, the version Kueue uses.
For Beta, one test with Trainer's `TrainJobStatus` feature gate on,
where a TrainJob reports status and is preempted by the PreemptionConfig of Story 1.

### Graduation Criteria

#### Alpha

- The feature gate, the label, the unit and integration tests and the documentation.

#### Beta

- Read a checkpoint timestamp from `trainerStatus` when Trainer provides one.
- Support MultiKueue.
- Measure the write load and the requeue rate in the scheduling performance test.
- Decide whether the refresh period is configurable.
- The e2e test.

## Implementation History

- 2026-11-15: [#18825](https://github.com/kubernetes-sigs/kueue/issues/18825) opened.
- 2026-11-25: The Kubeflow Trainer community call suggested a small KEP.
- 2026-11-30: First draft.

## Drawbacks

- The value changes with time, so a static label needs periodic writes.
- In this phase, the value relies on a convention about `lastUpdatedTime`.
- The TrainJob's own pods set `lastUpdatedTime`, so the label is cooperative input.

## Alternatives

### GPU-seconds

Rejected in [Seconds, not GPU-seconds](#seconds-not-gpu-seconds).
An admin who wants to limit job size can add a second `numericLabels` entry.
Entries are joined with AND, so the entry caps the accelerator count rather than weighing it.
It reads a label that the user sets on the TrainJob and lists in `labelKeysToCopy`.

### A label on the TrainJob, copied by `labelKeysToCopy`

Rejected because `labelKeysToCopy` copies only when Kueue creates the Workload,
and because users and GitOps tools own the TrainJob's labels.

### A checkpoint timestamp and a time constraint in PreemptionConfig

Kueue writes the checkpoint time on the Workload only when it changes,
and PreemptionConfig gets a time constraint such as "seconds since the checkpoint",
evaluated with the scheduler's clock.
This writes once per checkpoint, is exact when Kueue decides,
and reuses the retry time that the existing time constraints compute.
It needs a Workload field and a PreemptionConfig API change, so it is larger than this phase.
It is a candidate for the phase that adds a checkpoint timestamp to Trainer.

### A status field on the Workload instead of a label

`numericLabels` reads labels only, so this needs a PreemptionConfig API change.

### A priority boost from the TrainJob controller

The TrainJob controller could set `spec.priorityBoost` from the lost work.
Rejected because the boost also changes queue order and preemption eligibility,
and because two writers of the boost overwrite each other,
and the `kueue-priority-booster` may already write it.

### An external controller

This works today, but every user builds it,
and Kueue's TrainJob integration already watches the TrainJob.

### Write the label on every status update

Rejected because scripts can update the status every few seconds.

### Write the label only when it crosses a configured threshold

Kueue could read the thresholds from the PreemptionConfigs that use the key,
and write only when the value crosses one.
This cuts writes, but couples the TrainJob integration to the preemption configuration.
It can be an optimization later.
