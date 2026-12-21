---
title: "Satellite Projects"
linkTitle: "Satellite Projects"
weight: 85
description: >
  Community-driven extensions and experimental controllers built on top of Kueue.
---

Satellite projects complement Kueue's core functionality with specialized controllers and integrations maintained outside the main binary.

## Experimental

The following experimental controllers are developed alongside Kueue but are not part of the main release. They demonstrate patterns for extending Kueue and provide opt-in capabilities for advanced use cases.

### Kueue Priority Booster

[Kueue Priority Booster](https://github.com/kubernetes-sigs/kueue/tree/main/cmd/experimental/kueue-priority-booster) implements time-sharing fairness. After a workload has been admitted for a configurable time, it lowers the effective priority of the workload once, by a fixed amount, via the Workload `spec.priorityBoost` field. This enables same-priority workloads to preempt each other after a configurable window under the `LowerPriority` preemption policy.

**Status:** Experimental  
**Build & Deploy:** Independent binary and Helm chart

## kueue-addons

The following projects are maintained in the [kueue-addons](https://github.com/kubernetes-sigs/kueue-addons) repository and released separately from Kueue.

### Kueue Populator

[Kueue Populator](https://github.com/kubernetes-sigs/kueue-addons/tree/main/extensions/kueue-populator) automatically creates `LocalQueue` resources in namespaces that match a `ClusterQueue`'s `namespaceSelector`. This simplifies provisioning for multi-tenant clusters where `LocalQueue`s should follow namespace lifecycle.

**Status:** Experimental  
**Build & Deploy:** Independent binary and Helm chart
