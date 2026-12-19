# KEP-18586: Workload priority class label on Pods

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1](#story-1)
    - [Story 2](#story-2)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Label value](#label-value)
  - [Ownership](#ownership)
  - [Feature gate](#feature-gate)
  - [Documentation](#documentation)
  - [Test Plan](#test-plan)
    - [Prerequisite testing updates](#prerequisite-testing-updates)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Beta (v0.22)](#beta-v022)
    - [GA](#ga)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [Users copy the class into Pod templates](#users-copy-the-class-into-pod-templates)
  - [Reuse kueue.x-k8s.io/priority-class](#reuse-kueuex-k8siopriority-class)
  - [An annotation](#an-annotation)
  - [Publish each Workload's priority with a metrics exporter](#publish-each-workloads-priority-with-a-metrics-exporter)
  - [Set the Pod's priorityClassName](#set-the-pods-priorityclassname)
<!-- /toc -->

## Summary

Kueue sets the `kueue.x-k8s.io/cluster-queue-name` and `kueue.x-k8s.io/local-queue-name` labels on the
Pods of an admitted Workload, so Pod-level tools can group Pods by queue. This KEP adds a
`kueue.x-k8s.io/workload-priority-class` label, set the same way, with the name of the Workload's
priority class. It's behind the `AssignWorkloadPriorityClassLabelForPods` feature gate.

## Motivation

Kueue resolves a Workload's priority class from a `WorkloadPriorityClass` label on the job, a Pod
`PriorityClass` in the Pod template, or a default class ([KEP-973](/keps/973-workload-priority)).
The result is in the Workload's `spec.priorityClassRef`, and Kueue's metrics already report it as
`priority_class`. Pods don't carry it, because a `WorkloadPriorityClass` is set on the job, not its Pod
template, and a defaulted class isn't written anywhere on the Pod. Per-Pod usage metrics, such as CPU,
memory and GPU usage, can be grouped by queue with the queue labels, but not by priority class.

### Goals

- Set the Workload's priority class name as a label on its Pods, for every integration that gets the
  queue labels.
- Use the same value as the `priority_class` label on Kueue's metrics.
- Let administrators turn it off with a feature gate.

### Non-Goals

- Change how Kueue resolves a Workload's priority, or how kube-scheduler preempts Pods. The label is
  informational.
- Expose the numeric priority value on Pods.
- Update the label on running Pods when the Workload's priority class changes.

## Proposal

With the gate enabled, Kueue sets `kueue.x-k8s.io/workload-priority-class` on the Pods of an admitted
Workload, in the same code that sets the queue labels.

### User Stories

#### Story 1

Admins want GPU, CPU and memory usage per priority class within each queue, to see whether
high-priority jobs use what they were given and how efficiently low-priority work runs. Usage metrics
are per Pod, and Pods carry the queue labels but not the priority class. The same label also shows how
many nodes or GPUs each priority class holds.

#### Story 2

When high-priority work waits, admins check how many nodes or GPUs Workloads in lower priority classes
hold, in the same queue and on the nodes the waiting work could use. Together with the ClusterQueue's
preemption settings, it's the first thing to check when preemption doesn't free capacity.

### Notes/Constraints/Caveats

The label is set when Kueue starts the Pods. KEP-973 allows changing the `WorkloadPriorityClass` of an
admitted Workload, so admins can protect it from preemption or let it be preempted. Running Pods then
keep the class they started with. Kueue doesn't update them. For most integrations Kueue doesn't own the
Pods, and it sets the label on the Pod template only when it starts the job, so Pods created later would
get the old value anyway. Updating them would also cost one write per Pod. The change is an occasional
admin action, and the Workload and Kueue's metrics always show the current class.

The label shows the class name, not the priority value, so a change to the Workload's priority value
doesn't show on Pods.

Like the `priority_class` label on Kueue's metrics, the label holds only the class name, so a
`WorkloadPriorityClass` and a Pod `PriorityClass` with the same name share a value.

Class names longer than 63 characters aren't valid label values, so Pods of Workloads using them don't
get the label and don't show up in per-class reports. Keeping class names to 63 characters avoids this.

### Risks and Mitigations

Every label on Pods adds to what label-based tools store. This adds one label, whose values are the
names of existing priority classes, which administrators create. The feature gate can turn it off.

## Design Details

### Label value

The value is the name in the Workload's `spec.priorityClassRef`, a `WorkloadPriorityClass` or a Pod
`PriorityClass`. This is the same value as the `priority_class` label on Kueue's metrics. Kueue skips
the label when there is no priority class or the name isn't a valid label value.

For example, the Pods of a Job labeled `kueue.x-k8s.io/priority-class: sample-priority` get
`kueue.x-k8s.io/workload-priority-class: sample-priority`.

### Ownership

Kueue owns the label the same way it owns the queue labels, and sets it in the same code. A value already
on a Pod template, including for Pod groups, is handled the way it is for the queue labels today. When
Kueue skips the label, a value already on the Pod template stays. When Kueue stops a job, it restores
the Pod template's original labels. Plain Pods and Pod groups have no template to restore, so Kueue
deletes the Pods instead.

### Feature gate

`AssignWorkloadPriorityClassLabelForPods`. Turning the gate off stops Kueue from adding the label to
Pods it starts afterwards. Pods that are already running keep it. The gate doesn't depend on
`AssignQueueLabelsForPods`, which is GA and always enabled since v0.21.

### Documentation

- Add the label to the labels and annotations reference.
- Add it to the resource monitoring guide, next to the queue labels. To use the label with
  kube-state-metrics, add it to the Pod label allowlist, as the guide does for the queue labels.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to existing tests to make
this code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates

None.

#### Unit tests

The label value for a `WorkloadPriorityClass` and a Pod `PriorityClass`, Workloads with no class or with
a name that isn't a valid label value, and the feature gate enabled and disabled in the Job, Pod and
RayCluster controllers.

#### Integration tests

The Pod template of an admitted Job gets the priority class label, and doesn't when
`AssignWorkloadPriorityClassLabelForPods` is disabled.

#### e2e tests

The Pods of an admitted Job get the priority class label, as an existing e2e test checks for the queue
labels.

### Graduation Criteria

#### Beta (v0.22)

- The `AssignWorkloadPriorityClassLabelForPods` feature gate is enabled by default, like
  `AssignQueueLabelsForPods` when it was added.
- Unit, integration and e2e tests, and documentation ship with the label.

#### GA

- At least one release as beta, and reported bugs fixed.
- The `AssignWorkloadPriorityClassLabelForPods` gate is locked to enabled.

## Implementation History

- 2026-11-10: Tracking issue [#18586](https://github.com/kubernetes-sigs/kueue/issues/18586) and
  implementation [#18596](https://github.com/kubernetes-sigs/kueue/pull/18596).
- 2026-12-10: Initially proposed as part of [KEP-973](/keps/973-workload-priority), and split out as a
  separate KEP because Workload priority is already GA.

## Drawbacks

- One more Kueue-managed label on Pods.
- Running Pods keep the priority class they started with when the Workload's `WorkloadPriorityClass`
  changes.

## Alternatives

### Users copy the class into Pod templates

This isn't reliable, because a defaulted class lands on the job's labels, not its Pod template, and a
Pod `PriorityClass` leaves no Kueue label. Kueue already knows the resolved class where it adds the
queue labels.

### Reuse kueue.x-k8s.io/priority-class

For plain Pods and the Pods of Deployments, StatefulSets and LeaderWorkerSets, Kueue reads that label to
pick the priority. If Kueue wrote a Pod `PriorityClass` name into it, it would later look that name up
as a `WorkloadPriorityClass`. The queue labels are split the same way, with users setting `queue-name`
and Kueue writing `local-queue-name`.

### An annotation

It would work for dashboards, but Pods can't be selected by annotation, and the queue labels are labels.

### Publish each Workload's priority with a metrics exporter

For example, kube-state-metrics can read Workloads and publish their priority, and queries match Pods to
their Workload through the `kueue.x-k8s.io/workload` annotation. The exporter keeps every Workload in
memory, so its memory grows with the number of Workloads, and every query needs that extra join.

### Set the Pod's priorityClassName

That would change kube-scheduler preemption, which Kueue keeps separate from the Workload's priority.
