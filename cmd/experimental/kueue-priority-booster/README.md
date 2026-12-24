# Kueue priority booster

The `kueue-priority-booster` is an experimental controller that implements a
time-sharing fairness mechanism for Kueue Workloads by decreasing their
effective priority after a configurable amount of time using the
Workload `spec.priorityBoost` field. The decrease can lead to preemption
issued by pending Workloads with the same priority. See KEP-7990 for the design
rationale.

Concretely: during an initial admit window the controller leaves
`spec.priorityBoost` **unset**, then applies a **negative** boost
after that window while the workload remains admitted, so same–base-priority
waiters can preempt under **`withinClusterQueue: LowerPriority`**.

## Purpose

In a `ClusterQueue` with a fixed quota, multiple workloads of the same priority
and unknown duration can starve peers. With **LowerPriority**, workloads with the
same effective priority do not preempt each other. During `timeSharingWindow` the
controller leaves the field unset, so the admitted workload keeps its base
effective priority. After the window, the controller sets a negative boost
so same–base-priority pending workloads can preempt it and take turns.
`timeSharing.ordering` sets where the preempted workload waits for its next turn:

- `DefaultOrder` (default): by its creation time, so ahead of the workloads
  created after it.
- `RoundRobin`: behind the workloads that were already pending.

**Why not `LowerOrNewerEqualPriority` or `Any`?** Those policies allow preemption
against equal or higher effective priority in ways that do not match this
“defer signal until after a minimum admit time” mechanism. This controller is
documented for **`withinClusterQueue: LowerPriority`**.

This component demonstrates an external policy controller for KEP-7990 (priority
boost signal). It is not part of the main Kueue binary and is deployed separately.

Treat it as a **plugin-style integration**: only one controller should reconcile
`spec.priorityBoost` for a given cluster; additional controllers would
fight over the same field.

**Requires**: the `PriorityBoost` feature gate enabled in Kueue, and the
`ClusterQueue` must use `withinClusterQueue: LowerPriority`.

## How It Works

```
Workload admitted
      │
      ▼
no boost                    ← same effective priority as peers; no same-priority
  (timeSharingWindow)            preemption under LowerPriority
      │
  [window elapses, still admitted]
      │
      ▼
boost = -negativeBoostValue         ← post-window preemption signal (magnitude = negativeBoostValue)
      │
  [workload no longer admitted]
      │
      ▼
boost cleared
```

`EffectivePriority = basePriority + boost`. With the field unset, boost is 0.
After the window, boost is `-negativeBoostValue`, lowering effective priority so peers
can preempt.

## Build

This directory is part of the root `sigs.k8s.io/kueue` Go module; there is no separate `go.mod` here.

```bash
make build
```

```bash
make test
```

Unit tests only (`./pkg/...`). Integration tests use envtest and Ginkgo:

```bash
make test-integration
```

Requires compiled CRDs from repo root first: `make compile-crd-manifests` (the `test-integration` target runs this automatically).

```bash
make image-build
```

## Deploy

```bash
kubectl apply -k config
```

## Configuration

The controller reads `--config` YAML:

| Field | Type | Default (in code) | Description |
|-------|------|-------------------|-------------|
| `timeSharing.interval` | duration | `"0"` | How long after admission to leave the boost **unset**. After that, while still admitted, set **negative** boost. `"0"` disables the controller behavior. |
| `timeSharing.negativeBoost` | int32 | `100000` | Magnitude of the **negative** boost after the window (stored as `-timeSharing.negativeBoost` in `spec.priorityBoost`). |
| `timeSharing.ordering` | string | `DefaultOrder` | `DefaultOrder` or `RoundRobin`. See [Round-robin ordering](#round-robin-ordering). Any other value makes the controller fail to start. |
| `workloadSelector` | `LabelSelector` | omit | If set, only workloads whose labels match are managed; others have any boost **removed**. |
| `maxWorkloadPriority` | int32 | omit | If set, workloads with `spec.priority` **greater** than this are out of scope (unset `spec.priority` is treated as `0`). |

Example manifests: `config/manager/controller_config_map.yaml`.

### Example

```yaml
timeSharing:
  interval: "30m"
  negativeBoost: 100000
  # ordering: RoundRobin
# workloadSelector:
#   matchLabels:
#     tier: batch
# maxWorkloadPriority: 1000
```

## Round-robin ordering

With `DefaultOrder`, Kueue orders a preempted workload by its creation time
when it returns to the queue, so it waits ahead of the workloads of the same
priority created after it. As a result, only the oldest workloads take turns.

With `ordering: RoundRobin`, the workloads of the same priority take turns in
the order they entered the queue. When the controller removes the negative
boost from a workload that used its interval and was preempted (`Evicted` with
reason `Preempted`), it also sets `spec.yieldTime` to the time when the
workload returned to the queue (the time when `QuotaReserved` became `False`),
and records a `YieldTimeSet` event. Kueue orders that workload by
`spec.yieldTime` within its `ClusterQueue`, so it waits behind the workloads of
the same priority that were already pending. A workload preempted before its
interval ends has no negative boost, so its `spec.yieldTime` does not change and
it keeps its place, unless it is still admitted when the interval ends.
See KEP-11980 for the design.

Round robin needs both of the following:

- Kueue: the `YieldTime` feature gate (alpha, disabled by default) enabled in
  kueue-controller-manager, in addition to `PriorityBoost`.
- This controller: `timeSharing.ordering: RoundRobin`.

Change both when you enable or disable round robin. The controller cannot see
the Kueue feature gates:

- If only `ordering: RoundRobin` is set, the controller writes `spec.yieldTime`,
  but Kueue does not use it, and the order stays as with `DefaultOrder`.
- If only `ordering` is set back to `DefaultOrder`, the `spec.yieldTime` values
  already written remain, and Kueue keeps ordering those workloads by them.

```yaml
# kueue-controller-manager Configuration
featureGates:
  PriorityBoost: true
  YieldTime: true
---
# kueue-priority-booster configuration
timeSharing:
  interval: "30m"
  ordering: RoundRobin
```

## Helm

Chart path: `charts/kueue-priority-booster`
