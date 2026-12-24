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
    - [A job does not report its checkpoints and is preempted after its peers](#a-job-does-not-report-its-checkpoints-and-is-preempted-after-its-peers)
    - [A job reports very often and generates controller load](#a-job-reports-very-often-and-generates-controller-load)
    - [Clock skew between job nodes and <code>kueue-controller-manager</code>](#clock-skew-between-job-nodes-and-kueue-controller-manager)
    - [A user changes the recorded checkpoint time or sets the reserved label](#a-user-changes-the-recorded-checkpoint-time-or-sets-the-reserved-label)
- [Design Details](#design-details)
  - [Terminology](#terminology)
  - [API](#api)
  - [Unsaved-seconds calculation](#unsaved-seconds-calculation)
    - [Seconds, not accelerator-seconds](#seconds-not-accelerator-seconds)
  - [Validation](#validation)
  - [Handling](#handling)
  - [Waking a waiting preemptor](#waking-a-waiting-preemptor)
  - [Interactions](#interactions)
  - [Integrations](#integrations)
    - [Kubeflow TrainJob (Alpha)](#kubeflow-trainjob-alpha)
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
  - [Store the checkpoint time in a Workload label](#store-the-checkpoint-time-in-a-workload-label)
  - [A <code>sinceLastCheckpoint</code> time constraint in <code>PreemptionConfig</code>](#a-sincelastcheckpoint-time-constraint-in-preemptionconfig)
  - [Periodically rewrite <code>kueue.x-k8s.io/unsaved-seconds</code> on the Workload](#periodically-rewrite-kueuex-k8siounsaved-seconds-on-the-workload)
  - [A priority boost from <code>kueue-controller-manager</code>](#a-priority-boost-from-kueue-controller-manager)
  - [An external controller](#an-external-controller)
<!-- /toc -->

## Summary

Kueue records in the Workload status when an opted-in job last saved a checkpoint.
During configurable preemption evaluation, it computes in memory how many seconds of work the Workload would lose if preempted now.
Administrators use `PreemptionConfig` selectors ([KEP-13396](../13396-configurable-preemptions/README.md)) to prefer preemption victims that lose the least unsaved work, without periodic API server writes.

## Motivation

Currently, Kueue chooses preemption victims by priority, fair sharing, and admission recency.
It ignores how much unsaved progress a preemption discards.
A training job that saved a checkpoint 30 seconds ago and one that saved 3 hours ago look the same to Kueue.

`PreemptionConfig` already filters candidates by numeric Workload labels.
What is missing is a shared Kueue contract that records a job integration's checkpoint time once per save and evaluates the unsaved duration at preemption time without rewriting the Workload on a timer.
Without built-in support, each platform team builds a custom controller to sync job status into Workload labels and accepts continuous API server write load.

Using checkpoint recency in victim selection goes back to [#477](https://github.com/kubernetes-sigs/kueue/issues/477), and [#18825](https://github.com/kubernetes-sigs/kueue/issues/18825) proposes a first phase starting with Kubeflow `TrainJob`.

### Goals

- Define a shared job-integration contract for checkpoint-aware preemption, with Kubeflow `TrainJob` as the first supported integration.
- Expose the unsaved duration of an opted-in Workload to `PreemptionConfig` candidate selectors without adding new `PreemptionConfig` CRD fields.
- Write to the Workload only when a job's recorded checkpoint time changes or is cleared, with no periodic writes.
- Wake a waiting preemptor when a candidate's recorded checkpoint time changes.

### Non-Goals

- Order candidates within a tier by unsaved duration; numeric ordering belongs to [Configurable Candidate Ordering](../13396-configurable-preemptions/FUTURE_WORK.md#configurable-candidate-ordering).
- Trigger an on-demand checkpoint before Kueue evicts a victim (for example [kubeflow/trainer#2777](https://github.com/kubeflow/trainer/issues/2777)).
- Add a checkpoint timestamp field to upstream job APIs such as Kubeflow Trainer.
- Support job integrations other than Kubeflow `TrainJob`, `MultiKueue`, or `ConcurrentAdmission` in the initial stage (see [Graduation Criteria](#graduation-criteria)).
- Define a built-in preemption cost policy inside Kueue; Kueue exposes the observed unsaved duration, and the administrator's `PreemptionConfig` defines the policy.

## Proposal

A supported job opts in to checkpoint-aware preemption with the job annotation `kueue.x-k8s.io/checkpoint-aware-preemption: "true"`.
When the job reports a checkpoint during its current quota reservation, Kueue records the time in the Workload field `status.lastCheckpointTime`.
`PreemptionConfig` selectors read the unsaved duration as the virtual label `kueue.x-k8s.io/unsaved-seconds`, so jobs with recent checkpoints are preempted before jobs with hours of unsaved work.

### User Stories

#### Story 1: preempting a job with hours of unsaved training loses more work than preempting one that just saved

A platform team runs fine-tuning `TrainJob` workloads in `training-cq` (using Kueue's default `Never` classical preemption policies).
Each training script reports status right after saving a checkpoint, and the `TrainJob` opts in.
When a higher-priority `TrainJob` arrives and quota is full, the administrator wants Kueue to preempt lower-priority workloads with at most 10 minutes of unsaved work first, and fall back to older lower-priority workloads only if needed.

Prerequisites and non-default settings required by this story:
- Existing `ClusterTrainingRuntime` `torch-distributed`, `ResourceFlavor` `gpu-flavor`, and `LocalQueue` `training-lq` targeting `training-cq`.
- Kueue `ConfigurablePreemptions` and `CheckpointAwarePreemption` feature gates enabled, with the `PreemptionConfig` CRD installed.
- Kubeflow Trainer `TrainJobStatus` feature gate enabled. It is off by default through v2.4.0, and on by default from v2.5, which is not released yet (see [Kubeflow TrainJob](#kubeflow-trainjob-alpha)).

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
Its Workload has that time in `status.lastCheckpointTime`, and the scheduler in `kueue-controller-manager` evaluates `kueue.x-k8s.io/unsaved-seconds: "100"` in memory.
The `Always` tier selects `fine-tune-a` (`100 <= 600`) ahead of a peer `TrainJob` that saved 2 hours ago (`7200 > 600`).
`fallbackValue: 0` places Workloads without a recorded checkpoint in the first tier, so jobs gain nothing by omitting the opt-in annotation or never reporting status.
The `InsufficientQuota` tier has no `kueue.x-k8s.io/unsaved-seconds` constraint, so jobs past 600 seconds remain preemptible when the first tier does not free enough quota.

### Notes/Constraints/Caveats

- **No time-based retry on `minValue` or exact-value `labelSelector`.** A rule that sets `minValue` or an exact-value `labelSelector` match on `kueue.x-k8s.io/unsaved-seconds` does not schedule a timer to retry an inadmissible preemptor as time passes, unlike a `timeConstraints` rule.
- **Cross-cohort `AnyClusterQueue` rules.** Checkpoint updates requeue inadmissible Workloads in the candidate's `ClusterQueue` and cohort tree, matching priority-change wake-ups; inadmissible Workloads in unrelated cohorts using `scope: AnyClusterQueue` are not woken by a checkpoint alone.

### Risks and Mitigations

#### A job's status timestamp updates on non-checkpoint progress

Kubeflow Trainer documents `status.trainerStatus.lastUpdatedTime` as the time runtime status was observed.
Some integrations, such as Hugging Face Transformers, report status on every logging step rather than only after checkpoints.
If Kueue treated every `TrainJob` update as a checkpoint, such jobs would keep `unsaved-seconds` near `0` and be preempted first while losing hours of work.
Therefore Kueue records a checkpoint time only for jobs that opt in.
When Kubeflow Trainer provides a dedicated checkpoint timestamp field, Kueue can read it instead.

#### A job does not report its checkpoints and is preempted after its peers

Kueue cannot tell a missing report from a missing checkpoint.
When a job saves a checkpoint without reporting it, Kueue still counts the saved work as unsaved.
This happens by mistake, when the reporting breaks or the script does not call the status API.
It also happens on purpose, when a user reports once and then stops so that the job looks expensive to preempt ([#477](https://github.com/kubernetes-sigs/kueue/issues/477)).
With the configuration of Story 1:
- A job that reported once in the current quota reservation and then stopped leaves the first tier after 600 seconds.
  It stays preemptible in the last tier, but peers that keep reporting, or that never opted in, are preempted before it, even if they have a higher priority than that job.
- A job that never reported in the current quota reservation stays in the first tier through `fallbackValue: 0`, even if it has hours of unsaved work.

Mitigation:
- Keep a last tier without any constraint on `kueue.x-k8s.io/unsaved-seconds`, as in Story 1, so a missing report delays the preemption of a job but does not prevent it.
  If every tier sets `maxValue`, a job that stopped reporting can block a higher-priority Workload.
- To stop sparing jobs that claim very old unsaved work, add a second `candidateSelectors` entry to the `Always` rule, with the same `scope` and `priority`, and `minValue: 14400` (4 hours) on `kueue.x-k8s.io/unsaved-seconds`.
  Several selectors in one rule form a union, so this entry returns such jobs to the first tier.
  Set `minValue` above the longest checkpoint interval expected in the queue, because an honest job past it also loses its protection.
  Story 1 omits this entry because its goal is to spare jobs with hours of unsaved work.
- A job cannot claim more unsaved work than the time since its quota reservation, because Kueue ignores earlier checkpoint times.
- `status.lastCheckpointTime` shows the last report, so users and administrators can find jobs that stopped reporting.
- Administrators who do not trust self-reported timestamps in a shared queue should not use `kueue.x-k8s.io/unsaved-seconds` in an `Always` rule.

#### A job reports very often and generates controller load

A user who opts in can send distinct timestamps repeatedly.
Each one triggers a Workload status write and can requeue the inadmissible Workloads of the cohort.
`kueue-controller-manager` skips the write when the checkpoint time is unchanged, and batches the requeues per root cohort over `inadmissibleWorkloadRequeuer.batchPeriod` (default `1s`).

#### Clock skew between job nodes and `kueue-controller-manager`

A Pod clock ahead of `kueue-controller-manager` produces `unsaved-seconds: "0"` until the scheduler clock catches up, and understates unsaved work by up to that skew afterward.
It can also make a checkpoint from just before an eviction count for the next quota reservation.
A Pod clock behind `kueue-controller-manager` makes checkpoints count as earlier than the quota reservation until the Pod clock passes it, and thereafter raises `unsaved-seconds` by up to the skew (capped at the elapsed time since quota reservation).

#### A user changes the recorded checkpoint time or sets the reserved label

Kueue's Workload editor ClusterRole can patch Workloads but only read `workloads/status`, so it does not allow changing `status.lastCheckpointTime`.
Only a subject that can write `workloads/status` can change it, like the rest of the Workload status.
This protects the recorded value, not the report, which still comes from the job's own Pods.
Kueue never copies `kueue.x-k8s.io/unsaved-seconds` from a job or Pod into a Workload, and the scheduler ignores a value set on the Workload (see [Unsaved-seconds calculation](#unsaved-seconds-calculation)).

## Design Details

### Terminology

- **Reported checkpoint time**: the non-zero checkpoint time that a Kueue job integration reads from the job status.
- **Recorded checkpoint time**: the value of `status.lastCheckpointTime` on the Workload.
- **`quotaReservedTime`**: the `lastTransitionTime` of the Workload's `QuotaReserved` condition while its status is `True`.
- **Eligible Workload**: a Workload with `QuotaReserved=True` that is not `Evicted` or `Finished`, has no MultiKueue admission check and no `kueue.x-k8s.io/multikueue-origin` label, and is not a `ConcurrentAdmission` parent or Variant.
- **Virtual `unsaved-seconds` label**: the in-memory label `kueue.x-k8s.io/unsaved-seconds`, computed during `PreemptionConfig` evaluation and never written to the API server.
- **Tier**: the preemption candidates yielded for one `PreemptionConfig` activation trigger (`Always`, `InsufficientQuota`, or `QuotaFeasibleAndInsufficientTopology`).

### API

```go
type WorkloadStatus struct {
	// lastCheckpointTime is the time of the last checkpoint that the job reported
	// during the current quota reservation of the Workload, with one-second precision.
	// Kueue sets this field for jobs that opt in with the
	// kueue.x-k8s.io/checkpoint-aware-preemption annotation, and clears it when the
	// Workload releases its quota after an eviction, or when the job opts out.
	// If unset, Kueue has no checkpoint time for the current quota reservation.
	// This field should not be set by the users.
	// Requires enabling the CheckpointAwarePreemption feature gate.
	//
	// +optional
	LastCheckpointTime *metav1.Time `json:"lastCheckpointTime,omitempty"`
}

const (
	// CheckpointAwarePreemptionAnnotation opts a supported job in when set to "true".
	// When unset or "false", Kueue does not record checkpoint times for the job.
	CheckpointAwarePreemptionAnnotation = "kueue.x-k8s.io/checkpoint-aware-preemption"

	// UnsavedSecondsLabel is the in-memory Workload label with the seconds since
	// status.lastCheckpointTime, for PreemptionConfig candidate selectors.
	// Never persisted on the Workload.
	UnsavedSecondsLabel = "kueue.x-k8s.io/unsaved-seconds"
)
```

The Workload CRD gets this one optional status field; the `PreemptionConfig` CRD gets no new field.
The API comments and documentation of `PreemptionConfig` `numericLabels` and `labelSelector`, and of `Configuration` `integrations.labelKeysToCopy`, are updated.

### Unsaved-seconds calculation

All times are compared in whole seconds.
A checkpoint time belongs to the current quota reservation only when it is later than `quotaReservedTime`.
An earlier or equal time counts as no checkpoint, both when Kueue records it and when the scheduler evaluates it.

When `CheckpointAwarePreemption` is enabled and the scheduler in `kueue-controller-manager` evaluates a `PreemptionConfig` rule:
- It ignores any `kueue.x-k8s.io/unsaved-seconds` label set on the preemptor or candidate Workload object.
  A preemptor has no active quota reservation, so it uses `fallbackValue` when `numericLabels.comparison` is configured.
- An eligible candidate whose `status.lastCheckpointTime` is later than `quotaReservedTime` gets the virtual label, visible to both `numericLabels` and `labelSelector`.
  Its value is `now - status.lastCheckpointTime` in seconds, where `now` is the scheduler clock, limited to the range from 0 to 2147483647.
- An evicted candidate that still holds quota satisfies any constraint on `kueue.x-k8s.io/unsaved-seconds`.
  The preemptor is evaluated again while its victim's Pods stop, and a victim that no longer matched the rule would make it choose another one.
- Any other candidate has no `kueue.x-k8s.io/unsaved-seconds`, so `numericLabels` applies `fallbackValue` if configured.
- Kueue never adds the virtual label to the cached Workload, API patches, events, or `status.schedulingStats`.

#### Seconds, not accelerator-seconds

[#18825](https://github.com/kubernetes-sigs/kueue/issues/18825) originally suggested GPU-seconds (unsaved seconds multiplied by requested GPUs).
This KEP exposes seconds instead:
- A preemptor requires a fixed quota target `Q`. Every victim frees its accelerators and loses its unsaved seconds on each accelerator freed, so lost work per accelerator freed equals the victim's unsaved seconds.
- A seconds threshold `T` bounds lost work at `T` per accelerator freed (up to single-victim overshoot beyond `Q`), regardless of job size.
- A GPU-seconds threshold bounds lost work per victim instead: to free 64 GPUs under a 4,800 GPU-second threshold (10 minutes on 8 GPUs), a 64-GPU job that saved 80 seconds ago (`5,120`) is excluded while sixty-four 1-GPU jobs that saved 79 minutes ago (`4,740` each) are evicted, losing `303,360` GPU-seconds (`59x` more work). With `maxValue: 600` seconds, the 64-GPU job is selected and the 1-GPU jobs are spared.
- Seconds also require no list of accelerator resource names. To also cap victim size, an administrator can add a second `numericLabels` entry (joined with logical AND) that reads a job-size label copied via `integrations.labelKeysToCopy`.

### Validation

- The `CheckpointAwarePreemption` feature gate (Alpha, disabled by default) depends on `ConfigurablePreemptions`.
- Only when `CheckpointAwarePreemption` is enabled, the admission webhooks of `kueue-controller-manager` validate `kueue.x-k8s.io/checkpoint-aware-preemption` on every Workload-owning resource (including `Deployment`, `StatefulSet`, `LeaderWorkerSet`, and `DisaggregatedSet`, and in the `Pod` webhook only for standalone Pods and Pod groups rather than Pods owned by a Kueue-managed parent):
  - Checked on create, when an unmanaged object becomes managed by Kueue, or when an update changes the annotation value. Updates that leave the annotation unchanged skip this check, so enabling the gate never blocks unrelated updates such as suspension or finalizer removal.
  - Accepted values: `"true"` on a supported job integration (`TrainJob` in Alpha), `"false"`, or absent.
  - Rejected values: any value other than `"true"` or `"false"`, and `"true"` on an integration that does not support checkpoint-aware preemption in Alpha.
  - Resources managed via `integrations.externalFrameworks` have no Kueue webhook; `kueue-controller-manager` ignores the annotation on them.
- `kueue.x-k8s.io/checkpoint-aware-preemption` is mutable on supported jobs so an operator or user can opt out a running job whose status updates fire on logging steps rather than checkpoints without restarting it.
- `kueue-controller-manager` always excludes `kueue.x-k8s.io/unsaved-seconds` from label copying (`integrations.labelKeysToCopy` and Workload `metrics.customLabels` sources), like Kueue's other non-inheritable Workload labels.
- `status.lastCheckpointTime` needs no webhook check; the CRD schema accepts only a date-time value.

### Handling

When `CheckpointAwarePreemption` is enabled, shared job reconciliation in `kueue-controller-manager` sets `status.lastCheckpointTime` of an eligible Workload to the reported checkpoint time.
The integration must support checkpoint-aware preemption, the job must carry `kueue.x-k8s.io/checkpoint-aware-preemption: "true"`, and the reported time must be later than `quotaReservedTime`.

| Event | `status.lastCheckpointTime` |
|---|---|
| The reported time changes | Updated, also when the new time is older. An unchanged time causes no write. |
| The job opts out, or no longer reports a time in the current quota reservation | Cleared. |
| Eviction | No longer updated, then cleared once the Workload releases its quota. |
| The job finishes | Left unchanged. A finished Workload is not a preemption candidate. |
| Readmission | Unset until the job reports a time later than the new `quotaReservedTime`. A value not cleared yet is ignored unless it is later than the new `quotaReservedTime`. |
| Feature gate disabled | Left unchanged and unused. Selectors on `kueue.x-k8s.io/unsaved-seconds` then read only a label set on the Workload object, so administrators should remove them first. After the gate is enabled again, the next reconcile of an unfinished Workload updates or clears the field. |

Kueue emits no condition or event when an opted-in job has not reported a checkpoint, for example when Trainer's `TrainJobStatus` gate is off; the user sees that `status.lastCheckpointTime` is unset.
A Workload preempted by a `PreemptionConfig` rule gets Kueue's standard `Preempted` and `Evicted` conditions, events, and `status.schedulingStats.evictions` entry.

Several controllers write the Workload status, with Server-Side Apply by default, or with merge patches when `WorkloadRequestUseMergePatch` is enabled.
In both modes, a write of `status.lastCheckpointTime` must not change other status fields, and other writers must not clear it.
With Server-Side Apply, a dedicated field manager owns the field, as for `status.reclaimablePods`.
Clearing must also work if the field was written before `WorkloadRequestUseMergePatch` was switched.

### Waking a waiting preemptor

Under `BestEffortFIFO`, a preemptor that finds no eligible candidates waits in the inadmissible queue until a cluster event retries it.
Currently, only some changes to an admitted Workload retry it, such as a change of priority or reclaimable Pods.
When `CheckpointAwarePreemption` is enabled and `status.lastCheckpointTime` of a Workload with quota reserved is set, changed, or cleared, `kueue-controller-manager` requeues the inadmissible Workloads of its `ClusterQueue` and cohort tree.
It does so only if a `ClusterQueue` in that tree references a `PreemptionConfig` whose `numericLabels` or `labelSelector` uses `kueue.x-k8s.io/unsaved-seconds`.
`StrictFIFO` `ClusterQueue`s already retry the head preemptor immediately.

### Interactions

| Feature | Interaction |
|---|---|
| `ConfigurablePreemptions` ([KEP-13396](../13396-configurable-preemptions/README.md)) | Required dependency of `CheckpointAwarePreemption`. Amends KEP-13396 so `numericLabels` and candidate `labelSelector` also evaluate Kueue-computed virtual Workload labels, updating the `PreemptionConfig` and `labelKeysToCopy` field comments and configurable-preemption documentation. |
| Classical and Fair Sharing preemption | Evaluated before `PreemptionConfig` rules in Alpha ([KEP-13396](../13396-configurable-preemptions/README.md)); keep `ClusterQueue.spec.preemption` policies at `Never` (including on cohort peers that can reclaim from the queue) when checkpoint age should govern all preemptions. |
| `ConfigurablePreemptionLimits` ([KEP-16925](../16925-preemption-limits/README.md)) | No change. |
| `PartialPreemption` ([KEP-975](../975-partial-preemption/README.md)) | Independent; in Alpha, candidates selected by `PreemptionConfig` rules are evicted whole. |
| `PriorityBoost` ([KEP-7990](../7990-priority-boost/README.md)) | Candidate `priority` selectors honor `Base` or `Boosted`; within-tier ordering continues to use effective priority when `PriorityBoost` is enabled. |
| `MultiKueue` ([KEP-693](../693-multikueue/README.md)) | Not supported in Alpha. Manager `trainerStatus` is a lagging copy from the worker, so Kueue neither records checkpoint times nor computes `unsaved-seconds` for manager and worker Workloads (`fallbackValue` applies). Tracked for Beta. |
| `ConcurrentAdmission` ([KEP-8691](../8691-concurrent-admission/README.md)) | Not supported in Alpha. Kueue neither records checkpoint times nor computes `unsaved-seconds` for parent and Variant Workloads (`fallbackValue` applies). Tracked for Beta. |
| `WorkloadRequestUseMergePatch` | Supported in both states (see [Handling](#handling)). |
| `integrations.labelKeysToCopy` and `metrics.customLabels` | `kueue.x-k8s.io/unsaved-seconds` is excluded from label copying (see [Validation](#validation)); `Workload` and custom-metric documentation pages list it alongside Kueue's existing non-inheritable labels. |

### Integrations

To support checkpoint-aware preemption, a Kueue job integration:
1. Reads the latest non-zero checkpoint time from the job status, or reports none.
2. Registers the integration's GroupVersionKind as supporting `kueue.x-k8s.io/checkpoint-aware-preemption: "true"` in Kueue's shared webhook validator.

#### Kubeflow TrainJob (Alpha)

- **Timestamp source:** `status.trainerStatus.lastUpdatedTime` of the `trainer.kubeflow.org/v1alpha1` `TrainJob`, when `status.trainerStatus` is non-nil and `lastUpdatedTime` is non-zero.
- **External maturity:** `status.trainerStatus` requires Kubeflow Trainer's `TrainJobStatus` feature gate.
  The gate is Alpha and disabled by default through Trainer v2.4.0, which Kueue currently imports.
  It is Beta and enabled by default from Trainer v2.5 ([kubeflow/trainer#4516](https://github.com/kubeflow/trainer/pull/4516)), which is not released yet.
  No other Kueue job integration exposes a runtime status timestamp upstream today.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Prerequisite testing updates

None.

#### Unit tests

- Shared job framework reconciliation and validation (`2026-12-14` - `72.5%`):
  Setting, updating, skipping, and clearing `status.lastCheckpointTime` across opt-in values (`"true"`, `"false"`, absent), missing or pre-reservation timestamps, no updates after `Evicted=True`, quota release, MultiKueue manager/worker Workloads, `ConcurrentAdmission` parent/Variant Workloads, and gate off.
  In both states of `WorkloadRequestUseMergePatch`: other status writers keep `status.lastCheckpointTime`, setting or clearing it keeps their fields, and clearing works after the gate is switched.
  Shared annotation validation accepting `"true"` on supported integrations and `"false"`, rejecting invalid values and unsupported integrations when `CheckpointAwarePreemption` is enabled, skipping unchanged values on update, and ignoring the annotation when the gate is disabled.
  Excluding `kueue.x-k8s.io/unsaved-seconds` from `labelKeysToCopy` and `customLabels`.
- Kubeflow `TrainJob` integration (`2026-12-14` - `72.9%`):
  Extracting `status.trainerStatus.lastUpdatedTime` (nil `trainerStatus`, zero `lastUpdatedTime`, non-zero `lastUpdatedTime`) and skipping unchanged annotations during `TrainJob` updates.
- Standalone Pod and workload-owning integration webhooks (`Pod` `85.5%`, `Deployment` `80.9%`, `StatefulSet` `84.6%`, `LeaderWorkerSet` `84.4%`, `DisaggregatedSet` `85.3%` as of `2026-12-14`):
  Rejecting `"true"` on unsupported Workload-owning resources while ignoring Pods owned by a Kueue-managed parent.
- Configurable preemption evaluator (`2026-12-14` - `96.1%`):
  Deriving virtual `kueue.x-k8s.io/unsaved-seconds` in `numericLabels` and candidate `labelSelector`, unset or pre-reservation `status.lastCheckpointTime`, a future time clamped to `now`, `int32` saturation, constraints satisfied by evicted candidates that still hold quota, MultiKueue, and `ConcurrentAdmission` exclusion, ignoring `kueue.x-k8s.io/unsaved-seconds` set on candidate and preemptor objects, leaving the cached `Workload` unmutated, and gate off.
- Core Workload reconciliation (`2026-12-14` - `76.3%`):
  Requeuing inadmissible Workloads when `status.lastCheckpointTime` is set, changed, or cleared while a cohort `PreemptionConfig` uses `kueue.x-k8s.io/unsaved-seconds`, and skipping requeues otherwise.

#### Integration tests

- An opted-in `TrainJob` reporting `trainerStatus.lastUpdatedTime` strictly after quota reservation gets `status.lastCheckpointTime` with no periodic rewrites; opting out (`"false"` or removal) or releasing quota after an eviction clears it, and readmission leaves it unset until the next report.
- Setting `"true"` on an unsupported Workload-owning resource (such as `batch/v1` `Job` or `Deployment`) is rejected when `CheckpointAwarePreemption` is enabled, while child Pods created by a parent controller are admitted.
- With Story 1's `PreemptionConfig` (using a short `maxValue` threshold or shared fake clock across the scheduler and reconcilers in `kueue-controller-manager`), Kueue preempts the `TrainJob` within `maxValue` and spares the one past `maxValue` without any Workload write as time passes.
  When the first tier does not free enough quota, the last tier preempts a `TrainJob` that stopped reporting.
- With a `PreemptionConfig` whose rule sets `maxValue` (or `minValue`) and no `fallbackValue`, a preemptor waits inadmissible until a candidate's `status.lastCheckpointTime` is set or updated to match, then wakes and preempts that candidate.
  While the Pods of that candidate stop, the preemptor does not preempt a second one.
- With `CheckpointAwarePreemption` disabled, `kueue-controller-manager` neither sets nor clears `status.lastCheckpointTime`, and synthesizes no virtual `kueue.x-k8s.io/unsaved-seconds` label.

#### e2e tests

Alpha relies on integration tests, because real checkpoint reporting needs training Pods that authenticate to Trainer's status server, and `TrainJobStatus` is off by default in Trainer v2.4.0, which Kueue imports.
For Beta, add an end-to-end test with Trainer v2.5 or later, where a `TrainJob` reports status and is preempted according to Story 1's `PreemptionConfig`.

### Graduation Criteria

#### Alpha

- Feature implemented behind the `CheckpointAwarePreemption` feature gate (disabled by default, depending on `ConfigurablePreemptions`).
- Shared opt-in annotation (`kueue.x-k8s.io/checkpoint-aware-preemption`), `status.lastCheckpointTime` Workload field, in-memory `kueue.x-k8s.io/unsaved-seconds` evaluation, and inadmissible-Workload wake-ups implemented.
- Kubeflow `TrainJob` integration implemented, with unit tests, integration tests, and user documentation.

#### Beta

- `ConfigurablePreemptions` is Beta and enabled by default.
- `CheckpointAwarePreemption` is enabled by default, and all reported bugs are fixed.
- Review `kueue.x-k8s.io/checkpoint-aware-preemption` again as a typed API field based on Alpha feedback.
- Review whether a `timeConstraints` entry in `PreemptionConfig` should read `status.lastCheckpointTime` directly, based on Alpha feedback (see [Alternatives](#a-sincelastcheckpoint-time-constraint-in-preemptionconfig)).
- Waiting preemptors are retried when a candidate reaches `minValue` or an exact-value `labelSelector` match on `kueue.x-k8s.io/unsaved-seconds`, or validation rejects such selectors.
- Checkpoint updates wake waiting preemptors across cohorts for `scope: AnyClusterQueue` rules.
- Provide a shared checkpoint-reporting mechanism usable across applicable job integrations (or documented per-integration support decisions), and adopt Kubeflow Trainer's dedicated checkpoint timestamp if available.
- Support `MultiKueue` and `ConcurrentAdmission`.
- Measure Workload status write rate and cohort requeue rate in the scheduling performance test, and add per-Workload write rate limiting if needed.
- Kueue imports a released Trainer version where `TrainJobStatus` is Beta and enabled by default (v2.5 or later), and the end-to-end test runs in CI with it.

## Implementation History

- 2026-11-15: [#18825](https://github.com/kubernetes-sigs/kueue/issues/18825) opened.
- 2026-11-25: Kubeflow Trainer community call suggested a small KEP for Phase 1.
- 2026-12-09: KEP PR [#20873](https://github.com/kubernetes-sigs/kueue/pull/20873) opened; revised on 2026-12-14 to generalize the integration contract and compute `unsaved-seconds` in memory.
- 2026-12-23: Checkpoint time moved from a Workload label to the `status.lastCheckpointTime` field.

## Drawbacks

- Checkpoint times are cooperative input from the job's own Pods: in Alpha, opted-in scripts must update `status.trainerStatus.lastUpdatedTime` only after saving a checkpoint.
- The Workload shows `status.lastCheckpointTime` but not `kueue.x-k8s.io/unsaved-seconds`, which exists only in memory during `PreemptionConfig` evaluation.
- An Alpha feature adds a field to the `v1beta2` Workload API, and removing the field later needs a new API version.

## Alternatives

### Store the checkpoint time in a Workload label

A label such as `kueue.x-k8s.io/last-checkpoint-time` needs the same one write per checkpoint and no Workload CRD change.
Rejected because:
- A subject with Kueue's Workload editor ClusterRole can change any Workload label, but cannot write the Workload status.
- The time is state that Kueue computes, which belongs in `status`. In a label, it also needs rules to keep users and label copying from setting it.
- Label values cannot contain the `:` of an RFC 3339 time, so the label would need its own encoding.

A label on the job, copied with `integrations.labelKeysToCopy`, does not work either: Kueue copies labels only when it creates the Workload, and users and GitOps tools own the job's labels.

### A `sinceLastCheckpoint` time constraint in `PreemptionConfig`

`timeConstraints` already has `execution` and `sinceCreation`, each with `minSeconds` and `maxSeconds`, and Kueue retries a waiting preemptor when a candidate reaches `minSeconds`.
A `sinceLastCheckpoint` entry could read `status.lastCheckpointTime` directly, without a virtual label.
Deferred because it needs a new `PreemptionConfig` CRD field and a rule for jobs with no recorded checkpoint, which `fallbackValue` handles today.
The cost is that `minValue` has no retry timer in Alpha.
It is reviewed again for [Beta](#beta).

### Periodically rewrite `kueue.x-k8s.io/unsaved-seconds` on the Workload

`kueue-controller-manager` could patch every active Workload once per minute with a rounded `unsaved-seconds` label.
Rejected because 1,000 active jobs generate ~17 Workload API server patches per second just to advance the clock, and `PreemptionConfig` thresholds would need margins for the rounding.

### A priority boost from `kueue-controller-manager`

`kueue-controller-manager` could set `spec.priorityBoost` on the Workload from unsaved work ([KEP-7990](../7990-priority-boost/README.md)).
Rejected because priority boost also alters queue admission order and preemption eligibility, and two writers of `spec.priorityBoost` (`kueue-priority-booster` and checkpoint tracking) would overwrite each other.

### An external controller

Every user would have to deploy and maintain a separate controller per job kind, whereas Kueue's job integrations already watch the managed job resources.
