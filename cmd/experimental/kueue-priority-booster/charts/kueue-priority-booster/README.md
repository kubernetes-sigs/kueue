# kueue-priority-booster

Helm chart for deploying the experimental priority-boost controller.

## Install

```bash
helm install kueue-priority-booster ./charts/kueue-priority-booster \
  --namespace kueue-system \
  --create-namespace
```

## Values

Main values are under `kueuePriorityBooster`:

- `image.repository`, `image.tag`, `image.pullPolicy`, `imagePullSecrets`
- `config.timeSharing.interval` — after a workload is **admitted**, the controller waits this long before
  touching `spec.priorityBoost`. During the wait it **requeues** with `RequeueAfter`
  (roughly the remaining time); it does **not** rewrite the field on a timer. Once the window
  has passed while the workload stays admitted, the field is set **once** to `-timeSharing.negativeBoost` and
  left stable (no periodic updates) until admission changes, the workload falls out of selector /
  max priority, or the controller clears it.
- `config.timeSharing.negativeBoost` — unsigned magnitude; after the window Kueue sees `spec.priorityBoost` = `-timeSharing.negativeBoost`.
  Effective priority is `spec.priority` plus `spec.priorityBoost`
  (`pkg/util/priority.EffectivePriority`). Example: `spec.priority` = `1000`, `timeSharing.negativeBoost` =
  `100000` → boost `-100000` → effective priority `1000 + (-100000) = -99000`, which makes the
  running workload easier to preempt when within-cluster preemption uses lower effective priority.
  The boost is negative so the workload becomes *less* urgent; the Helm key stays positive as
  the magnitude used to lower effective priority.
- `config.timeSharing.ordering` — `DefaultOrder` (default) or `RoundRobin`. With `RoundRobin`, a workload
  preempted after its interval waits behind the workloads of the same priority that were already pending.
  It also needs the `YieldTime` feature gate enabled in kueue-controller-manager.
  See [Round-robin ordering](../../README.md#round-robin-ordering) for the full setup.
- `config.workloadSelector` — optional `LabelSelector`; workloads that do not match are not
  managed (boost cleared)
- `config.maxWorkloadPriority` — optional; workloads with higher `spec.priority` are excluded (omit key for no limit)
- `kueue.enabled` — optional bundled Kueue subchart
