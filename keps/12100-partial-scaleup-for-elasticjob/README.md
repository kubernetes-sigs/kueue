# KEP-12100: Partial Replica ScaleUp for ElasticJob

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1 (graceful scale up handling)](#story-1-graceful-scale-up-handling)
    - [Story 2 (opportunistic scale up)](#story-2-opportunistic-scale-up)
    - [Story 3 (multi-podset RayJob)](#story-3-multi-podset-rayjob)
    - [Story 4: start an elastic Job with fewer Pods than it requests](#story-4-start-an-elastic-job-with-fewer-pods-than-it-requests)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [Users may set a minimum start count below what the job needs to make progress](#users-may-set-a-minimum-start-count-below-what-the-job-needs-to-make-progress)
- [Design Details](#design-details)
  - [Terminology](#terminology)
  - [Reducer floor and target semantics](#reducer-floor-and-target-semantics)
  - [Enablement](#enablement)
    - [Features](#features)
    - [ElasticJob ScaleUp Annotation](#elasticjob-scaleup-annotation)
    - [Minimum start count annotation](#minimum-start-count-annotation)
      - [API](#api)
      - [Validation](#validation)
      - [Handling](#handling)
  - [Scheduler / Flavorassignment](#scheduler--flavorassignment)
  - [Opportunistic scale up when capacity is freed](#opportunistic-scale-up-when-capacity-is-freed)
    - [WorkloadSlice Name](#workloadslice-name)
    - [StrictFIFO Constraint](#strictfifo-constraint)
    - [Example:  Two-Step Scale Up under Quota Constraints](#example--two-step-scale-up-under-quota-constraints)
      - [Step 1: Scale Up from 5 to 10 (Quota Constraint: 7), partial admission of scale up](#step-1-scale-up-from-5-to-10-quota-constraint-7-partial-admission-of-scale-up)
      - [Step 2: Scale Up to 12 (Quota Constraint: 7), scale up isn't admitted](#step-2-scale-up-to-12-quota-constraint-7-scale-up-isnt-admitted)
      - [Step 3: Quota increases to 12, opportunistic scale up when capacity is freed](#step-3-quota-increases-to-12-opportunistic-scale-up-when-capacity-is-freed)
      - [Step 4: Scale Down (e.g. from 12 to 8)](#step-4-scale-down-eg-from-12-to-8)
  - [Probe lifecycle](#probe-lifecycle)
  - [Eviction and readmission behavior](#eviction-and-readmission-behavior)
  - [RayJob/RayService/RayCluster controller](#rayjobrayserviceraycluster-controller)
  - [Job integration](#job-integration)
  - [SparkApplication integration](#sparkapplication-integration)
  - [Partial ScaleUp for multiple PodSets](#partial-scaleup-for-multiple-podsets)
    - [Order-Based policy (<code>order-based</code>)](#order-based-policy-order-based)
      - [Example of RayJob with multiple PodSets](#example-of-rayjob-with-multiple-podsets)
  - [Interactions with other features](#interactions-with-other-features)
  - [Upgrade and rollback](#upgrade-and-rollback)
  - [Test Plan](#test-plan)
    - [Unit Tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [E2E tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
- [Implementation History](#implementation-history)
- [Limitations](#limitations)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [Store the floor in <code>spec.podSets[*].minCount</code>](#store-the-floor-in-specpodsetsmincount)
  - [Add a typed <code>partialScaleUp.minCount</code> PodSet field](#add-a-typed-partialscaleupmincount-podset-field)
<!-- /toc -->

## Summary

This KEP adds an opt-in partial scale-up for elastic jobs.
When the full scale-up does not fit the available quota, Kueue admits as many new Pods as fit.
Since v0.22, a per-PodSet annotation also lets a job start, or restart after eviction, with fewer Pods than it requests.
Partial scale-up supports the `RayJob`, `RayService`, and `RayCluster` integrations (since v0.20), and the `batch/v1 Job` and `SparkApplication` integrations (since v0.21).

## Motivation

In elastic workloads (such as RayJob with autoscaling), jobs dynamically scale up their pod counts during execution. When a scale-up request cannot be fully satisfied due to cluster quota constraints, rejecting the scale-up request entirely leaves available quota unused. Conversely, admitting a scale-up request partially allows the workload to make progress with the currently available resources while waiting for additional capacity.

Currently, the first admission of an elastic job is all-or-nothing.
After eviction, Kueue readmits the job at a minimum that it copied from earlier Workload slices, and users cannot choose that minimum.

### Goals

- Provide an opt-in mechanism for elastic jobs to partially scale up when requested scale-up capacity exceeds available quota.
- Opportunistically scale up the remaining requested pods as quota becomes available.
- Support multi-podset elastic jobs (e.g., RayJob with multiple worker groups).
- Support partial scale up for `batch/v1 Job`, `RayJob`, `RayService`, `RayCluster`, and `SparkApplication` integrations.
- Let users set, per PodSet, the fewest Pods that Kueue may start an elastic job with, on first admission and on readmission after eviction.

### Non-Goals

- Partial admission of the initial Workload when no pod template of the job sets the `kueue.x-k8s.io/partial-scale-up-podset-min-start-count` annotation.
- Keeping the Pods of a multi-host RayCluster worker replica (`NumOfHosts > 1`) together when ungating. Only single-host worker replicas are supported.

## Proposal

Using partial admission mechanism to support partial scale up for elastic workloads (`batch/v1 Job`, `RayJob`, `RayService`, `RayCluster`, `SparkApplication`).
A per-PodSet pod template annotation sets the fewest Pods that Kueue may start an elastic job with, on first admission and on readmission after eviction.

### User Stories

#### Story 1 (graceful scale up handling)

As a user running an autoscaled job (like a RayJob), when my job requests to scale up (e.g. from 1000 to 5000 pods) but the cluster only has capacity for a fraction of the scale-up request (e.g., 2000 more pods), I want Kueue to gracefully admit the scale-up up to the available capacity (admitting 2000 additional pods) rather than rejecting the scale-up request entirely.

#### Story 2 (opportunistic scale up)

As a user running an elastic job (like a RayJob), when my job is admitted with partial capacity due to resource constraints, I want the job to dynamically scale up to its full requested capacity as soon as other workloads complete and resources become available in the cluster, maximizing resource utilization and reducing the job's overall completion time.

#### Story 3 (multi-podset RayJob)

As a user of a multi-podset RayJob (which defines a head pod and multiple worker groups, potentially targeting different resource flavors or node groups like reservation, on-demand, or spot), I want to enable partial admission such that Kueue reduces the worker groups sequentially starting from the least critical (e.g., spot or low-priority worker groups defined last in the spec) while preserving the capacity of the more critical worker groups.

#### Story 4: start an elastic Job with fewer Pods than it requests

As a user of an elastic Job that can make progress with 4 of its 10 Pods, I want Kueue to start it with as many Pods as fit, but not fewer than 4.
With quota for 3 Pods, the Job stays pending.
With quota for 6 Pods, Kueue admits it with 6 Pods, and it grows as more quota frees up, as in Story 2.
I want the same when the Job is readmitted after eviction.
This needs the `ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp` feature gate, see [Enablement](#enablement).

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: sample-elastic-job
  namespace: default
  labels:
    kueue.x-k8s.io/queue-name: user-queue
  annotations:
    kueue.x-k8s.io/elastic-job: "true"
    kueue.x-k8s.io/elastic-job-scale-up-strategy: partial
spec:
  parallelism: 10
  completions: 100
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/partial-scale-up-podset-min-start-count: "4"
    spec:
      containers:
      - name: dummy-job
        image: registry.k8s.io/e2e-test-images/agnhost:2.53
        command: ["/bin/sh"]
        args: ["-c", "sleep 60"]
        resources:
          requests:
            cpu: "100m"
            memory: "100Mi"
      restartPolicy: Never
```

### Risks and Mitigations

#### Users may set a minimum start count below what the job needs to make progress

A job admitted with fewer Pods than it needs holds quota while it waits for the rest, for example a training job that runs only with all its workers.
The annotation is absent by default, so first admission and readmission after eviction are all-or-nothing unless the user sets it.
A user can set the annotation only on their own jobs, so it changes only the admission of their own Workloads.
A job that starts below its target can hold shared quota while it waits for more Pods, and other Workloads that need the same quota may wait.
Kueue also creates a scale-up probe Workload for the remaining Pods where an unannotated job would have stayed pending without a probe.

## Design Details

For elastic jobs, Kueue does not update `job.spec.parallelism` or `rayClusterSpec.workerGroupSpecs[*].replicas` when it starts the job, since that would race with the job's own scaling.
Instead, the `ElasticJobUngater` controller uses `status.admission.podSetAssignments[*].count` to decide how many Pods to ungate.

Also, a new Workload will be created and added to the queue to advance the scale up step by step, increasing the PodSet counts as quota becomes available (opportunistic scale up); see [Probe lifecycle](#probe-lifecycle).

### Terminology

- **Replaced Workload**: the Workload slice that a scale-up replacement Workload replaces, named by its `kueue.x-k8s.io/workload-slice-replacement-for` annotation.
- **Strategy marker**: the `kueue.x-k8s.io/elastic-job-scale-up-strategy: partial` annotation that Kueue copies from the job onto each Workload slice.
- **Admitted**: a Workload that has reserved quota and whose admission checks are all `Ready` (`Admitted=True`).
  A Workload that holds quota while its admission checks are not `Ready` yet is reserved but not admitted.
- **Granted count**: the count Kueue granted to the PodSet with the same name in `status.admission.podSetAssignments[*].count`, capped at that Workload's current `spec.podSets[*].count`.
- **Target** (`target[i]`): `spec.podSets[i].count`, the count the job requests.
- **Minimum start count**: the value of the `kueue.x-k8s.io/partial-scale-up-podset-min-start-count` annotation on PodSet `i`'s pod template.
  When the annotation is absent, it equals `target[i]`.
- **Reducer floor** (`floor[i]`): the lowest count that the reducer may grant PodSet `i` of a Workload slice with the strategy marker.
  Kueue matches the replaced Workload's granted count by PodSet name.
  The floor is:
  - the replaced Workload's granted count, capped at `target[i]`, while the replaced Workload is admitted (`Admitted=True`, including during eviction until quota is released), or while it holds quota and is itself a replacement Workload (`kueue.x-k8s.io/workload-slice-replacement-for` is set), since the Pods of the slice it replaced may still run against that grant;
  - the smallest of the replaced Workload's granted count, `target[i]` and the minimum start count while the replaced Workload is an initial Workload slice that holds quota but is not admitted;
  - `min(target[i], minimum start count)` otherwise, for example on first admission, after full eviction (once quota is released), or for a PodSet that the replaced Workload has no grant for.

### Reducer floor and target semantics

Kueue computes `floor[i]` in every scheduling cycle and does not store it in the Workload.

The reducer returns an assignment (`granted[i]`) satisfying, for every PodSet `i`:

```
floor[i] <= granted[i] <= target[i]
```

When the full target does not fit, for a scale-up replacement Workload whose replaced Workload is admitted, the reduced assignment must additionally make progress in **at least one** PodSet, not necessarily in every PodSet:

```
required:     exists i: granted[i] > floor[i]
not required: forall i: granted[i] > floor[i]
```

An assignment that lands on `floor[i]` for every PodSet makes no scale-up progress and is discarded, so the replaced Workload slice keeps running unchanged.
This requirement does not apply when the replaced Workload is not admitted, since there is no admitted grant to grow beyond.
A pending replacement whose target fits in full, for example after the job scales down, takes the full-fit path without running the reducer.

### Enablement

Partial ScaleUp for elastic jobs in Kueue is enabled through a combination of a Kubernetes feature gate and an opt-in annotation on individual Workload objects. At the cluster level, the ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp feature (disabled by default) must be enabled via the corresponding Kueue feature gate.

Once the feature gate is enabled, individual Job objects can opt into partial admission by including the `kueue.x-k8s.io/elastic-job-scale-up-strategy="partial"` annotation. If the annotation is not set, the default value is `"atomic"`.
When both conditions are met, Kueue treats the Workload as eligible for partial scale up. 

#### Features
```go
	// Enables partial scale up for elastic jobs.
	ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp featuregate.Feature = "ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp"
```

#### ElasticJob ScaleUp Annotation
```go
type ElasticJobScaleUpStrategyAnnotationValue string

const (
	// ElasticJobScaleUpAnnotationKey refers to the annotation key present on Jobs that support
	// partial scale up.
	// This annotation is alpha-level.
	ElasticJobScaleUpStrategyAnnotationKey = "kueue.x-k8s.io/elastic-job-scale-up-strategy"

	ElasticJobScaleUpStrategyAtomic  ElasticJobScaleUpStrategyAnnotationValue = "atomic"
	ElasticJobScaleUpStrategyPartial ElasticJobScaleUpStrategyAnnotationValue = "partial"
)
```

#### Minimum start count annotation

##### API

```go
const (
	// PodSetPartialScaleUpMinStartCountAnnotation is a pod template annotation that
	// sets the fewest Pods of a PodSet that Kueue may start an elastic Job with when
	// the Job uses the partial scale-up strategy. The value must be a non-negative
	// integer. A value above the PodSet count means the whole count.
	//
	// This annotation is alpha-level, and is ignored by Kueue when the
	// ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp feature gate is disabled.
	PodSetPartialScaleUpMinStartCountAnnotation = "kueue.x-k8s.io/partial-scale-up-podset-min-start-count"
)
```

Users set the annotation on the pod template of each PodSet that may start with fewer Pods.

##### Validation

While the `ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp` feature gate is enabled, the job webhooks reject:

- a value that is not a non-negative 32-bit integer;
- the annotation on these job templates: the Ray head, a Ray worker group with `numOfHosts > 1`, the RayJob submitter when `submissionMode` is `K8sJobMode`, the Spark driver, and the Spark executors when dynamic allocation is disabled;
- disabling dynamic allocation on a SparkApplication whose executors set the annotation.

While the feature gate is disabled, the webhooks accept any value.

The webhooks do not compare the value with the PodSet count.
They do not require the `kueue.x-k8s.io/elastic-job` or `kueue.x-k8s.io/elastic-job-scale-up-strategy: partial` opt-in either.
The Workload webhook does not validate the annotation.
A valid value on a hand-written prebuilt elastic Workload with the strategy marker is honored without the job-template role checks above.

The annotation is mutable, like `kueue.x-k8s.io/podset-partial-preemption-min-retained-count`.
On update, `batch/v1 Job` validates changes to the annotation, managed Ray jobs recheck the annotation, and `SparkApplication` checks each role when its effective annotation changes and also checks executors when dynamic allocation changes.

##### Handling

Kueue copies the pod template, with its annotations, into the Workload PodSet.
The scheduler reads the minimum start count from there in every scheduling cycle and uses it for the reducer floor.

Kueue copies the strategy marker from the job when it creates a Workload slice or rebuilds a pending slice to match a suspended job.
If the job has switched away from `partial`, Kueue clears the strategy marker on the rebuilt slice.
An already queued slice, including one that Kueue resizes in place, keeps its strategy marker.
The scheduler honors the minimum start count only on elastic Workloads with the strategy marker and with partial scale-up enabled.

A value above the PodSet count acts as the count, so that PodSet starts all-or-nothing.
A value of 0 lets Kueue admit the Workload with no Pods of that PodSet.

A change to the annotation applies to the Workload slices that Kueue builds afterwards, for example at the next scale-up.
It does not update an existing Workload slice.
When Kueue stops a job, it keeps the job's current value or absence of `kueue.x-k8s.io/partial-scale-up-podset-min-start-count`, so eviction does not erase an edit or re-add a removed annotation.
Kubernetes rejects pod template changes on a running `batch/v1 Job`.
On a suspended `batch/v1 Job` that already started once, Kubernetes before 1.36 accepts template edits only if the `MutableSchedulingDirectivesForSuspendedJobs` feature gate (Alpha in 1.35, Beta and enabled by default in 1.36) is enabled.

On a hand-written prebuilt Workload, Kueue logs a malformed value and ignores it, treating the PodSet as having no annotation.

When an admin disables the feature gate, Kueue ignores the annotation and the strategy marker, and admits new Workload slices all-or-nothing.
Keep the feature gate enabled while pre-upgrade elastic Workload slices with a stored `minCount` still need to finish or release quota, since the Workload webhook rejects updates, including status updates, to those slices while the gate is disabled.

Kueue adds no condition, event or metric.
The granted count shows in `status.admission.podSetAssignments[*].count`, as for any partial scale-up.

### Scheduler / Flavorassignment

The scheduler applies the reducer described in [Order-Based policy](#order-based-policy-order-based) to every Workload slice with the strategy marker.
The reducer grants each PodSet a count between its [reducer floor](#terminology) and its target.

### Opportunistic scale up when capacity is freed

In order to schedule remaining pods after partial scale up, the job controller will create a new workload representing the full job and add it to the queue. The scheduler will admit the new workload and replace the old workload via the workload slice mechanism as capacity becomes available.

#### WorkloadSlice Name

The newly created workload for opportunistic scale up should have a different name from the admitted workload. This will be done by adding an extra parameter "scale-up-probe" when calculating the hash suffix. The extra parameter will influence the hash value, thus resulting in a different WorkloadSlice name. At the moment, the hash suffix is limited to 5 characters and there is no plan to increase it. Since the extra parameter will change only the hash value, the length of WorkloadSlice name remains the same.

#### StrictFIFO Constraint

When a Job scale-up is partially admitted, Kueue creates a new Workload representing the remaining scale-up capacity. In a `StrictFIFO` queue, if another Job is submitted before this new Workload is created and enqueued, the newly submitted Job will take precedence in the queue. Consequently, the remaining scale-up request will not be admitted until all preceding jobs in the queue are processed.

This is a constraint of partial scale-up that users should be aware of when using `StrictFIFO` queues.

#### Example:  Two-Step Scale Up under Quota Constraints

Consider a scenario where:
1. The ClusterQueue has a total quota of **7** worker replicas for the requested resource flavor (with separate quota for the Ray head).
2. The `RayCluster` is configured for both `ElasticJobsViaWorkloadSlices` and `ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp`.
3. The user performs a two-step scale up of the `RayCluster`: starting at **5** replicas, scaling up to **10**, and then to **12**.
4. The worker group's pod template does not set the minimum start count annotation.

Step 0: Job Creation (Initial Size: 5)
* **RayCluster worker group replicas**: 5
* **Workloads**:
  * `wl-A` (Admitted):
    * `spec.podSets.count` (target) = 5
    * floor = 5 (no replaced Workload and no annotation)
    * `status.admission.count` = 5
* **Controller Actions**:
  1. **KubeRay Controller**: Creates `RayCluster`.
  2. **Kueue RayCluster Controller**: Detects the `RayCluster` and creates `wl-A` with `spec.podSets.count = 5`.
  3. **Kueue Scheduler**: Evaluates `wl-A`. Since the requested 5 pods fit within the available quota of 7, it admits `wl-A` (`status.admission.count = 5`), reserving 5 units of quota.
  4. **ElasticJobUngater Controller**: Detects that `wl-A` is admitted and removes the scheduling gate from the 5 pods.
  5. **Kube-scheduler**: Schedules the 5 ungated pods, which transition to the Running state.
* **Quota usage**: 5/7 (2 available).

If the worker group's pod template set `kueue.x-k8s.io/partial-scale-up-podset-min-start-count: "3"`, the floor of `wl-A` would be 3.
With a quota of 2, `wl-A` would stay pending, and with a quota of 4, Kueue would admit it with 4 Pods.

##### Step 1: Scale Up from 5 to 10 (Quota Constraint: 7), partial admission of scale up
* **RayCluster worker group replicas**: 10
* **Workloads**:
  * `wl-A` (Finished - aggregated/replaced by `wl-B`)
  * `wl-B` (Admitted - Partially):
    * `spec.podSets.count` (target) = 10
    * floor = 5 (`wl-A`'s granted count)
    * `status.admission.count` (granted) = 7
  * `wl-C` (Pending, since there is no capacity above the floor for 10 pods)
    * `spec.podSets.count` (target) = 10
    * floor = 7 (`wl-B`'s granted count) while `wl-B` holds quota
* **Controller Actions**:
  1. **KubeRay Controller**: Increase worker group replica count and creates 5 new Pods (total 10 pods: 5 running, 5 gated). The new pods are created with the `kueue.x-k8s.io/elastic-job` scheduling gate.
  2. **Kueue RayCluster Controller**: Observes the scale-up and creates a new Workload slice `wl-B` with `spec.podSets.count = 10` (target). It is annotated as a replacement for `wl-A` via `kueue.x-k8s.io/workload-slice-replacement-for`.
  3. **Kueue Scheduler**: Evaluates `wl-B`. Its floor (5, `wl-A`'s granted count) and target (10) bound the search. The available quota is only 2, so the reducer searches for the largest count in `[5, 10]` that fits, and admits `wl-B` with `granted = 5 + 2 = 7` (`status.admission.count = 7`), reserving 2 more units of quota (total 7). This satisfies `floor (5) <= granted (7) <= target (10)` and makes progress since `granted > floor`.
  4. **Kueue RayCluster Controller**: Creates another WorkloadSlice `wl-C` that represents the current state of the job with `.spec.podSets[0].count` = 10 (target). Its floor is 7, `wl-B`'s granted count, while `wl-B` holds quota. This workload is added to the queue to be evaluated when capacity becomes available, and it currently stays `Pending`. `wl-A` is marked as finished.
  5. **ElasticJobUngater Controller**: Detects that `wl-B` is admitted with count 7. It removes the scheduling gate from 2 of the new pods (bringing running pods to 7). The other 3 new pods remain gated.
* **Quota usage**: 7/7 (0 available).

##### Step 2: Scale Up to 12 (Quota Constraint: 7), scale up isn't admitted
* **RayCluster worker group replicas**: 12
* **Workloads**:
  * `wl-B` (Admitted)
  * `wl-C` (Updated, keep pending):
    * `spec.podSets.count` (target) = 12
    * floor = 7 while `wl-B` holds quota
* **Controller Actions**:
  1. **KubeRay Controller**: Increase worker group replica count and creates 2 more Pods (total 12 pods: 7 running, 5 gated). The new pods are created with the `kueue.x-k8s.io/elastic-job` scheduling gate.
  2. **Kueue RayCluster Controller**: Detects the update. Since the `RayCluster`'s worker group replica count is updated to 12, Kueue updates the pending workload `wl-C` with `spec.podSets.count = 12` (target).
  3. **Kueue Scheduler**: Evaluates `wl-C`. The floor is 7 (`wl-B`'s granted count) and the target is 12, so the reducible delta is `12 - 7 = 5`. The available quota is 0, so no assignment above the floor fits. `wl-C` remains pending and `wl-B` keeps running unchanged.

##### Step 3: Quota increases to 12, opportunistic scale up when capacity is freed
If the available quota in the ClusterQueue increases to 12 (or more) in the future:
* **Workloads**:
  * `wl-B` (Finished)
  * `wl-C` (Admitted):
    * `spec.podSets.count` (target) = 12
    * `status.admission.count` (granted) = 12
* **Controller Actions**:
  1. In the next scheduler loop, the Kueue scheduler re-evaluates `wl-C`. The floor (7) and target (12) are unchanged, and the full delta of 5 now fits, so the scheduler admits `wl-C` with `granted = 12`.
  2. **ElasticJobUngater Controller**: Detects that `wl-C` is admitted with count 12 and removes the scheduling gate from the remaining 5 pods.
  3. Since `granted == target` for `wl-C`, no further scale-up probe is created. Probing stops once granted counts equal target counts.

##### Step 4: Scale Down (e.g. from 12 to 8)
* **RayCluster worker group replicas**: 8
* **Workloads**:
  * `wl-C` (Updated/Replaced):
    * `spec.podSets.count` = 8
    * `status.admission.count` = 12 (the admission value remains the same after ScaleDown)
* **Controller Actions**:
  1. **KubeRay Controller**: Decreases worker group replica count to 8 and deletes 4 running pods.
  2. **Kueue RayCluster Controller**: Detects the scale down and updates the admitted Workload `wl-C` to set `spec.podSets.count = 8`.

### Probe lifecycle

This section is normative for how a scale-up replacement Workload ("probe") moves from creation to full admission.

1. When the Job's desired replica counts increase, Kueue creates a probe Workload targeting the new desired counts (`target`), annotated as a replacement for the currently admitted Workload slice (see [Reducer floor and target semantics](#reducer-floor-and-target-semantics)).
2. If no assignment above the floor fits the available quota, the probe remains `Pending` and the previous slice keeps running unchanged; it is re-evaluated on every scheduling cycle like any other pending Workload.
3. If the probe is partially admitted, its granted counts become the floor for the next probe for as long as it holds quota (see [Opportunistic scale up when capacity is freed](#opportunistic-scale-up-when-capacity-is-freed)).
4. Probing stops once granted counts equal target counts for every PodSet.
5. The target must track the job's actual desired counts while a probe is pending: the job controller must update it upward when the desired count increases further (as in Step 2, from 10 to 12), but must never narrow it down to match the currently running count, or a later quota increase would have nothing left to scale into.

### Eviction and readmission behavior

If the Workload slice replaced by a pending probe is evicted (for example by a ClusterQueue drain or a preemption), the evicted slice is finished and the probe remains in the queue.
Once the replaced Workload releases quota, the probe's floor is `min(target[i], minimum start count)`, as defined in [Terminology](#terminology), and the scale-up progress check does not apply.

Without the annotation on the retried Workload slice, the floor is the target, so readmission is all-or-nothing.
Readmission uses the annotation carried by the retried Workload slice, and editing the job annotation alone does not update that slice.
When the slice carries the annotation, the reducer can select counts lower than those the evicted slice was running with.
After readmission, scale-up continues toward `target` as described in [Probe lifecycle](#probe-lifecycle).
While the available quota is lower than the floor, the probe remains pending.

### RayJob/RayService/RayCluster controller

`RayJob`, `RayService`, and `RayCluster` integrations support the partial scale up feature as described in this section.

`RayCluster.workerGroupSpecs[i].replicas * numOfHosts` is translated to `PodSet.Count`.
Users set the minimum start count on a worker group's pod template.
Kueue does not consult `minReplicas`.

For Ray jobs, Kueue derives the `PodsReady` condition from the status of the Ray object rather than the Pod count, so partial scale-up does not change it.

### Job integration

For `batch/v1 Job`, partial scale-up builds on the WorkloadSlice support described in
[KEP-77](../77-dynamically-sized-jobs/README.md), which explains how Kueue derives Job
PodSet counts. This KEP describes how Kueue partially admits a replacement slice when
quota is insufficient, and ungates the admitted Pods.

Users set the minimum start count on `spec.template`.
Kueue does not consult `kueue.x-k8s.io/job-min-parallelism`.
For the order in which Kueue ungates the Pods of `Indexed` Jobs, see [Interactions with other features](#interactions-with-other-features).

### SparkApplication integration

For `SparkApplication`, partial scale-up applies to the executor PodSet and builds on [KEP-77 Phase 4](../77-dynamically-sized-jobs/README.md#phase-4--sparkapplication-workloadslice-support-with-dynamic-allocation).
It requires enabling the `SparkApplicationIntegration` and `ElasticJobsViaWorkloadSlicesForSparkApplication` feature gates and configuring the SparkApplication integration framework.
Users set the minimum start count on the executors, through `spec.executor.template.metadata.annotations` or `spec.executor.annotations`.

### Partial ScaleUp for multiple PodSets

There are multiple ways how to approach multiple podsets shrinking in case of insufficient quota. For simplicity reasons we'll start with the order-based one and will expand options if needed in future.

- **`order-based`**: Shrinks the counts of the PodSets sequentially starting from the last one (suits for the cases when the podsets are ordered by priority). The Workload PodSet order is usually the same as the order of the PodSets in the Job spec.

#### Order-Based policy (`order-based`)

Under the `order-based` policy, the reducer works as follows, given each PodSet `i`'s `target[i]` and `floor[i]` (see [Terminology](#terminology)):

1. **Reduction phase.** The reduction is expressed as a single budget: the total number of replicas to give up, spread across the PodSets from the *last* one defined in the Workload spec towards the first, each giving up as much as it can (down to its `floor[i]`) before the next one is touched. Kueue binary-searches that budget for the smallest one whose resulting counts fit the available quota, which requires every PodSet's count to be monotonically non-increasing as the budget grows. This suits Jobs whose PodSets are ordered by priority (the Workload PodSet order usually matches the PodSet order in the Job spec). Later, lower-priority PodSets absorb the reduction first, so earlier, higher-priority PodSets stay closer to their target for as long as possible.
2. **Failure case.** If every PodSet is reduced all the way to its `floor[i]` and the total still doesn't fit, the search fails and the Workload is not admitted.
3. **Giveback phase.** Once a fitting combination is found, Kueue tries to restore capacity, similar to the preemption algorithm. This phase only runs when at least two PodSets ended below their target, which keeps classic partial admission, where at most one PodSet has a `minCount`, unaffected. When it runs, Kueue iterates over all PodSets from first to last and, for each one that was reduced, first tries to restore it fully to its `target[i]`; if that doesn't fit, it binary-searches between the reduced count and `target[i]` for the largest count that still fits. This lets PodSets pinned to independently constrained ResourceFlavors each get back as much capacity as they individually have room for, even if another PodSet's ResourceFlavor is the limiting constraint.
4. **Scale-up progress check.** Kueue checks for scale-up progress after the giveback phase, see [Reducer floor and target semantics](#reducer-floor-and-target-semantics).

   The check applies to the assignment step 3 finally produces, not to the candidates step 1 considers.
   Barring the all-floor vector from the reduction search would lose valid scale-ups.
   Where PodSets are pinned to independently constrained ResourceFlavors, the ordered shrink may only find a fit once every PodSet sits at its floor, and the giveback phase then grows back the PodSets whose own flavor was never the constraint.
   Scenario D below is that case. With the all-floor vector barred from step 1, the search would find nothing for step 3 to give back from.

One example when order-based policy is used, is when a multi-podset Job has identical PodSets that have different node selectors tied to different node group capacity, for example reservation, on-demand and spot. In this case, it is preferable to keep pods running on reservation nodes rather than on-demand/spot nodes.

##### Example of RayJob with multiple PodSets

```yaml
apiVersion: ray.io/v1
kind: RayJob
metadata:
  name: rayjob-multi-podset
  namespace: default
  labels:
    kueue.x-k8s.io/queue-name: user-queue
  annotations:
    kueue.x-k8s.io/elastic-job: "true"
    kueue.x-k8s.io/elastic-job-scale-up-strategy: partial
spec:
  entrypoint: python script.py
  submissionMode: HTTPMode
  shutdownAfterJobFinishes: true
  rayClusterSpec:
    rayVersion: "2.58.0"
    enableInTreeAutoscaling: true
    headGroupSpec:
      rayStartParams: {}
      template:
        spec:
          containers:
          - name: ray-head
            image: rayproject/ray:2.58.0
            resources:
              requests:
                cpu: "1"
    workerGroupSpecs:
    - groupName: workers-reservation  # High-priority / critical group, defined first
      replicas: 4    # previously 2 (floor); requesting to scale up to 4 (target)
      minReplicas: 0
      maxReplicas: 20
      template:
        spec:
          nodeSelector:
            instance-type: reservation
          containers:
          - name: ray-worker
            image: rayproject/ray:2.58.0
            resources:
              requests:
                cpu: "1"
    - groupName: workers-spot    # Low-priority / spot group, defined last (shrunk first)
      replicas: 20   # previously 10 (floor); requesting to scale up to 20 (target)
      minReplicas: 0
      maxReplicas: 40
      template:
        spec:
          nodeSelector:
            instance-type: spot
          containers:
          - name: ray-worker
            image: rayproject/ray:2.58.0
            resources:
              requests:
                cpu: "1"
```

The RayJob translates to a Workload with three PodSets.
It is a scale-up replacement Workload, and its replaced Workload slice is admitted with granted counts `ps0: 1`, `ps1: 2` and `ps2: 10`.
So the floors are those granted counts:
- `ps0` (head pod): `count: 1` (target), floor 1 (cannot be shrunk).
- `ps1` (workers-reservation): `count: 4` (target), floor 2 (can be reduced by up to 2 pods).
- `ps2` (workers-spot): `count: 20` (target), floor 10 (can be reduced by up to 10 pods).

Total requested (target) pods: `1 + 4 + 20 = 25` pods. Total floor pods: `1 + 2 + 10 = 13` pods.

- **Scenario A: Available quota is 19 pods** (requires a reduction of 6 pods).
  1. Kueue targets the lowest priority PodSet, `ps2`, and decreases its count by 6 (from 20 to 14).
  2. The resulting counts are: `ps0: 1`, `ps1: 4`, `ps2: 14` (total 19 pods, fits the quota).
  3. Admitted counts: `ps0: 1`, `ps1: 4`, `ps2: 14`.

- **Scenario B: Available quota is 13 pods** (requires a reduction of 12 pods).
  1. Kueue targets the lowest priority PodSet, `ps2`, and decreases its count to its floor: `10` (reduction of 10 pods). The current total count is now `1 + 4 + 10 = 15`.
  2. Since it still does not fit the quota of 13, Kueue keeps `ps2` at `10` and moves to the next lowest priority PodSet, `ps1`.
  3. Kueue decreases `ps1` by the remaining 2 pods (from 4 to 2). The resulting total count is `1 + 2 + 10 = 13` pods.
  4. `ps1` and `ps2` have landed exactly on their floors, the previously granted counts. The giveback phase cannot grow either of them against the shared quota of 13, so the assignment makes no scale-up progress and is discarded. The probe remains `Pending`. The previously admitted Workload slice, already running at `ps0: 1, ps1: 2, ps2: 10`, is left unchanged rather than being replaced by a new, redundant admission.

- **Scenario C: Available quota is 10 pods** (requires a reduction of 15 pods).
  1. Kueue targets the lowest priority PodSet, `ps2`, and decreases its count to its floor: `10` (reduction of 10 pods). The current total count is now `1 + 4 + 10 = 15`.
  2. Since it does not fit the quota of 10, Kueue keeps `ps2` at `10` and moves to the next lowest priority PodSet, `ps1`.
  3. Kueue decreases `ps1` to its floor: `2` (reduction of 2 pods). The current total count is now `1 + 2 + 10 = 13`.
  4. Since it still does not fit the quota of 10, and the remaining PodSet `ps0` is already at its floor, the search fails.
  5. The replacement remains pending.

- **Scenario D: Multiple resource flavors (illustrates the second phase)**
  Assume `ps1` and `ps2` are tied to different resource flavors, `rf1` and `rf2`, respectively.
  The available quota for `rf1` is 2 pods (requires a reduction of at least 2 pods for `ps1`), and the available quota for `rf2` is 20 pods (full capacity for `ps2`).
  1. In the first phase, Kueue targets the lowest priority PodSet, `ps2` (tied to `rf2`), and decreases its count to its floor `10` (reduction of 10 pods) in search of a fit. The intermediate total count is `1 + 4 + 10 = 15` pods.
  2. Since the workload still does not fit because of the constraint on `rf1` (which only allows 2 pods for `ps1` but it requests 4), Kueue keeps `ps2` at `10` and moves to the next lowest priority PodSet, `ps1`.
  3. Kueue decreases `ps1` by 2 pods (from 4 to 2) to fit the available quota of `rf1`. The resulting total count is `1 + 2 + 10 = 13` pods.
  4. The first phase successfully finds a combination (`ps0: 1`, `ps1: 2`, `ps2: 10`) that fits the available quotas.
  5. In the second phase (optimization), Kueue iterates over all PodSets from the first to the last (`ps0`, `ps1`, `ps2`) and tries to restore the reduced counts.
     - `ps1` was reduced to 2. Kueue tries to increase its count back to 4, but this fails since `rf1` only has a quota of 2. `ps1` remains at 2.
     - `ps2` was reduced to 10. Kueue tries to increase its count back to 20. This succeeds since `rf2` has 20 available quota.
  6. Admitted counts: `ps0: 1`, `ps1: 2`, `ps2: 20`.

The accepted number of pods in each PodSet is recorded in `workload.Status.Admission.PodSetAssignments[*].Count`.

### Interactions with other features

- **PartialAdmission.** On a Workload, `spec.podSets[*].minCount` means classic partial admission only.
  The reducer ignores `minCount` on Workload slices with the strategy marker, see [Upgrade and rollback](#upgrade-and-rollback).
- **Partial preemption.** The minimum start count is independent of `partialPreemption.minRetainedCount`.
  One bounds admission and the other bounds preemption, and neither limits the other.
- **Autoscalers.** The job or its autoscaler can scale a PodSet below the minimum start count.
  The floor then follows the lower target.
  Kueue does not derive the minimum start count from Ray `minReplicas` or Spark `minExecutors`.
- **`TopologyAwareScheduling`.** For `Indexed` `batch/v1 Job`s, the `ElasticJobUngater` ungates Pods in ascending `batch.kubernetes.io/job-completion-index` order when the indexes are valid and unique and `TopologyAwareScheduling` is enabled (the default), and in Pod name order otherwise.
- **`ElasticJobsViaWorkloadSlicesFlavorChangeFromZero`.** After a start with 0 Pods of a PodSet, growth of that PodSet stays on the initial ResourceFlavor unless this feature gate (disabled by default) is enabled.
- **Workload-Aware Scheduling.** On clusters with the Kubernetes `WorkloadWithJob` feature gate enabled, kube-scheduler does not schedule any Pod of a `PodGroup` while another Pod of it still has a scheduling gate.
  A Job started with fewer Pods than it requests then holds quota while running zero Pods.
  Do not use partial scale-up on such Jobs.
- **MultiKueue.** Partial scale-up was not evaluated on MultiKueue, see [Limitations](#limitations).
  For mixed-version clusters, see [Upgrade and rollback](#upgrade-and-rollback).

### Upgrade and rollback

Before v0.22, Kueue stored the floor in `spec.podSets[*].minCount` of elastic Workloads.
It set `minCount` to the initial count, copied it forward to each replacement slice, and lowered it on scale-down.
Since v0.22, Kueue writes no `minCount` on partial scale-up Workloads, and new Workload slices carry the strategy marker instead.

Workloads created before the upgrade keep their stored `minCount` and have no strategy marker.
They use the legacy partial-admission path on first admission and after full eviction, so Kueue can reduce their counts down to their stored `minCount`.
A pre-upgrade scale-up slice that is still pending while its replaced Workload is admitted, or holds quota as a replacement Workload, skips partial reduction and waits for its full count, so Kueue cannot reduce a running PodSet below its granted count.
When an admitted pre-upgrade Workload scales up, Kueue builds the new slice with the strategy marker and without `minCount`.
Workloads created after the upgrade are readmitted after eviction all-or-nothing unless the pod template sets the minimum start count.
Before v0.22, Kueue readmitted them at the `minCount` copied from earlier slices.

While the feature gate is enabled, Kueue keeps the following behaviors so that pre-upgrade Workloads stay valid.
Each is planned for removal in v0.24.

1. On scale-down of an elastic Workload, Kueue lowers a stored `minCount` to the new count, so the Workload stays valid.
2. The Workload webhook accepts `minCount` on elastic Workloads, including on more than one PodSet.
3. The Workload defaulting webhook keeps `minCount` on a new elastic Workload, even when PartialAdmission is disabled, so a MultiKueue manager that is not upgraded yet can create worker Workloads with it.
4. When Kueue checks whether a prebuilt elastic Workload matches its job, it ignores `minCount`, so an initial MultiKueue worker Workload created from an older manager is not finished as out of sync.

On a single cluster, rollback from v0.22 to v0.21 with the feature gate enabled is safe.
The older Kueue ignores the minimum start count annotation and the strategy marker on Workloads.
It admits scale-up replacement Workloads and readmissions of Workloads created by v0.22 all-or-nothing, since they have no `minCount`.
Scale-up is slower, but no Workload is rejected.

With MultiKueue, follow this order:

1. Upgrade the worker clusters before the manager cluster.
2. To roll back, roll the manager cluster back first.
3. Before rolling a worker cluster back, drain the partial scale-up Workloads that the new manager created.

An older worker builds its Workload with `minCount` and compares it with an initial remote Workload that has none.
It finishes that remote Workload as out of sync, and the manager then finishes the elastic Workload instead of retrying.

### Test Plan

#### Unit Tests

- Verifying the reducer floor rules in [Terminology](#terminology): first admission with and without the annotation, a replaced Workload that is admitted, a replaced Workload that holds quota but is not admitted, either itself a replacement Workload or an initial Workload slice (with the annotation below and above the initial slice's granted count), and readmission after eviction.
- Verifying a minimum start count above the target acts as the target, and 0 lets Kueue admit no Pods of that PodSet with later growth on the same ResourceFlavor.
- Verifying Kueue ignores the annotation on a Workload slice without the strategy marker, and when the feature gate is disabled.
- Verifying Kueue logs and ignores a malformed value on a Workload.
- Verifying two Workloads that differ only in the annotation value, or only in the strategy marker, are not treated as equivalent in the queue.
- Verifying the job controllers copy the strategy marker onto each Workload slice, clear it when the job switches away from `partial`, and write no `minCount` for partial scale-up.
- Verifying the job webhooks accept and reject the annotation as described in [Validation](#validation) for `batch/v1 Job`, `RayCluster`, `RayJob`, `RayService` and `SparkApplication`.
- Verifying the compatibility behaviors in [Upgrade and rollback](#upgrade-and-rollback), including that a pre-upgrade elastic Workload with `minCount` and no strategy marker uses classic partial admission unless its replaced Workload is admitted or holds quota as a replacement Workload, and waits for its full count in those cases.
- Verifying the reducer only returns assignments satisfying `floor[i] <= granted[i] <= target[i]` for every PodSet `i`.
- Verifying the reducer excludes the all-floor assignment as a successful admission for a scale-up replacement Workload whose replaced Workload is admitted.
- Verifying one PodSet growing while another PodSet stays at its floor is a valid, independently admissible assignment.
- Verifying a higher-priority (earlier-ordered) PodSet is preferred to grow first when capacity only allows one PodSet to grow.
- Verifying that when no assignment above the floor fits available quota, the probe remains pending and the existing Workload slice is left running unchanged.
- Verifying that an all-floor fit which the giveback phase grows into real progress is admitted, since the progress check is applied after that phase.
- Verifying that the progress check does not apply to a Workload with no admitted replaced Workload, so post-eviction readmission can land on the floor.
- Verifying ungater controller behavior when workloads are partially admitted.
- Verifying the `ElasticJobUngater` selects `Indexed` `batch/v1 Job` Pods for ungating in numeric `batch.kubernetes.io/job-completion-index` order when indexes are valid and unique, falling back to name order otherwise.

#### Integration tests

- For `RayCluster`, the flow through Steps 0-3 of the worked example above. Each admitted probe's granted counts become the floor for the next, a probe stays pending while quota is exhausted, and Kueue admits it once quota is raised. Spare capacity for two pods goes wholly to the earlier of two competing worker groups rather than one pod to each, and partial scale-up and preemption interact correctly.
- For `RayCluster`, a pending probe surviving a ClusterQueue drain or a preemption of its replaced Workload, readmission at the minimum start count without requiring scale-up progress, probing resuming toward the target afterwards, and the probe staying pending while quota is below the floor.
- For `RayService`, worker groups pinned to independently constrained ResourceFlavors. The giveback phase restores a group that was drained on another group's behalf (Scenario D above), a group whose own flavor is exhausted does not block a sibling that can still grow, and Kueue admits nothing when no group has room above its floor.
- For `RayJob`, the same flow, since its Workload slice naming differs.
- For `NonIndexed` and `Indexed` `batch/v1 Job`s, the same flow, scaling `.spec.parallelism` alone. For `Indexed` Jobs, also the ascending completion-index ungating order.
- For `SparkApplication`, executor scale-up and readmission after scale-down.
- For `batch/v1 Job`, `RayCluster` and `SparkApplication`, a partial first start with the annotation and an all-or-nothing first start without it.
- For `batch/v1 Job`, a switch of the strategy to `atomic` makes the next slice need its full count, and a pending initial slice resized up or down is admitted from its current count.
- For the job webhooks of `batch/v1 Job`, `RayCluster`, `RayJob` and `SparkApplication`, the rules in [Validation](#validation) against an API server, including the default RayJob `submissionMode`.

#### E2E tests

- Verifying end-to-end partial scale-up and opportunistic scale-up for elastic jobs under resource constraints.
- Verifying end-to-end eviction and readmission of a partially scaled-up elastic job, followed by resumed scale-up once capacity returns.

The minimum start count gets no new e2e test, since the integration tests run the same scheduler and job controllers against an API server.
The existing e2e tests are updated to check that Kueue writes no `minCount` on partial scale-up Workloads.

### Graduation Criteria

**Alpha (v0.20):**
- Feature gate `ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp` disabled by default.
- Add integration for RayJob, RayCluster, RayService
- Unit and integration tests.

**Alpha (v0.21):**
- Add integration for batch.Job and SparkApplication.

**Alpha (v0.22):**
- Add the minimum start count annotation, validated by the job webhooks.
- Compute the reducer floor in the scheduler instead of storing it.
- Docs and examples for the annotation.

**Beta:**
- Feature gate enabled by default.
- Promote the minimum start count annotation to a PodSet API field, reviewed with Alpha user feedback.
- Address feedback from Alpha usage.

**GA:**
- Feature gate locked to true.
- Integration for other job types that implements ElasticJob is added.

## Implementation History

- v0.20: Alpha, with the `RayJob`, `RayCluster`, and `RayService` integrations.
- v0.21: `batch/v1 Job` and `SparkApplication` integrations.
- v0.22: The `kueue.x-k8s.io/partial-scale-up-podset-min-start-count` annotation.

## Limitations
The feature was not evaluated on Multikueue.

## Drawbacks
- The feature defines the kueue behavior and the user should make sure partial scale up is compatible with the job controller.
- For Ray, gated pods waiting for capacity are recycled by the Ray autoscaler rather than waiting indefinitely. On Ray 2.47+ this is RAY_AUTOSCALER_RECONCILE_ALLOCATE_STATUS_TIMEOUT_S, one hour by default.
- see [StrictFIFO Constraint](#strictfifo-constraint)

## Alternatives

### Store the floor in `spec.podSets[*].minCount`

Before v0.22, Kueue stored the floor in `minCount` of elastic Workloads, as described in [Upgrade and rollback](#upgrade-and-rollback).
It was replaced for the following reasons:

- `minCount` is the classic partial admission field. The Workload webhook allows it on at most one PodSet and not on elastic Workloads, so partial scale-up needed exemptions from both rules.
- A stored floor is sticky. After eviction, Kueue readmitted the job at a floor copied from an earlier slice, not one the user chose.
- A pending initial slice that the job resized kept its old floor.
- Users could not set the floor from the job.

### Add a typed `partialScaleUp.minCount` PodSet field

A Workload PodSet field, set by each integration from the job, would make the minimum start count part of the Workload API.
It was not chosen for Alpha, since it changes the Workload API before the design has user feedback.
Each integration and MultiKueue would also need to translate it.
The Beta criteria require promoting the annotation to a PodSet API field.
