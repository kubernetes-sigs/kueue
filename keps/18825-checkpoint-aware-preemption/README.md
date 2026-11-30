# KEP-18825: Checkpoint-aware Preemption

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: preempting a job with hours of unsaved training loses more work than preempting one that just saved](#story-1-preempting-a-job-with-hours-of-unsaved-training-loses-more-work-than-preempting-one-that-just-saved)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [A job's status timestamp updates on non-checkpoint progress](#a-jobs-status-timestamp-updates-on-non-checkpoint-progress)
    - [A user sets the opt-in annotation to delay preemption or generate controller load](#a-user-sets-the-opt-in-annotation-to-delay-preemption-or-generate-controller-load)
    - [Clock skew between job nodes and <code>kueue-controller-manager</code>](#clock-skew-between-job-nodes-and-kueue-controller-manager)
    - [Users or GitOps tools set the reserved labels](#users-or-gitops-tools-set-the-reserved-labels)
- [Design Details](#design-details)
  - [Terminology](#terminology)
  - [API](#api)
  - [Stored and virtual label calculation](#stored-and-virtual-label-calculation)
    - [Seconds, not accelerator-seconds](#seconds-not-accelerator-seconds)
  - [Validation](#validation)
  - [Handling](#handling)
  - [Waking a waiting preemptor](#waking-a-waiting-preemptor)
  - [Interactions](#interactions)
  - [Integrations](#integrations)
    - [Kubeflow TrainJob (Alpha)](#kubeflow-trainjob-alpha)
    - [Other job integrations (Beta+)](#other-job-integrations-beta)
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
  - [Periodically rewrite <code>kueue.x-k8s.io/unsaved-seconds</code> on the Workload](#periodically-rewrite-kueuex-k8siounsaved-seconds-on-the-workload)
  - [Timestamp or <code>sinceLastSave</code> constraints in <code>PreemptionConfig</code>](#timestamp-or-sincelastsave-constraints-in-preemptionconfig)
  - [Accelerator-seconds (<code>GPU-seconds</code>)](#accelerator-seconds-gpu-seconds)
  - [A label on the job copied via <code>integrations.labelKeysToCopy</code>](#a-label-on-the-job-copied-via-integrationslabelkeystocopy)
  - [A status field on the Workload alone](#a-status-field-on-the-workload-alone)
  - [A priority boost from <code>kueue-controller-manager</code>](#a-priority-boost-from-kueue-controller-manager)
  - [An external controller](#an-external-controller)
<!-- /toc -->

## Summary

Kueue records when an opted-in job last saved a checkpoint and exposes, in memory during configurable preemption evaluation, how many seconds of work the Workload would lose if preempted now.
Administrators use `PreemptionConfig` selectors ([KEP-13396](../13396-configurable-preemptions/README.md)) to prefer preemption victims that lose the least unsaved work, without periodic API server writes.

## Motivation

Currently, Kueue chooses preemption victims by priority, fair sharing, and admission recency.
It ignores how much unsaved progress a preemption discards.
A training job that saved a checkpoint 30 seconds ago and one that saved 3 hours ago look the same to Kueue.

`PreemptionConfig` already filters candidates by numeric Workload labels.
What is missing is a shared Kueue contract that records a job integration's checkpoint time once per save and evaluates the unsaved duration at preemption time without rewriting Workload labels on a timer.
Without built-in support, each platform team builds a custom controller to sync job status into Workload labels and accepts continuous API server write load.

Using checkpoint recency in victim selection goes back to [#477](https://github.com/kubernetes-sigs/kueue/issues/477), and [#18825](https://github.com/kubernetes-sigs/kueue/issues/18825) proposes a first phase starting with Kubeflow `TrainJob`.

### Goals

- Define a shared job-integration contract for checkpoint-aware preemption, with Kubeflow `TrainJob` as the first supported integration.
- Expose the unsaved duration of an opted-in Workload to `PreemptionConfig` candidate selectors without adding new `PreemptionConfig` CRD fields.
- Update the Workload in the API server only when a job's recorded save timestamp changes or is cleared, with zero periodic clock-refresh writes.
- Wake a waiting preemptor when a candidate's recorded save timestamp changes.

### Non-Goals

- Order candidates within a tier by unsaved duration; numeric ordering belongs to [Configurable Candidate Ordering](../13396-configurable-preemptions/FUTURE_WORK.md#configurable-candidate-ordering).
- Trigger an on-demand checkpoint before Kueue evicts a victim (for example [kubeflow/trainer#2777](https://github.com/kubeflow/trainer/issues/2777)).
- Add a checkpoint timestamp field to upstream job APIs such as Kubeflow Trainer.
- Support job integrations other than Kubeflow `TrainJob`, `MultiKueue`, or `ConcurrentAdmission` in the initial stage (see [Graduation Criteria](#graduation-criteria)).
- Define a built-in preemption cost policy inside Kueue; Kueue exposes the observed unsaved duration, and the administrator's `PreemptionConfig` defines the policy.

## Proposal

A supported job opts in to checkpoint-aware preemption with the job annotation `kueue.x-k8s.io/checkpoint-aware-preemption: "true"`.
When the job saves checkpoints during its current quota reservation, Kueue records the latest save time in the Workload label `kueue.x-k8s.io/last-save-time` and exposes the unsaved duration as the virtual label `kueue.x-k8s.io/unsaved-seconds` to `PreemptionConfig` selectors, so jobs with recent checkpoints are preempted before jobs with hours of unsaved work.

Kubeflow `TrainJob` is the first supported integration.

### User Stories

#### Story 1: preempting a job with hours of unsaved training loses more work than preempting one that just saved

A platform team runs fine-tuning `TrainJob` workloads in `training-cq` (using Kueue's default `Never` classical preemption policies).
Each training script reports status right after saving a checkpoint, and the `TrainJob` opts in.
When a higher-priority `TrainJob` arrives and quota is full, the administrator wants Kueue to preempt lower-priority workloads with at most 10 minutes of unsaved work first, and fall back to older lower-priority workloads only if needed.

Prerequisites and non-default settings required by this story:
- Existing `ClusterTrainingRuntime` `torch-distributed`, `ResourceFlavor` `gpu-flavor`, and `LocalQueue` `training-lq` targeting `training-cq`.
- Kueue `ConfigurablePreemptions` and `CheckpointAwarePreemption` feature gates enabled, with the `PreemptionConfig` CRD installed.
- Kubeflow Trainer `TrainJobStatus` feature gate enabled when running Trainer versions where it is off by default (see [Integrations](#integrations)).

```yaml
apiVersion: trainer.kubeflow.org/v1alpha1
kind: TrainJob
metadata:
  name: fine-tune-a
  labels:
    kueue.x-k8s.io/queue-name: training-lq
  annotations:
    kueue.x-k8s.io/checkpoint-aware-preemption: "true"
spec:
  runtimeRef:
    name: torch-distributed
  trainer:
    resourcesPerNode:
      requests:
        nvidia.com/gpu: "1"
---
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
        maxValue: 600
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
  namespaceSelector: {}
  resourceGroups:
  - coveredResources: ["nvidia.com/gpu"]
    flavors:
    - name: gpu-flavor
      resources:
      - name: nvidia.com/gpu
        nominalQuota: 64
```

`fine-tune-a` saved a checkpoint 100 seconds ago.
Its Workload carries `kueue.x-k8s.io/last-save-time` in the API server, and the scheduler in `kueue-controller-manager` evaluates `kueue.x-k8s.io/unsaved-seconds: "100"` in memory.
The `Always` tier selects `fine-tune-a` (`100 <= 600`) ahead of a peer `TrainJob` that saved 2 hours ago (`7200 > 600`).
`fallbackValue: 0` places Workloads without a current save in the first tier, so jobs gain nothing by omitting the opt-in annotation or never reporting status.
The `InsufficientQuota` tier omits `maxValue` so jobs past 600 seconds remain preemptible when the first tier does not free enough quota.

### Notes/Constraints/Caveats

- **No time-based retry on `minValue` or exact-value `labelSelector`.** Because `kueue.x-k8s.io/unsaved-seconds` is evaluated as a label filter rather than a `timeConstraints` filter, a rule that sets `minValue` or an exact-value `labelSelector` match on `kueue.x-k8s.io/unsaved-seconds` does not schedule a timer to retry an inadmissible preemptor as time passes.
- **Cross-cohort `AnyClusterQueue` rules.** Checkpoint updates requeue inadmissible Workloads in the candidate's `ClusterQueue` and cohort tree, matching priority-change wake-ups; inadmissible Workloads in unrelated cohorts using `scope: AnyClusterQueue` are not woken by a checkpoint alone.
- **Selector choice per key.** `kueue.x-k8s.io/unsaved-seconds` is intended for `numericLabels` (parsed as signed 32-bit integers) and candidate `labelSelector`. `kueue.x-k8s.io/last-save-time` stores a 64-bit Unix timestamp and is intended for `labelSelector` (`Exists` / `DoesNotExist`), because 32-bit `numericLabels` parsing overflows after 2038-01-19.

### Risks and Mitigations

#### A job's status timestamp updates on non-checkpoint progress

Kubeflow Trainer documents `status.trainerStatus.lastUpdatedTime` as the time runtime status was observed.
Some integrations, such as Hugging Face Transformers, report status on every logging step rather than only after checkpoints.
If Kueue treated every `TrainJob` update as a checkpoint, such jobs would keep `unsaved-seconds` near `0` and be preempted first while losing hours of work.

Mitigation:
- In Alpha, `kueue-controller-manager` records `kueue.x-k8s.io/last-save-time` only when the job author sets `kueue.x-k8s.io/checkpoint-aware-preemption: "true"` (see [Handling](#handling)).
- When Kubeflow Trainer provides a dedicated checkpoint timestamp field, Kueue can read it instead.

#### A user sets the opt-in annotation to delay preemption or generate controller load

The job's own Pods report status timestamps, and Kubeflow Trainer stores the timestamp sent by the Pod.
A user who sets `kueue.x-k8s.io/checkpoint-aware-preemption: "true"` can:
1. Report one timestamp and stop reporting, so after `maxValue` elapses the job leaves the earlier tier ([#477](https://github.com/kubernetes-sigs/kueue/issues/477)). Same-queue peers that keep saving checkpoints or do not opt in (`fallbackValue: 0`) are then preempted ahead of that job.
2. Repeatedly write distinct `lastUpdatedTime` values to the job status server, triggering one Workload label patch per status update and cohort inadmissible-Workload notifications.

Mitigation:
- Administrators leave the final `PreemptionConfig` tier without `maxValue`, as in Story 1, so jobs past earlier thresholds cannot block higher-priority workloads when earlier tiers are insufficient; administrators who do not trust self-reported timestamps in a shared queue should not use `kueue.x-k8s.io/unsaved-seconds` in an `Always` rule.
- Pre-reservation timestamps are ignored (see [Stored and virtual label calculation](#stored-and-virtual-label-calculation)), and a job that never reports a current-reservation timestamp stays at `fallbackValue`.
- `kueue-controller-manager` skips Workload patches when the computed `kueue.x-k8s.io/last-save-time` is unchanged (distinct timestamps alone do not enforce a wall-clock rate limit). Inadmissible-Workload notifications are batched per root cohort over `inadmissibleWorkloadRequeuer.batchPeriod` (default `1s`). Beta performance tests measure status-churn load and add per-Workload write rate limiting if needed.

#### Clock skew between job nodes and `kueue-controller-manager`

A Pod clock ahead of `kueue-controller-manager` produces `unsaved-seconds: "0"` until the scheduler clock catches up (see [Stored and virtual label calculation](#stored-and-virtual-label-calculation)), and understates unsaved work by up to that skew afterward.
A Pod clock behind `kueue-controller-manager` treats saves stamped at or before the quota reservation time as pre-reservation until the Pod clock passes it, and thereafter raises `unsaved-seconds` by up to the skew (capped at the elapsed time since quota reservation).

#### Users or GitOps tools set the reserved labels

Users or GitOps controllers might set `kueue.x-k8s.io/last-save-time` or `kueue.x-k8s.io/unsaved-seconds` on a job, Pod, or Workload.

Mitigation:
- Neither key is ever copied from a job or Pod into a Workload (see [Validation](#validation)).
- Shared job reconciliation maintains or removes `kueue.x-k8s.io/last-save-time` across all managed job integrations (see [Handling](#handling)), and while `CheckpointAwarePreemption` is enabled the scheduler ignores any stored `kueue.x-k8s.io/unsaved-seconds` label on both candidates and preemptors (see [Stored and virtual label calculation](#stored-and-virtual-label-calculation)).
- Subjects with RBAC permission to patch `Workload` objects directly (or managing standalone / external-framework Workloads) can set `kueue.x-k8s.io/last-save-time`, which carries the same trust boundary as `Workload.spec.priority`.

## Design Details

### Terminology

- **Checkpoint timestamp**: the non-zero save timestamp currently reported by a Kueue job integration from its job status.
- **`last-save-time`**: the persisted Workload label `kueue.x-k8s.io/last-save-time`, storing a checkpoint timestamp from the Workload's current quota reservation as whole Unix seconds.
- **Virtual `unsaved-seconds` label**: the in-memory label `kueue.x-k8s.io/unsaved-seconds`, synthesized during `PreemptionConfig` evaluation and never written to the API server.
- **Tier**: the preemption candidates yielded for one `PreemptionConfig` activation trigger (`Always`, `InsufficientQuota`, or `QuotaFeasibleAndInsufficientTopology`).

### API

```go
const (
	// CheckpointAwarePreemptionAnnotation is the annotation on a supported job
	// that opts the job in to checkpoint-aware preemption when set to "true".
	// When unset or "false", Kueue does not record checkpoint timestamps for the job.
	CheckpointAwarePreemptionAnnotation = "kueue.x-k8s.io/checkpoint-aware-preemption"

	// LastSaveTimeLabel is the label managed by Kueue on a Workload holding the
	// last checkpoint save time of the current quota reservation as whole Unix
	// seconds (base-10 int64).
	LastSaveTimeLabel = "kueue.x-k8s.io/last-save-time"

	// UnsavedSecondsLabel is the virtual in-memory Workload label exposed to
	// PreemptionConfig candidate selectors holding seconds since LastSaveTimeLabel
	// (base-10 int32, clamped to [0, 2147483647]). Never persisted on the Workload.
	UnsavedSecondsLabel = "kueue.x-k8s.io/unsaved-seconds"
)
```

No CRD fields are added; the API and documentation comments of `PreemptionConfig` `numericLabels`, `labelSelector`, and `Configuration` `integrations.labelKeysToCopy` are updated.

### Stored and virtual label calculation

Let all timestamps be whole Unix seconds:
- `checkpointTime`: the non-zero checkpoint timestamp reported by the job integration.
- `quotaReservedTime`: the `lastTransitionTime` of the Workload's `QuotaReserved` condition while its status is `True`.
- `now`: the clock of the scheduler in `kueue-controller-manager` during `PreemptionConfig` evaluation.

A reported `checkpointTime` belongs to the current quota reservation only when `checkpointTime > quotaReservedTime`.
Timestamps at or before `quotaReservedTime` (including a checkpoint from an earlier reservation evicted and readmitted within the same whole second, or a checkpoint saved in the exact second quota was reserved) are treated as pre-reservation and ignored, matching a freshly admitted job that has not saved yet.
When eligible, `kueue-controller-manager` stores `checkpointTime` as a base-10 64-bit integer in `kueue.x-k8s.io/last-save-time` (avoiding `:` and `+` characters rejected by Kubernetes label validation).

When `CheckpointAwarePreemption` is enabled and the scheduler in `kueue-controller-manager` evaluates a `PreemptionConfig` rule:
- Any `kueue.x-k8s.io/unsaved-seconds` key stored on the preemptor or candidate `Workload` object is stripped from the evaluation label view so stored values cannot spoof the virtual label; a preemptor has no active quota reservation and uses `fallbackValue` when `numericLabels.comparison` is configured.
- A candidate Workload receives the virtual label `kueue.x-k8s.io/unsaved-seconds` (visible to both `numericLabels` and candidate `labelSelector`) when all of the following hold:
  1. `QuotaReserved` is `True` with a non-zero `lastTransitionTime`, `Finished` is not `True`, and `Evicted` is not `True`.
  2. The Workload has no MultiKueue admission check, no `kueue.x-k8s.io/multikueue-origin` label, and is not a `ConcurrentAdmission` parent or Variant Workload.
  3. `kueue.x-k8s.io/last-save-time` parses as a 64-bit integer `lastSaveTime > quotaReservedTime`.
- When those hold, the virtual value is formatted as a base-10 integer:

```text
base           = min(now, lastSaveTime)
unsavedSeconds = min(now - base, 2147483647)
```

- Clamping `base` to `now` keeps `unsavedSeconds` in `[0, 2147483647]` even when a Pod clock or a previous `kueue-controller-manager` leader's clock ran ahead.
- Requiring `lastSaveTime > quotaReservedTime` at evaluation time rejects a pre-eviction label (including same-second eviction and readmission) when the job and `kueue-controller-manager` clocks agree, even if scheduling runs before the next job reconcile clears it.
  A Pod clock running ahead can pass this check and is bounded as described in [Clock skew](#clock-skew-between-job-nodes-and-kueue-controller-manager).
- When any check above fails, the candidate is evaluated without `kueue.x-k8s.io/unsaved-seconds`, so `numericLabels` applies `fallbackValue` if configured.
- The virtual label exists only on the per-evaluation label view; the cached `Workload`, API patches, events, and `status.schedulingStats` are never mutated with `kueue.x-k8s.io/unsaved-seconds`.

#### Seconds, not accelerator-seconds

[#18825](https://github.com/kubernetes-sigs/kueue/issues/18825) originally suggested GPU-seconds (unsaved seconds multiplied by requested GPUs).
This KEP exposes seconds instead:

- A preemptor requires a fixed quota target `Q`. Every victim frees its accelerators and loses its unsaved seconds on each accelerator freed, so lost work per accelerator freed equals the victim's unsaved seconds.
- A seconds threshold `T` bounds lost work at `T` per accelerator freed (up to single-victim overshoot beyond `Q`), regardless of job size.
- A GPU-seconds threshold bounds lost work per victim instead: to free 64 GPUs under a 4,800 GPU-second threshold (10 minutes on 8 GPUs), a 64-GPU job that saved 80 seconds ago (`5,120`) is excluded while sixty-four 1-GPU jobs that saved 79 minutes ago (`4,740` each) are evicted, losing `303,360` GPU-seconds (`59x` more work). With `maxValue: 600` seconds, the 64-GPU job is selected and the 1-GPU jobs are spared.
- Seconds also require no list of accelerator resource names and keep one threshold meaningful across heterogeneous job sizes.

### Validation

- The `CheckpointAwarePreemption` feature gate (Alpha, disabled by default) depends on `ConfigurablePreemptions`.
- When `CheckpointAwarePreemption` is disabled, the admission webhooks of `kueue-controller-manager` do not validate `kueue.x-k8s.io/checkpoint-aware-preemption`.
- When `CheckpointAwarePreemption` is enabled, the admission webhooks of `kueue-controller-manager` validate `kueue.x-k8s.io/checkpoint-aware-preemption` on every Workload-owning resource (including `Deployment`, `StatefulSet`, `LeaderWorkerSet`, and `DisaggregatedSet`, and in the `Pod` webhook only for standalone Pods and Pod groups rather than Pods owned by a Kueue-managed parent):
  - Checked on create, when an unmanaged object becomes managed by Kueue, or when an update changes the annotation value. Updates that leave the annotation unchanged skip this check across all webhooks (including webhooks that share create and update helpers), so enabling the gate never blocks unrelated updates such as suspension or finalizer removal.
  - Accepted values: `"true"` on a supported job integration (`TrainJob` in Alpha), `"false"`, or absent.
  - Rejected values: any value other than `"true"` or `"false"`, and `"true"` on an integration that does not support checkpoint-aware preemption in Alpha.
  - Resources managed via `integrations.externalFrameworks` have no Kueue webhook; `kueue-controller-manager` ignores the annotation on them.
- `kueue.x-k8s.io/checkpoint-aware-preemption` is mutable on supported jobs so an operator or user can opt out a running job whose status updates fire on logging steps rather than checkpoints without restarting it.
- `kueue-controller-manager` unconditionally excludes `kueue.x-k8s.io/last-save-time` and `kueue.x-k8s.io/unsaved-seconds` from label copying (`integrations.labelKeysToCopy` and Workload `metrics.customLabels` sources), matching Kueue's other non-inheritable Workload labels.

### Handling

Shared job reconciliation in `kueue-controller-manager` maintains `kueue.x-k8s.io/last-save-time` across all built-in integrations.
`kueue.x-k8s.io/last-save-time` is set to `checkpointTime` when all of the following hold:
1. `CheckpointAwarePreemption` is enabled.
2. The Workload has `QuotaReserved` set to `True`, `Finished` is not `True`, and `Evicted` is not `True`.
3. The Workload has no MultiKueue admission check, no `kueue.x-k8s.io/multikueue-origin` label, and is not a `ConcurrentAdmission` parent or Variant Workload.
4. The integration supports checkpoint-aware preemption and the job carries `kueue.x-k8s.io/checkpoint-aware-preemption: "true"`.
5. The integration reports a non-zero `checkpointTime > quotaReservedTime`.

User-visible behavior across states:
- **Eligible:** `kueue-controller-manager` sets `kueue.x-k8s.io/last-save-time` to the job's current `checkpointTime` whenever the label is absent or differs (including when a delayed older status report or out-of-band edit differs from current job status). Users see `kueue.x-k8s.io/last-save-time` on the Workload, and when preempted by a `PreemptionConfig` rule they see Kueue's standard `Preempted` / `Evicted` conditions, events, and `status.schedulingStats.evictions` entry.
- **Ineligible while `CheckpointAwarePreemption` is enabled (opted out, unsupported integration, no current-reservation checkpoint timestamp, MultiKueue Workload, `Evicted=True`, or `Finished=True`):** `kueue-controller-manager` writes no label and removes any existing `kueue.x-k8s.io/last-save-time` from the Workload on reconcile. No separate condition or event is emitted when an opted-in job has not reported a checkpoint (for example when Trainer's `TrainJobStatus` gate is off); the absence of `kueue.x-k8s.io/last-save-time` on the Workload is the user-visible state.
- **Feature gate disabled while `kueue.x-k8s.io/last-save-time` is present:** `kueue-controller-manager` stops writing and removing `kueue.x-k8s.io/last-save-time`, and stops synthesizing or stripping `kueue.x-k8s.io/unsaved-seconds` (ordinary stored-label selectors retain their default behavior). Administrators should remove `PreemptionConfig` rules referencing either key before disabling the gate.

### Waking a waiting preemptor

Under `BestEffortFIFO`, a preemptor that finds no eligible candidates waits in the inadmissible queue until a cluster event retries it.
Currently, a label change on an admitted Workload does not retry inadmissible Workloads.

When `CheckpointAwarePreemption` is enabled and a Workload with quota reserved has any change to its stored `kueue.x-k8s.io/last-save-time` value (added, modified, or removed), `kueue-controller-manager` requeues the inadmissible Workloads of the Workload's `ClusterQueue` and cohort tree whenever that `ClusterQueue` or any `ClusterQueue` in its cohort tree references a `PreemptionConfig` whose `numericLabels` or `labelSelector` uses `kueue.x-k8s.io/unsaved-seconds` or `kueue.x-k8s.io/last-save-time`.
`StrictFIFO` `ClusterQueue`s already retry the head preemptor immediately.

### Interactions

| Feature | Interaction |
|---|---|
| `ConfigurablePreemptions` ([KEP-13396](../13396-configurable-preemptions/README.md)) | Required dependency of `CheckpointAwarePreemption`. Amends KEP-13396 so `numericLabels` and candidate `labelSelector` also evaluate Kueue-computed virtual Workload labels, updating the `PreemptionConfig` and `labelKeysToCopy` field comments and configurable-preemption documentation. |
| Classical and Fair Sharing preemption | Evaluated before `PreemptionConfig` rules in Alpha ([KEP-13396](../13396-configurable-preemptions/README.md)); keep `ClusterQueue.spec.preemption` policies at `Never` (including on cohort peers that can reclaim from the queue) when checkpoint age should govern all preemptions. |
| `ConfigurablePreemptionLimits` ([KEP-16925](../16925-preemption-limits/README.md)) | No change. |
| `PartialPreemption` ([KEP-975](../975-partial-preemption/README.md)) | Independent; in Alpha, candidates selected by `PreemptionConfig` rules are evicted whole. |
| `PriorityBoost` ([KEP-7990](../7990-priority-boost/README.md)) | Candidate `priority` selectors honor `Base` or `Boosted`; within-tier ordering continues to use effective priority when `PriorityBoost` is enabled. |
| `MultiKueue` ([KEP-693](../693-multikueue/README.md)) | Not supported in Alpha. Manager `trainerStatus` is a lagging copy from the worker and manager Workload labels are copied on creation, so both label maintenance and virtual-label synthesis exclude manager and worker MultiKueue Workloads. Tracked for Beta. |
| `ConcurrentAdmission` ([KEP-8691](../8691-concurrent-admission/README.md)) | Not supported in Alpha: `kueue-controller-manager` skips label maintenance on `ConcurrentAdmission` parent and Variant Workloads, omits `kueue.x-k8s.io/last-save-time` when creating Variants, and skips virtual-label synthesis on Variants (`fallbackValue` applies). Tracked for Beta. |
| `integrations.labelKeysToCopy` and `metrics.customLabels` | Excluded from label copying (see [Validation](#validation)); `Workload` and custom-metric documentation pages list both keys alongside Kueue's existing non-inheritable labels. |

### Integrations

To support checkpoint-aware preemption, a Kueue job integration:
1. Reports the job's latest non-zero checkpoint timestamp from the job's status (or reports none).
2. Registers the integration's GroupVersionKind as supporting `kueue.x-k8s.io/checkpoint-aware-preemption: "true"` in Kueue's shared webhook validator.

#### Kubeflow TrainJob (Alpha)

- **API:** `trainer.kubeflow.org/v1alpha1` `TrainJob`.
- **Timestamp source:** `status.trainerStatus.lastUpdatedTime` when `status.trainerStatus` is non-nil and `lastUpdatedTime` is non-zero (applicable when a training script reports status after saving a checkpoint).
- **External maturity:** `status.trainerStatus` is gated by Kubeflow Trainer's `TrainJobStatus` feature gate (introduced as Alpha and disabled by default in Trainer v2.2.0 through v2.4.0, which Kueue currently imports; Beta and enabled by default on Trainer master). No other Kueue job integration exposes a runtime status timestamp upstream today.

#### Other job integrations (Beta+)

Remaining batch and ML integrations will reuse the same `kueue.x-k8s.io/checkpoint-aware-preemption` annotation and `kueue.x-k8s.io/last-save-time` Workload label once a shared checkpoint-reporting mechanism or upstream status timestamps are adopted.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Prerequisite testing updates

None.

#### Unit tests

- Shared job framework reconciliation and validation (`2026-12-14` - `72.5%`):
  Writing, updating, skipping, and removing `kueue.x-k8s.io/last-save-time` across opt-in values (`"true"`, `"false"`, absent), missing or pre-reservation timestamps, `Evicted=True`, completion, MultiKueue manager/worker Workloads, `ConcurrentAdmission` parent/Variant Workloads, unsupported integrations, and gate-off preservation.
  Shared annotation validation accepting `"true"` on supported integrations and `"false"`, rejecting invalid values and unsupported integrations when `CheckpointAwarePreemption` is enabled, skipping unchanged values on update, and ignoring the annotation when the gate is disabled.
  Excluding `kueue.x-k8s.io/last-save-time` and `kueue.x-k8s.io/unsaved-seconds` from `labelKeysToCopy` and `customLabels`.
- Kubeflow `TrainJob` integration (`2026-12-14` - `72.9%`):
  Extracting `status.trainerStatus.lastUpdatedTime` (nil `trainerStatus`, zero `lastUpdatedTime`, non-zero `lastUpdatedTime`) and skipping unchanged annotations during `TrainJob` updates.
- Standalone Pod and workload-owning integration webhooks (`Pod` `85.5%`, `Deployment` `80.9%`, `StatefulSet` `84.6%`, `LeaderWorkerSet` `84.4%`, `DisaggregatedSet` `85.3%` as of `2026-12-14`):
  Rejecting `"true"` on unsupported Workload-owning resources while ignoring Pods owned by a Kueue-managed parent.
- Configurable preemption evaluator (`2026-12-14` - `96.1%`):
  Deriving virtual `kueue.x-k8s.io/unsaved-seconds` in `numericLabels` and candidate `labelSelector`, pre-reservation `last-save-time` rejection, future `last-save-time` or `quotaReservedTime` clamped to `now`, `int32` saturation, `Evicted=True`, MultiKueue, and `ConcurrentAdmission` exclusion, stripping stored `kueue.x-k8s.io/unsaved-seconds` on candidates and preemptors, leaving the cached `Workload` unmutated, and gate-off preservation.
- Core Workload reconciliation (`2026-12-14` - `76.3%`):
  Requeuing inadmissible Workloads on any stored-value change to `kueue.x-k8s.io/last-save-time` (addition, update, removal) while a cohort `PreemptionConfig` uses either key, and skipping requeues otherwise.

#### Integration tests

- An opted-in `TrainJob` reporting `trainerStatus.lastUpdatedTime` strictly after quota reservation gets `kueue.x-k8s.io/last-save-time` with no periodic rewrites; opting out (`"false"` or removal) or eviction (`Evicted=True`) removes the label.
- Setting `"true"` on an unsupported Workload-owning resource (such as `batch/v1` `Job` or `Deployment`) is rejected when `CheckpointAwarePreemption` is enabled, while child Pods created by a parent controller are admitted.
- With Story 1's `PreemptionConfig` (using a short `maxValue` threshold or shared fake clock across the scheduler and reconcilers in `kueue-controller-manager`), Kueue preempts the `TrainJob` within `maxValue` and spares the one past `maxValue` without any Workload write as time passes.
- With a `PreemptionConfig` whose rule sets `maxValue` (or `minValue`) and no `fallbackValue`, a preemptor waits inadmissible until a candidate's `kueue.x-k8s.io/last-save-time` is added or updated to match, then wakes and preempts that candidate.
- With `CheckpointAwarePreemption` disabled, `kueue-controller-manager` preserves any existing `kueue.x-k8s.io/last-save-time`, performs no timestamp writes or removals, and synthesizes no virtual `kueue.x-k8s.io/unsaved-seconds` label.

#### e2e tests

Alpha relies on integration tests because end-to-end tests with real checkpoint reporting require enabling `TrainJobStatus` in Kubeflow Trainer (Alpha and off by default in Trainer v2.4.0) and running training Pods that authenticate to Trainer's status server.
For Beta, add an end-to-end test in CI with `TrainJobStatus` enabled where a `TrainJob` reports status and is preempted according to Story 1's `PreemptionConfig`.

### Graduation Criteria

#### Alpha

- Feature implemented behind the `CheckpointAwarePreemption` feature gate (disabled by default, depending on `ConfigurablePreemptions`).
- Shared opt-in annotation (`kueue.x-k8s.io/checkpoint-aware-preemption`), stored `kueue.x-k8s.io/last-save-time` Workload label, in-memory `kueue.x-k8s.io/unsaved-seconds` evaluation, and inadmissible-Workload wake-ups implemented.
- Kubeflow `TrainJob` integration implemented, with unit tests, integration tests, and user documentation.

#### Beta

- `ConfigurablePreemptions` is Beta and enabled by default.
- `CheckpointAwarePreemption` is enabled by default, and all reported bugs are fixed.
- Review `kueue.x-k8s.io/checkpoint-aware-preemption` again as a typed API field based on Alpha feedback.
- Support retry timers when candidates fail `minValue` (or minimum-duration) checkpoint rules, address exact-value `labelSelector` matching on `kueue.x-k8s.io/unsaved-seconds` (via retry timers or restricting virtual-label matching to `numericLabels` and `Exists` / `DoesNotExist`), wake waiting preemptors across cohorts for `scope: AnyClusterQueue` rules, and review whether to expose a `timeConstraints` checkpoint-age field based on Alpha feedback.
- Provide a shared checkpoint-reporting mechanism usable across applicable job integrations (or documented per-integration support decisions), and adopt Kubeflow Trainer's dedicated checkpoint timestamp if available.
- Support `MultiKueue` and `ConcurrentAdmission`.
- Measure Workload patch rate and cohort requeue rate in the scheduling performance test, and add per-Workload write rate limiting if needed.
- End-to-end test running in CI with `TrainJobStatus` enabled.

## Implementation History

- 2026-11-15: [#18825](https://github.com/kubernetes-sigs/kueue/issues/18825) opened.
- 2026-11-25: Kubeflow Trainer community call suggested a small KEP for Phase 1.
- 2026-12-09: KEP PR [#20873](https://github.com/kubernetes-sigs/kueue/pull/20873) opened; revised on 2026-12-14 to generalize the integration contract and compute `unsaved-seconds` in memory from `last-save-time`.

## Drawbacks

- In Alpha, `TrainJob` relies on the convention that opted-in scripts update `status.trainerStatus.lastUpdatedTime` only after saving a checkpoint.
- Checkpoint timestamps are cooperative input from the job's own Pods.
- `kubectl get workload` shows `kueue.x-k8s.io/last-save-time` rather than `kueue.x-k8s.io/unsaved-seconds`, because `kueue.x-k8s.io/unsaved-seconds` exists only in memory during `PreemptionConfig` evaluation.

## Alternatives

### Periodically rewrite `kueue.x-k8s.io/unsaved-seconds` on the Workload

`kueue-controller-manager` could quantize `unsaved-seconds` to a 60-second refresh period (plus a one-period margin) and patch every active Workload once per minute.
Rejected because 1,000 active jobs generate ~17 Workload API server patches per second plus informer reconciles just to advance the clock, and require rounding floors and safety margins in `PreemptionConfig` thresholds.
Storing `kueue.x-k8s.io/last-save-time` once per save and computing `kueue.x-k8s.io/unsaved-seconds` in memory eliminates periodic writes and threshold margins.

### Timestamp or `sinceLastSave` constraints in `PreemptionConfig`

Instead of a virtual `kueue.x-k8s.io/unsaved-seconds` label, `PreemptionConfig` could add a dedicated `timeConstraints` field (or timestamp label operator) evaluated against `kueue.x-k8s.io/last-save-time` or a Workload status field.
Deferred for Alpha because the virtual label works with existing `numericLabels` selectors with zero `PreemptionConfig` CRD schema changes.
Because `kueue.x-k8s.io/last-save-time` already stores the save timestamp, a `timeConstraints` rule (with retry timers for minimum-duration rules) will be re-evaluated for Beta.

### Accelerator-seconds (`GPU-seconds`)

Rejected in [Seconds, not accelerator-seconds](#seconds-not-accelerator-seconds).
An administrator who also wants to cap victim size can add a second `numericLabels` entry (joined with logical AND) reading a job-size label copied via `integrations.labelKeysToCopy`.

### A label on the job copied via `integrations.labelKeysToCopy`

Rejected because `integrations.labelKeysToCopy` copies labels only when Kueue creates the Workload, and because users and GitOps tools own the job's labels.

### A status field on the Workload alone

`numericLabels` reads Workload labels only, so a Workload status field without a virtual label or `PreemptionConfig` API change cannot be selected by existing `PreemptionConfig` rules.

### A priority boost from `kueue-controller-manager`

`kueue-controller-manager` could set `spec.priorityBoost` on the Workload from unsaved work ([KEP-7990](../7990-priority-boost/README.md)).
Rejected because priority boost also alters queue admission order and preemption eligibility, and two writers of `spec.priorityBoost` (`kueue-priority-booster` and checkpoint tracking) would overwrite each other.

### An external controller

Every user would have to deploy and maintain a separate controller per job kind, whereas Kueue's job integrations already watch the managed job resources.
