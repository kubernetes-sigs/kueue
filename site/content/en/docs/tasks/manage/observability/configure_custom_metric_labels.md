---
title: "Configure Custom Metric Labels"
linkTitle: "Custom Metric Labels"
date: 2026-03-10
weight: 4
description: >
  Add custom Prometheus labels to Kueue ClusterQueue, LocalQueue, Cohort, and Workload metrics from Kubernetes metadata.
---

This page shows you how to configure custom metric labels that promote Kubernetes
labels or annotations on ClusterQueues, LocalQueues, Cohorts, and Workloads into
additional Prometheus metric label dimensions.

The intended audience for this page are [batch administrators](/docs/tasks#batch-administrator).

## Before you begin

Make sure the following conditions are met:

- A Kubernetes cluster is running.
- The kubectl command-line tool has communication with your cluster.
- [Kueue is installed](/docs/installation).
- Prometheus is [set up](/docs/tasks/manage/observability/setup_prometheus) to scrape Kueue metrics.

## Configure custom labels

The `CustomMetricLabels` feature gate is enabled by default since v0.21.

Add a `metrics.customLabels` section to the Kueue controller configuration.
Each entry defines one extra Prometheus label dimension. The `sourceKind` field
selects the object the value is read from: `ClusterQueue` (the default),
`LocalQueue`, `Cohort`, or `Workload`.

```yaml
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
metrics:
  customLabels:
    - name: team
    - name: cost_center
      sourceLabelKey: "billing/cost-center"
    - name: budget
      sourceAnnotationKey: "billing.example.com/budget"
    - name: workload_type
      sourceKind: Workload
      sourceLabelKey: "company.com/workload-type"
      trackedValues: ["inference", "training"]
```

### Field reference

| Field                | Description |
|----------------------|-------------|
| `name`               | Suffix for the Prometheus label. Kueue prepends `custom_` automatically (e.g. `name: team` → label `custom_team`). Must follow Prometheus label naming conventions: `[a-zA-Z][a-zA-Z0-9_]*`, and be unique across entries. |
| `sourceKind`         | Object the value is read from: `ClusterQueue` (default), `LocalQueue`, `Cohort`, or `Workload`. |
| `sourceLabelKey`     | Kubernetes label key to read the value from. Must be a valid Kubernetes qualified name. Mutually exclusive with `sourceAnnotationKey`. Defaults to `name` if neither is specified. |
| `sourceAnnotationKey`| Kubernetes annotation key to read the value from. Must be a valid Kubernetes qualified name. Mutually exclusive with `sourceLabelKey`. |
| `trackedValues`      | List of allowed values for the label. Required for `Workload` labels (1 to 12 values); optional for other kinds (up to 16), where an empty list allows any value. A value not in the list is reported as `kueue.x-k8s.io/_UNTRACKED_VALUE_`. |

The number of custom labels is limited to keep metric cardinality bounded: up to
**2** labels with `sourceKind: Workload`, up to **6** for each other kind, and
**20** in total. The configuration is validated at startup, so an invalid entry
prevents the controller from starting.

### How values are resolved

For each object, Kueue reads the value of the configured Kubernetes label or
annotation. If the object does not have it, an empty string is used.

For `ClusterQueue`, `LocalQueue`, and `Cohort` labels the value is read from the
object itself. For `Workload` labels the value is read from the Workload; Kueue
copies the configured source key from the underlying job (Job, JobSet, and other
supported kinds) onto the Workload it creates, so you set the label or annotation
on the job.

{{% alert title="Note" color="primary" %}}
Kueue's own internal labels and annotations are never copied from a job or a
pod, even when a custom metric or `labelKeysToCopy` names them:

- labels `kueue.x-k8s.io/multikueue-origin`,
  `kueue.x-k8s.io/concurrent-admission-parent` and `kueue.x-k8s.io/job-uid`;
- annotations `kueue.x-k8s.io/component-workload-index`,
  `kueue.x-k8s.io/job-owner-gvk`, `kueue.x-k8s.io/job-owner-name`,
  `kueue.x-k8s.io/workload-allowed-resource-flavors`,
  `kueue.x-k8s.io/workload-slice-name`, `kueue.x-k8s.io/workload-slice-replacement-for`
  and `kueue.x-k8s.io/is-group-workload`.

Annotation keys in the `kueue.x-k8s.io` domain and its subdomains are reserved.
While the `AnnotationKeysToCopy` feature gate is enabled, a Workload-sourced
`sourceAnnotationKey` in that domain is not added to the annotations to copy.
Kueue's own copy rules for its keys still apply.

A custom metric that names one of them reports only the value set on the Workload
itself.
{{% /alert %}}

A `Workload` label must declare its allowed values in `trackedValues`. Workloads
are numerous and can carry arbitrary values, so any value outside the list is
reported under `kueue.x-k8s.io/_UNTRACKED_VALUE_`. This keeps the number of time
series bounded regardless of how many distinct values workloads use.

## Example: label by team

Using the configuration above with `name: team`:

1. Create a ClusterQueue with a `team` label:

    ```yaml
    apiVersion: kueue.x-k8s.io/v1beta2
    kind: ClusterQueue
    metadata:
      name: engineering-cq
      labels:
        team: platform
    spec:
      resourceGroups:
        - coveredResources: ["cpu"]
          flavors:
            - name: default
              resources:
                - name: cpu
                  nominalQuota: 10
    ```

2. Query metrics filtered by team:

    ```promql
    kueue_pending_workloads{custom_team="platform"}
    kueue_admitted_workloads_total{custom_team="platform"}
    ```

## Example: break down workloads by type

`Workload` labels split workload metrics (such as
`kueue_admitted_active_workloads` and `kueue_pods_ready_active_workloads`) by a
label or annotation carried by individual workloads instead of by a queue. They
apply to these metrics:

- `kueue_pending_workloads` and `kueue_local_queue_pending_workloads`
- `kueue_admitted_workloads_total` and `kueue_local_queue_admitted_workloads_total`
- `kueue_admission_wait_time_seconds` and
  `kueue_local_queue_admission_wait_time_seconds`
- `kueue_admitted_active_workloads` and
  `kueue_local_queue_admitted_active_workloads`
- `kueue_pods_ready_active_workloads` and
  `kueue_local_queue_pods_ready_active_workloads`
- `kueue_cohort_subtree_admitted_workloads_total`
- `kueue_cohort_subtree_admitted_active_workloads`, next to the ClusterQueue
  labels. A Cohort gets a series for a set of values when a workload with
  those values is first admitted in its subtree, so a ClusterQueue with no
  admitted workloads adds no series. As with `kueue_admitted_active_workloads`,
  a series goes to 0 when those workloads finish or are deleted, and a series at
  0 is dropped when a custom label value of its ClusterQueue changes or another
  replica becomes the leader, unless another ClusterQueue in the Cohort's
  subtree still has a series with the same values.

Using the `workload_type` entry from the configuration above:

1. Submit jobs carrying the `company.com/workload-type` label to a ClusterQueue
   `cq-1` labeled `team=platform`.

2. `kueue_admitted_active_workloads` carries both `custom_team` (from the
   ClusterQueue) and `custom_workload_type` (from each workload). With 10 active
   `inference` workloads, 20 `training`, and 3 with some other value:

    ```
    kueue_admitted_active_workloads{cluster_queue="cq-1", ..., custom_team="platform", custom_workload_type="inference"} 10
    kueue_admitted_active_workloads{cluster_queue="cq-1", ..., custom_team="platform", custom_workload_type="training"} 20
    kueue_admitted_active_workloads{cluster_queue="cq-1", ..., custom_team="platform", custom_workload_type="kueue.x-k8s.io/_UNTRACKED_VALUE_"} 3
    ```

3. Aggregate by workload type:

    ```promql
    sum by (custom_workload_type) (kueue_admitted_active_workloads)
    ```

{{% alert title="Cardinality considerations" color="warning" %}}
Each unique combination of label values creates a separate time series in
Prometheus. Keep the number of distinct values low (e.g. team names, cost
centers, a small set of workload types) to avoid excessive cardinality. Avoid
using high-cardinality values such as user IDs or timestamps. For `Workload`
labels, list only the values you need in `trackedValues`; everything else is
grouped under `kueue.x-k8s.io/_UNTRACKED_VALUE_`.

When a label value on a ClusterQueue, LocalQueue, or Cohort changes, the
counters and histograms of that object keep their series under the old value
only if every custom label of that source kind sets `trackedValues`, so the
object can hold one series for each combination of tracked values it has
carried. Otherwise Kueue removes the old series, and they start again from zero
under the new value.
{{% /alert %}}

## What's next

- See [Prometheus Metrics](/docs/reference/metrics) for the full list of Kueue metrics.
- See [Common Grafana Queries](/docs/tasks/manage/observability/common_grafana_queries) for PromQL queries to monitor Kueue in Grafana.
