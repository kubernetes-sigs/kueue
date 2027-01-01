# KEP-12382: Dynamic Quota Orchestration

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: Dynamically adjust quota based on built-in plugins](#story-1-dynamically-adjust-quota-based-on-built-in-plugins)
    - [Story 2: Capacity discovered by an external controller](#story-2-capacity-discovered-by-an-external-controller)
    - [Story 3: Adjusting the discovered capacity before distributing as quota](#story-3-adjusting-the-discovered-capacity-before-distributing-as-quota)
    - [Story 4: Return to spec quota after the orchestrator stops](#story-4-return-to-spec-quota-after-the-orchestrator-stops)
    - [Story 5: Critical queues keep their quota when the capacity drops](#story-5-critical-queues-keep-their-quota-when-the-capacity-drops)
  - [Notes](#notes)
    - [Relation to KEP-9988](#relation-to-kep-9988)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [User confusion about effective quota](#user-confusion-about-effective-quota)
    - [Overcommitted quota after a capacity reduction](#overcommitted-quota-after-a-capacity-reduction)
    - [Quota above capacity after expiry](#quota-above-capacity-after-expiry)
    - [Quota above capacity with excluded objects](#quota-above-capacity-with-excluded-objects)
    - [An entry that matches no object has no effect](#an-entry-that-matches-no-object-has-no-effect)
    - [Upgrade and downgrade](#upgrade-and-downgrade)
- [Design Details](#design-details)
  - [Overview](#overview)
  - [Phase 1: Capacity Discovery](#phase-1-capacity-discovery)
  - [Phase 2: Quota Distribution](#phase-2-quota-distribution)
  - [APIs](#apis)
    - [ClusterQueue and Cohort effective quota](#clusterqueue-and-cohort-effective-quota)
    - [DynamicQuotaOrchestrator](#dynamicquotaorchestrator)
    - [DynamicQuotaOrchestrator status](#dynamicquotaorchestrator-status)
      - [Condition <code>EffectiveCapacityComputed</code> (Phase 1: Capacity Discovery)](#condition-effectivecapacitycomputed-phase-1-capacity-discovery)
      - [Condition <code>Distributed</code> (Phase 2: Quota Distribution)](#condition-distributed-phase-2-quota-distribution)
    - [CapacityProvider](#capacityprovider)
      - [Condition <code>CapacitySynchronized</code>](#condition-capacitysynchronized)
  - [Enablement](#enablement)
  - [Source of Truth for Quotas](#source-of-truth-for-quotas)
  - [Proportional distribution and rounding](#proportional-distribution-and-rounding)
  - [Effective quota construction](#effective-quota-construction)
  - [Order of effective quota updates](#order-of-effective-quota-updates)
  - [Excluded ClusterQueues and Cohorts](#excluded-clusterqueues-and-cohorts)
    - [Validation](#validation)
    - [Handling](#handling)
  - [Resource transformations and DRA resource mappings](#resource-transformations-and-dra-resource-mappings)
  - [Stale Effective Quota](#stale-effective-quota)
    - [Expiration with <code>expirationTime</code> (since v0.21)](#expiration-with-expirationtime-since-v021)
    - [Renewal](#renewal)
    - [Condition <code>EffectiveQuotaActive</code>](#condition-effectivequotaactive)
    - [Clock skew](#clock-skew)
  - [DQO Discovery-only mode](#dqo-discovery-only-mode)
  - [DQO Distribution mode](#dqo-distribution-mode)
  - [Soft validation of overlapping orchestrators](#soft-validation-of-overlapping-orchestrators)
  - [Validation for aggregated capacity](#validation-for-aggregated-capacity)
  - [Examples](#examples)
  - [Test Plan](#test-plan)
    - [Unit Tests](#unit-tests)
    - [Integration Tests](#integration-tests)
    - [E2E Tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha](#alpha)
    - [Beta](#beta)
    - [Stable](#stable)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [Internal quota transformation pipeline](#internal-quota-transformation-pipeline)
  - [Effective quota override in spec](#effective-quota-override-in-spec)
  - [Clearing expired effective quota](#clearing-expired-effective-quota)
  - [Expiry from the condition lastTransitionTime](#expiry-from-the-condition-lasttransitiontime)
  - [TTL as a <code>metav1.Duration</code>](#ttl-as-a-metav1duration)
  - [Store all distributed quota in DQO status](#store-all-distributed-quota-in-dqo-status)
  - [Sparse effective quota overrides](#sparse-effective-quota-overrides)
  - [One CRD per capacity provider](#one-crd-per-capacity-provider)
  - [Typed union of built-in providers](#typed-union-of-built-in-providers)
  - [CapacityProvider referencing namespaced config](#capacityprovider-referencing-namespaced-config)
  - [Nested ResourceCapacity for CapacitySnapshot](#nested-resourcecapacity-for-capacitysnapshot)
  - [Mark excluded objects on the ClusterQueue or Cohort](#mark-excluded-objects-on-the-clusterqueue-or-cohort)
  - [Exclude a Cohort without its subtree](#exclude-a-cohort-without-its-subtree)
  - [Distribute the whole capacity to the objects that are not excluded](#distribute-the-whole-capacity-to-the-objects-that-are-not-excluded)
  - [Write the spec quota as the effective quota of excluded objects](#write-the-spec-quota-as-the-effective-quota-of-excluded-objects)
  - [Ignore the effective quota of another orchestrator on excluded objects](#ignore-the-effective-quota-of-another-orchestrator-on-excluded-objects)
<!-- /toc -->

## Summary

This KEP introduces Dynamic Quota Orchestration (DQO), a mechanism for deriving
Kueue quota from capacity reported by one or more providers and optionally
distributing that capacity across a ClusterQueue/Cohort subtree.

The mechanism has two phases:

1. Discovery: Capacity providers publish normalized capacity through `CapacityProvider`
   objects. The `DynamicQuotaOrchestrator` aggregates capacity from the referenced
   providers. While aggregating the capacity from each proivder can be transformed
   by a fixed multiplier to indicate the portion of the capacity used for the actual quota distribution (phase 2).
2. Distribution: DQO proportionally distributes the
   aggregated capacity and writes the resulting effective quota to the status of
   each managed ClusterQueue and Cohort.

The ClusterQueue and Cohort specs remain the administrator-owned source of the
quota structure and distribution proportions. The scheduler uses
`status.effectiveQuotas`, when present, instead of `spec.resourceGroups`.

## Motivation

Kueue quota is currently static and is configured in ClusterQueue and Cohort
specs. Administrators must keep this quota synchronized with infrastructure or
capacity managed by another system.

Quota should adjust to available node capacity. This streamlines adding new
nodes because administrators do not need to update quota manually, and reduces
available quota when nodes go down.

MultiKueue is also expected to dynamically adjust capacity based on aggregated
capacity reported by its worker clusters.

### Goals

- Introduce a pluggable mechanism for dynamically adjusting quota based on the
  currently available capacity.
- Preserve ClusterQueue and Cohort specs as administrator-owned configuration.
- Enable temporary quota overrides for users who reserve autoscaler capacity
  for a time window and want quota to increase automatically during that
  window.
- Let administrators keep the configured quota of selected ClusterQueues and
  Cohorts in a managed subtree.

### Non-Goals

- Define detailed APIs for LocalCapacity, MultiKueueCapacity, or other capacity
  provider integrations. These capabilities are left to individual KEPs.

## Proposal

Introduce two cluster-scoped APIs:

- `CapacityProvider`, written by a capacity provider, containing normalized
  capacity in status; and
- `DynamicQuotaOrchestrator`, referencing the capacity providers to aggregate
  the capacity and distribute as quota within the referenced subtree.

Add `status.effectiveQuotas` to ClusterQueue and Cohort. The DQO controller owns
this status when identified by `orchestratorRef`. The scheduler uses the effective
quota structure when it is present.

### User Stories

#### Story 1: Dynamically adjust quota based on built-in plugins

As a cluster administrator, I would like quota to adjust automatically based on
available capacity. For example:

- capacity derived from nodes ([#10270]);
- capacity aggregated from MultiKueue worker clusters ([#9988]); or
- quota overridden during a temporary calendar window ([#8654]).

The exact set of built-in capacity plugins and their capabilities is left to
the individual KEPs that introduce them.

#### Story 2: Capacity discovered by an external controller

As a cluster administrator, I would like to write a custom controller that
discovers capacity using vendor-specific APIs and publishes it through a
`CapacityProvider`. For example, the controller may discover and expose
cluster-autoscaler capacity using vendor-specific APIs.

[#10270]: https://github.com/kubernetes-sigs/kueue/issues/10270
[#9988]: https://github.com/kubernetes-sigs/kueue/issues/9988
[#8654]: https://github.com/kubernetes-sigs/kueue/issues/8654

#### Story 3: Adjusting the discovered capacity before distributing as quota

As a cluster administrator I need to adjust the discored capacity
before distributing as quota.

Some of the situations:
- **Operational headroom** (e.g. 0.95 or 950m): when TAS is not used, leaving a small capacity buffer
can reduce the impact of node failures or resource fragmentation.
- **Capacity partitioning** (e.g. 0.5 or 500m, or fractional values like 0.555 or 555m): Allows sharing the discovered node capacity
between two CQs which are orchestrated by different DQO instances.
- **MultiKueue candidate overbooking** (e.g. 3): Setting the value above 1 can
be useful to compensate for the fact that sometimes large workloads holding
manager-side quota, without overbooking, can exhaust the manager-side quota and
prevent other feasible workloads from being considered. This may happen when the
workloads are inadmissible or are very picky about the worker cluster. See also
[this section](https://github.com/kubernetes-sigs/kueue/tree/main/keps/9988-multikueue-manager-quota-automation#potential-reasons-for-increasing-manager-quota) 
in the related "MultiKueue Manager Quota Automation" KEP.

The effectiveCapacityMultiplier parameter provides flexibility in translating observed
capacity into the effective capacity made available by Kueue for quota distribution.

#### Story 4: Return to spec quota after the orchestrator stops

As a cluster administrator, I configure `spec.resourceGroups` as the quota that
teams get when no orchestrator manages it. When a DQO stops distributing, I want
Kueue to go back to that quota by itself, after a bounded time. For example:

- The provider loses access to its capacity source and reports
  `CapacitySynchronized=False`, so `Distributed` becomes `False`.
- I delete the DQO or remove `capacityDistribution`, for example to hand the
  subtree to another orchestrator.
- I move a ClusterQueue out of the subtree.

Today Kueue keeps admitting workloads against the last effective quota until I
find each ClusterQueue and Cohort and clear its status by hand. A short outage
of the capacity source should not change the quota, so the fallback should wait
for a while instead of happening right away. I opt in and choose that wait with
`effectiveQuotasTTLSeconds` on the DQO.

#### Story 5: Critical queues keep their quota when the capacity drops

As a cluster administrator, I run ClusterQueues for critical and for best-effort
workloads in one Cohort, so that they can borrow from each other.
The cluster has 20000 GPUs.
The critical ClusterQueue has a nominal quota of 10000, and the other
ClusterQueues have 10000 in total.
When an outage reduces the capacity to 15000 GPUs, I want the critical
ClusterQueue to keep 10000, and the other ClusterQueues to share the remaining
5000.

Currently, DQO reduces all quotas in the same proportion, so the critical
ClusterQueue gets 7500.
If I move the critical ClusterQueue out of the subtree, it keeps its quota, but
it can no longer borrow from, or lend to, the other ClusterQueues.

```yaml
kind: DynamicQuotaOrchestrator
apiVersion: kueue.x-k8s.io/v1alpha1
metadata:
  name: production-capacity
spec:
  capacityDiscovery:
    providers:
    - name: local-nodes
  capacityDistribution:
    subtreeRootQuotaRef:
      kind: Cohort
      name: production
    excludedSubtreeRootQuotaRefs:
    - kind: ClusterQueue
      name: critical
```

The example needs the `DynamicQuotaOrchestration` feature gate, see
[Enablement](#enablement).
If the local-capacity controller of
[KEP-10270](../10270-dqo-local-capacity-provider/README.md) serves the
`local-nodes` CapacityProvider, the example also needs the
`DQOLocalCapacityProvider` feature gate.

### Notes

#### Relation to KEP-9988

For MultiKueue, DQO builds foundation to decomission the Alpha1 manager-quota controller
described in [KEP-9988](https://github.com/kubernetes-sigs/kueue/tree/main/keps/9988-multikueue-manager-quota-automation).
The mechanism will no longer update ClusterQueue's `.spec.resourceGroups`.

[KEP-17401](../17401-dqo-multikueue-provider/README.md), the Alpha2 stage of KEP-9988,
defines the integration-specific API and the migration.

### Risks and Mitigations

#### User confusion about effective quota

This risk is an intrinsic [drawback](#drawbacks) of the proposal due to separating
administrator-configured intent from controller-computed runtime state. 

This is particularly important because all scheduler decisions (admissions, preemptions,
scaling etc.) will consider the effective quotas, represented in `status.effectiveQuotas`,
instead of `spec.resourceGroups` where admins may be used to look.

**Mitigation tactics**:

- `status.effectiveQuotas` records its `orchestratorRef` field
useful for troubleshooting and observability.
- The new ClusterQueue/Cohort condition `EffectiveCapacityComputed` will increase
  discoverability of the flow.
- The documentation will describe the precedence between `spec.resourceGroups` and
`status.effectiveQuotas` and provide troubleshooting guidance.
- Quota metrics report the values actually used by Kueue components.

#### Overcommitted quota after a capacity reduction

As the capacity may fluctuate the workloads admitted at the peak points
are not actively evicted by Kueue. 

This risk arguably exists even before DQO, for example when:
1. admins adjust quota manually to reflect the capacity reduction.
2. admins re-org the stable capacity, for example introduction of a new team/tenant.
3. admins write their automated scripts for aligning quota with the actual capacity.

**Mitigation tactics**:

- observability: the use of metrics to report the committed quota, and the
  `status.effectiveQuotas` will allow admins to detect the anomalies when the workloads are overcommitted.

#### Quota above capacity after expiry

When a provider stays unavailable until the effective quota expires, Kueue goes
back to `spec.resourceGroups`. If the spec quota is higher than the capacity the
provider last reported, Kueue can admit new workloads above that capacity.

**Mitigation tactics**:

- expiration is opt-in. Leave `effectiveQuotasTTLSeconds` unset, or set a longer
  value up to 7 days, to keep the last distributed quota longer during an outage.
  Choose it before an outage. A change applies at the next successful
  distribution, so during an outage only clearing `expirationTime` by hand helps.
- set `spec.resourceGroups` to a quota that is safe to use without the orchestrator.

#### Quota above capacity with excluded objects

An excluded ClusterQueue or Cohort keeps its quota from `spec.resourceGroups`.
The sum of the quotas in the subtree can be above the capacity in two cases:

- The aggregated capacity is lower than the sum of the excluded quotas.
- An administrator raises the quota of an excluded object.
  The excluded object uses the new quota at once if it has no active effective
  quota.
  The other objects keep their last effective quota until the next
  reconciliation of the DQO.
  While DQO cannot distribute, they keep it until DQO distributes again or the
  quota expires.

Kueue can then admit workloads of the excluded ClusterQueues, or of other
ClusterQueues that borrow from the excluded objects, above the capacity.

**Mitigation tactics**:

- exclude only the ClusterQueues and Cohorts whose quota is safe to keep during
  an outage.
- raise the quota of an excluded object only while the DQO reports
  `Distributed=True`.
  This condition can be stale, see
  [Condition `Distributed`](#condition-distributed-phase-2-quota-distribution).
  After the change, for each `(ResourceFlavor, resource)` pair of an
  orchestrated flavor, check that the sum of the nominal quotas that Kueue uses
  in the subtree (active `status.effectiveQuotas`, or `spec.resourceGroups`
  when absent or inactive) is not above the aggregated capacity for that pair.
  If a sum stays above the capacity, lower the quota of the excluded object
  again.

#### An entry that matches no object has no effect

An administrator can misspell an entry of `excludedSubtreeRootQuotaRefs`, set
the wrong `kind`, or add the entry to a DQO that does not manage the object.
A DQO then continues to distribute quota to the object that the administrator
wanted to exclude.

**Mitigation tactics**:

- check the object after the DQO reports `Distributed=True`. An object that the
  entry excludes has no `status.effectiveQuotas`. If `status.effectiveQuotas`
  is set, its `orchestratorRef` names the orchestrator that manages the object.

#### Upgrade and downgrade

On upgrade, nothing expires. `effectiveQuotasTTLSeconds` is not set by default,
and existing `status.effectiveQuotas` have no `expirationTime`. The ClusterQueue and
Cohort controllers add `EffectiveQuotaActive=True` with reason `Issued` to
objects with `status.effectiveQuotas`. After an administrator
sets the field, an active DQO adds `expirationTime` on its next successful
distribution. Until then the effective quota does not expire, also when the DQO
cannot distribute. The DQO does not write `expirationTime` when
distribution fails, because it only writes effective quotas it has computed.
An effective quota left by a DQO deleted before the upgrade, or by a DQO that
cannot distribute, still requires administrator intervention.

On downgrade, older Kueue versions ignore `expirationTime` and the
`EffectiveQuotaActive` condition, so an expired effective quota becomes
effective again.

`excludedSubtreeRootQuotaRefs` is not set by default, so an upgrade does not
change the distribution of existing DQOs.
On downgrade, older Kueue versions ignore `excludedSubtreeRootQuotaRefs`, so
DQO distributes quota to the excluded objects again.

**Mitigation tactics**:

- clear expired `status.effectiveQuotas` before downgrading.
- if the excluded objects must keep the quota from `spec.resourceGroups`, make
  sure before downgrading that no distributing DQO has them in its subtree.
  To do this, move the objects, or remove `capacityDistribution` from each
  such DQO.
  Both leave existing `status.effectiveQuotas` in place, so afterwards remove
  the `status.effectiveQuotas` that an excluded object still has.

## Design Details

### Overview

DQO separates capacity discovery from quota distribution:

1. Providers convert their source-specific view into a common representation
   in `CapacityProvider.status.capacity`.
2. A DQO aggregates contributions from the providers referenced in
   `spec.capacityDiscovery.providers` per `(ResourceFlavor, resource)` pair.
3. If `capacityDistribution` is configured, the DQO computes proportional
   effective quota for all ClusterQueues and Cohorts in the referenced subtree
   that are not excluded.
4. The scheduler uses effective quota when evaluating workloads.

### Phase 1: Capacity Discovery

Each referenced `CapacityProvider` contributes capacity per
`(ResourceFlavor, resource)` pair. `effectiveCapacityMultiplier` controls how much of
the provider's reported capacity contributes to the aggregated capacity.

The resulting aggregate is exposed in `DynamicQuotaOrchestrator.status.effectiveCapacity`.

### Phase 2: Quota Distribution

When `spec.capacityDistribution` is present, the DQO distributes aggregated
capacity within the subtree rooted at the referenced ClusterQueue or Cohort.

The default policy is proportional distribution. For each
`(ResourceFlavor, resource)` pair, proportions come from the corresponding
quota configured by the administrator in ClusterQueue and Cohort
`spec.resourceGroups`.

The result for each managed object is represented as a complete
`ResourceGroup` list in `status.effectiveQuotas`. Other distribution policies may
be introduced in future KEP updates.

### APIs

First, we propose to extend the ClusterQueue and Cohort APIs with the field
which will allow external controllers to set the dynamic quota assignments,
effectively overriding the quotas set in spec.resourceGroups.

#### ClusterQueue and Cohort effective quota

```go
type ClusterQueueStatus struct {
    // ...

    // effectiveQuotas is used for scheduling instead of spec.resourceGroups when
    // present, unless the EffectiveQuotaActive condition is False.
    //
    // This field is alpha-level, and is ignored by Kueue when the DynamicQuotaOrchestration
    // feature gate is disabled.
    //
    // +optional
    EffectiveQuotas *EffectiveQuotaStatus `json:"effectiveQuotas,omitempty"`
}

type CohortStatus struct {
    // conditions hold the latest available observations of the Cohort
    // current state. Added for the EffectiveQuotaActive condition.
    //
    // +optional
    // +listType=map
    // +listMapKey=type
    // +patchStrategy=merge
    // +patchMergeKey=type
    // +kubebuilder:validation:MaxItems=16
    Conditions []metav1.Condition `json:"conditions,omitempty"`

    // ...

    // effectiveQuotas is used for scheduling instead of spec.resourceGroups when
    // present, unless the EffectiveQuotaActive condition is False.
    //
    // This field is alpha-level, and is ignored by Kueue when the DynamicQuotaOrchestration
    // feature gate is disabled.
    //
    // +optional
    EffectiveQuotas *EffectiveQuotaStatus `json:"effectiveQuotas,omitempty"`
}

type EffectiveQuotaStatus struct {
    // orchestratorRef identifies the component managing this value.
    //
    // +required
    OrchestratorRef EffectiveQuotaStatusOrchestratorRef `json:"orchestratorRef"`

    // resourceGroups is the effective quota used by the scheduler.
    // An empty list is a valid complete override and does not cause fallback to
    // spec.resourceGroups.
    //
    // +listType=atomic
    // +kubebuilder:validation:MaxItems=16
    ResourceGroups []ResourceGroup `json:"resourceGroups"`

    // expirationTime is the time after which the effective quota expires.
    // Kueue then ignores resourceGroups and uses spec.resourceGroups.
    // The managing component extends it while it keeps managing the quota.
    // When omitted, the effective quota does not expire.
    //
    // +optional
    ExpirationTime *metav1.Time `json:"expirationTime,omitempty"`
}

type EffectiveQuotaStatusOrchestratorRef struct {
    // apiGroup is the group for the resource representing the manager.
    // +required
    // +kubebuilder:validation:MaxLength=253
    // +kubebuilder:validation:MinLength=1
  	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	  APIGroup string `json:"apiGroup,omitempty"`

    // kind is the type of the manager setting the effective quota.
    // +required
    // +kubebuilder:validation:MaxLength=63
    // +kubebuilder:validation:MinLength=1
    // +kubebuilder:validation:Pattern="^(?i)[a-z]([-a-z0-9]*[a-z0-9])?$"
    Kind string `json:"kind"`

    // name is the name of the manager setting the effective quota.
    // +required
    // +kubebuilder:validation:MinLength=1
    // +kubebuilder:validation:MaxLength=253
    // +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
    Name string `json:"name"`
}
```

The condition that tells whether the effective quota is in effect, set on
`ClusterQueue.status.conditions` and `Cohort.status.conditions`:

```go
const (
    // EffectiveQuotaActive indicates whether status.effectiveQuotas is in effect.
    // When False, Kueue ignores status.effectiveQuotas and uses
    // spec.resourceGroups. It is set on ClusterQueues and Cohorts while
    // status.effectiveQuotas is set and the DynamicQuotaOrchestration feature
    // gate is enabled.
    EffectiveQuotaActive string = "EffectiveQuotaActive"
)

// EffectiveQuotaActive condition reasons.
const (
    // EffectiveQuotaActiveReasonIssued means status.effectiveQuotas was set, or
    // status.effectiveQuotas.expirationTime was removed after it passed.
    // The condition is True.
    EffectiveQuotaActiveReasonIssued = "Issued"
    // EffectiveQuotaActiveReasonRenewed means status.effectiveQuotas.expirationTime
    // was moved to the future after it passed. The condition is True.
    EffectiveQuotaActiveReasonRenewed = "Renewed"
    // EffectiveQuotaActiveReasonExpired means status.effectiveQuotas.expirationTime
    // has passed. The condition is False.
    EffectiveQuotaActiveReasonExpired = "Expired"
)
```

#### DynamicQuotaOrchestrator

Next we introduce the main new API and controller responsible for the 
discovery and distribution of the capacity.

```go
type DynamicQuotaOrchestrator struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`

    Spec   DynamicQuotaOrchestratorSpec   `json:"spec,omitempty"`
    Status DynamicQuotaOrchestratorStatus `json:"status,omitempty"`
}

type DynamicQuotaOrchestratorSpec struct {
    // capacityDiscovery specifies capacity aggregation.
    //
    // +required
    CapacityDiscovery CapacityDiscovery `json:"capacityDiscovery"`

    // capacityDistribution specifies how aggregated capacity is distributed.
    // When omitted, the DQO is discovery-only: it reports aggregated capacity
    // but does not write effectiveQuotas status.
    //
    // +optional
    CapacityDistribution *CapacityDistribution `json:"capacityDistribution,omitempty"`
}

type CapacityDiscovery struct {
    // providers lists CapacityProvider objects consumed by this DQO.
    //
    // +listType=map
    // +listMapKey=name
    // +kubebuilder:validation:MinItems=1
    // +kubebuilder:validation:MaxItems=8
    Providers []CapacityDiscoveryProviderContribution `json:"providers"`
}

type CapacityDiscoveryProviderContribution struct {
    // name identifies a CapacityProvider.
    Name CapacityProviderName `json:"name"`

    // effectiveCapacityMultiplier specifies the multiplier applied to the
    // discovered capacity from this provider. It defaults to 1.
    //
    // +optional
    // +kubebuilder:default=1
    // +kubebuilder:validation:XValidation:rule="quantity(self).sign() >= 0",message="effectiveCapacityMultiplier must be non-negative"
    EffectiveCapacityMultiplier *resource.Quantity `json:"effectiveCapacityMultiplier,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.excludedSubtreeRootQuotaRefs) || !self.excludedSubtreeRootQuotaRefs.exists(e, e.kind == self.subtreeRootQuotaRef.kind && e.name == self.subtreeRootQuotaRef.name)",message="excludedSubtreeRootQuotaRefs must not contain subtreeRootQuotaRef"
// +kubebuilder:validation:XValidation:rule="self.subtreeRootQuotaRef.kind != 'ClusterQueue' || !has(self.excludedSubtreeRootQuotaRefs) || size(self.excludedSubtreeRootQuotaRefs) == 0",message="excludedSubtreeRootQuotaRefs must be empty when subtreeRootQuotaRef.kind is ClusterQueue"
type CapacityDistribution struct {
    // subtreeRootQuotaRef identifies the root of the quota subtree.
    //
    // +required
    SubtreeRootQuotaRef CapacityDistributionSubtreeRootRef `json:"subtreeRootQuotaRef"`

    // excludedSubtreeRootQuotaRefs lists the ClusterQueues and Cohorts in the
    // subtree that keep the quota from spec.resourceGroups. An entry for a
    // Cohort in the subtree also excludes all ClusterQueues and Cohorts below
    // that Cohort.
    // DQO does not write status.effectiveQuotas of an excluded object, and
    // removes the status.effectiveQuotas that it owns or can take over. DQO
    // does not distribute while another orchestrator owns
    // status.effectiveQuotas of an excluded object. For each flavor and
    // resource, DQO subtracts the nominal quota of the excluded objects from
    // the effective capacity, and distributes the rest to the other objects
    // in the subtree. The other objects get zero when the excluded quota is
    // higher than the effective capacity.
    // An entry that matches no ClusterQueue or Cohort in the subtree has no
    // effect. The list must not contain subtreeRootQuotaRef, and must be
    // empty when subtreeRootQuotaRef is a ClusterQueue.
    // When omitted or empty, no objects are excluded.
    //
    // +optional
    // +listType=map
    // +listMapKey=kind
    // +listMapKey=name
    // +kubebuilder:validation:MaxItems=64
    ExcludedSubtreeRootQuotaRefs []CapacityDistributionSubtreeRootRef `json:"excludedSubtreeRootQuotaRefs,omitempty"`

    // effectiveQuotasTTLSeconds is how long, in seconds, the effective quota
    // written by this DQO stays valid without renewal. When set, DQO sets
    // status.effectiveQuotas.expirationTime to the time it writes the effective quota
    // plus this value, and renews it while distribution keeps succeeding.
    // When not set, DQO writes the effective quota without expirationTime, so it
    // does not expire. A change applies the next time DQO writes the effective
    // quota, so during an outage an existing expirationTime stays as it is.
    //
    // Must be between 60 (1 minute) and 604800 (7 days).
    // +optional
    // +kubebuilder:validation:Minimum=60
    // +kubebuilder:validation:Maximum=604800
    EffectiveQuotasTTLSeconds *int32 `json:"effectiveQuotasTTLSeconds,omitempty"`
}

type SubtreeRootRefKind string

const (
    ClusterQueueSubtreeRootRefKind SubtreeRootRefKind = "ClusterQueue"
    CohortSubtreeRootRefKind       SubtreeRootRefKind = "Cohort"
)

type CapacityDistributionSubtreeRootRef struct {
    // kind indicates the kind of the quota node, i.e. ClusterQueue or Cohort.
    // 
    // +required
    // +kubebuilder:validation:Enum=ClusterQueue;Cohort
    Kind SubtreeRootRefKind `json:"kind"`

    // name indicates the name of the quota node, i.e. ClusterQueue or Cohort.
    // +kubebuilder:validation:MinLength=1
    // +kubebuilder:validation:MaxLength=253
    // +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
    Name string             `json:"name"`
}

// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
type CapacityProviderName string
```

#### DynamicQuotaOrchestrator status

```go
type DynamicQuotaOrchestratorStatus struct {
    // effectiveCapacity is the capacity aggregated from the referenced providers.
    //
    // +optional
    EffectiveCapacity *EffectiveCapacity `json:"effectiveCapacity,omitempty"`

    // conditions represents the current state of the DQO.
    //
    // +optional
    // +listType=map
    // +listMapKey=type
    // +patchStrategy=merge
    // +patchMergeKey=type
    // +kubebuilder:validation:MaxItems=16
    Conditions []metav1.Condition `json:"conditions,omitempty"`
}

type EffectiveCapacity struct {
    // flavors contains capacity per flavor and resource.
    //
    // +listType=map
    // +listMapKey=name
    // +kubebuilder:validation:MaxItems=128
    Flavors []EffectiveCapacityFlavor `json:"flavors"`
}

type EffectiveCapacityFlavor struct {
    // name identifies the ResourceFlavor whose capacity is reported.
    //
    // +required
    Name ResourceFlavorReference `json:"name"`

    // resources contains total capacity by resource name.
    //
    // +required
    // +kubebuilder:validation:XValidation:rule="size(self) <= 64",message="resource capacity must have at most 64 entries"
    // +kubebuilder:validation:XValidation:rule="self.all(r, type(self[r]) == string ? quantity(self[r]).sign() >= 0 : self[r] >= 0)",message="resource capacity must be non-negative"
    Resources corev1.ResourceList `json:"resources"`
}

// DynamicQuotaOrchestrator condition types and reasons
const (
    // DynamicQuotaOrchestratorEffectiveCapacityComputed indicates whether status.effectiveCapacity
    // is successfully aggregated from all referenced CapacityProviders.
    DynamicQuotaOrchestratorEffectiveCapacityComputed string = "EffectiveCapacityComputed"

    // DynamicQuotaOrchestratorReasonComputed indicates that effective capacity was aggregated successfully.
    DynamicQuotaOrchestratorReasonComputed string = "Computed"

    // DynamicQuotaOrchestratorReasonProviderNotReady indicates a referenced CapacityProvider is not synchronized
    // or its CapacitySynchronized condition does not observe the current CapacityProvider generation.
    DynamicQuotaOrchestratorReasonProviderNotReady string = "ProviderNotReady"

    // DynamicQuotaOrchestratorReasonAggregationFailed indicates aggregation failed (e.g. multiplier application error, math overflow, or capacity limits exceeded).
    DynamicQuotaOrchestratorReasonAggregationFailed string = "AggregationFailed"

    // DynamicQuotaOrchestratorDistributed indicates whether status.effectiveQuotas has been
    // successfully computed and distributed across the referenced subtree.
    // This condition is only present when spec.capacityDistribution is configured.
    DynamicQuotaOrchestratorDistributed string = "Distributed"

    // DynamicQuotaOrchestratorReasonQuotasDistributed indicates all effective quotas were successfully applied.
    DynamicQuotaOrchestratorReasonQuotasDistributed string = "QuotasDistributed"

    // DynamicQuotaOrchestratorReasonDistributionIncomplete indicates that a quota
    // status write failed; the distributed allocation may be partially applied.
    DynamicQuotaOrchestratorReasonDistributionIncomplete string = "DistributionIncomplete"

    // DynamicQuotaOrchestratorReasonEffectiveCapacityNotComputed indicates distribution was skipped because Phase 1 discovery is not ready.
    DynamicQuotaOrchestratorReasonEffectiveCapacityNotComputed string = "EffectiveCapacityNotComputed"

    // DynamicQuotaOrchestratorReasonConflictingDynamicQuotaOrchestrator indicates this DQO was deactivated by soft validation.
    DynamicQuotaOrchestratorReasonConflictingDynamicQuotaOrchestrator string = "ConflictingDynamicQuotaOrchestrator"

    // DynamicQuotaOrchestratorReasonEffectiveQuotasConflict indicates another controller owns status.effectiveQuotas on a target queue.
    DynamicQuotaOrchestratorReasonEffectiveQuotasConflict string = "EffectiveQuotasConflict"

    // DynamicQuotaOrchestratorReasonMisconfigured indicates a configuration or reference error in spec.
    DynamicQuotaOrchestratorReasonMisconfigured string = "Misconfigured"
)
```

The DQO reports conditions reflecting its two-phase lifecycle:

##### Condition `EffectiveCapacityComputed` (Phase 1: Capacity Discovery)

Tracks whether aggregated capacity was successfully computed and written to `status.effectiveCapacity`.

| Status | Reason | Description |
|---|---|---|
| `True` | `Computed` | Aggregated capacity calculated and written to `status.effectiveCapacity`. |
| `False` | `ProviderNotReady` | One or more referenced `CapacityProvider` objects lack `CapacitySynchronized=True` for their current `metadata.generation` (including a stale or unset `ObservedGeneration`). |
| `False` | `AggregationFailed` | Aggregated capacity calculation failed (e.g. multiplier application error, arithmetic overflow, or exceeded flavor/resource limits). |
| `False` | `Misconfigured` | One or more `CapacityProvider` objects referenced in `spec.capacityDiscovery.providers` do not exist. |

##### Condition `Distributed` (Phase 2: Quota Distribution)

Tracks whether effective quota was distributed across the subtree. **This condition is omitted when `spec.capacityDistribution` is omitted (Discovery-only mode).**

| Status | Reason | Description |
|---|---|---|
| `True` | `QuotasDistributed` | Proportional distribution calculated, `status.effectiveQuotas` updated on the ClusterQueues and Cohorts in the subtree that are not excluded, and removed from the excluded ones. |
| `Unknown` | `DistributionIncomplete` | A ClusterQueue or Cohort effective-quota status update or removal failed. Some participants may have new allocations while others retain old allocations; the controller retries reconciliation. This condition is recorded only if the DQO status update succeeds. |
| `False` | `EffectiveCapacityNotComputed` | Distribution skipped because Phase 1 discovery is not ready (`EffectiveCapacityComputed != True`). |
| `False` | `ConflictingDynamicQuotaOrchestrator` | Deactivated by soft validation because an ancestor DQO has priority. |
| `False` | `EffectiveQuotasConflict` | A ClusterQueue or Cohort in the subtree, excluded or not, already has `status.effectiveQuotas.orchestratorRef` owned by a different orchestrator. |
| `False` | `Misconfigured` | The `ClusterQueue` or `Cohort` specified in `spec.capacityDistribution.subtreeRootQuotaRef` does not exist. |

When a participant quota status write fails, the controller attempts to report
`Distributed=Unknown/DistributionIncomplete` instead of leaving a stale success
result. This requires the DQO status update to succeed; if that update also
fails, the previously persisted condition can remain unchanged until a later
reconciliation. A successful retry restores `True/QuotasDistributed`.

Read/list errors returned before `applyEffectiveQuotas` without setting a
condition (for example, a transient DQO listing error) leave the previous
`Distributed` condition unchanged. This is different from handled validation
outcomes: an unsupported or missing subtree root explicitly sets
`False/Misconfigured`, and a quota ownership conflict sets
`False/EffectiveQuotasConflict`.

A participant write failure can also move a previously `Distributed=False`
orchestrator to `Unknown` when it reaches the quota write phase. Ownership
checks treat only `False` as deactivated; `Unknown` is not deactivated. This
may prevent a lower-precedence orchestrator from taking over retained quotas
even after a successful retry: that retry sets `Distributed=True`, which still
counts as active for ownership checks. Explicit deactivation (`False`) or an
applicable ownership-precedence exception can permit takeover.
The following diagram shows the relevant transitions (other validation outcomes
can set `False`):

```mermaid
stateDiagram-v2
    state "True / QuotasDistributed" as distributed
    state "False / deactivated" as deactivated
    state "Unknown / DistributionIncomplete" as incomplete
    distributed --> incomplete: Participant quota write fails
    deactivated --> incomplete: Participant quota write fails
    distributed --> distributed: Pre-write read/list error
    deactivated --> deactivated: Pre-write read/list error
    incomplete --> distributed: Successful retry
```

`Unknown` is a reporting state, not an admission barrier or an atomic commit:
Kueue continues using any persisted `status.effectiveQuotas` values, which may
represent different allocation versions until a retry succeeds. In particular,
this status change alone does not prevent transient overcommit during
redistribution. See [Order of effective quota updates](#order-of-effective-quota-updates)
for the values that Kueue can use in the meantime.

This set of condition types and reasons is provisional for Alpha and will be re-evaluated in Beta based on user and operational feedback.

#### CapacityProvider

`CapacityProvider` is the common status API for all capacity providers. A
provider may use its own configuration CRD and reference it through
`spec.parameters`; DQO does not read or validate that object.

```go
type CapacityProvider struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`

    Spec   CapacityProviderSpec   `json:"spec,omitempty"`
    Status CapacityProviderStatus `json:"status,omitempty"`
}

type CapacityProviderSpec struct {
    // orchestratedFlavors identifies the ResourceFlavors for which this provider may
    // publish capacity. DQO ignores entries in status.capacity.flavors whose
    // names are not listed here.
    //
    // +listType=map
    // +listMapKey=name
    // +kubebuilder:validation:MinItems=1
    // +kubebuilder:validation:MaxItems=64
    OrchestratedFlavors []CapacityProviderOrchestratedFlavor `json:"orchestratedFlavors"`

    // controllerName identifies the controller publishing capacity. 
    // This field is immutable.
    //
    // +required
    // +kubebuilder:validation:XValidation:rule="self == oldSelf", message="field is immutable"
    ControllerName CapacityProviderControllerName `json:"controllerName"`

    // parameters optionally references implementation-specific configuration.
    // DQO does not read or validate the referenced object.
    //
    // +optional
    Parameters *CapacityProviderParametersReference `json:"parameters,omitempty"`
}

// CapacityProviderOrchestratedFlavor identifies a flavor managed by a provider.
// The container allows the mapping to be extended in a future API version.
type CapacityProviderOrchestratedFlavor struct {
    // name identifies the ResourceFlavor managed by this provider.
    //
    // +required
    Name ResourceFlavorReference `json:"name"`
}

type CapacityProviderParametersReference struct {
	// apiGroup is the group for the resource being referenced.
	// +required
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	APIGroup string `json:"apiGroup,omitempty"`
	// kind is the type of the resource being referenced.
	// +required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern="^(?i)[a-z]([-a-z0-9]*[a-z0-9])?$"
	Kind string `json:"kind,omitempty"`
	// name is the name of the resource being referenced.
	// +required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
	Name string `json:"name,omitempty"`
}

type CapacityProviderStatus struct {
    // capacity is the normalized capacity published by the provider.
    //
    // +optional
    Capacity *CapacityProviderNormalizedCapacity `json:"capacity,omitempty"`

    // conditions represents the current state of this provider.
    //
    // +optional
    // +listType=map
    // +listMapKey=type
    // +patchStrategy=merge
    // +patchMergeKey=type
    // +kubebuilder:validation:MaxItems=16
    Conditions []metav1.Condition `json:"conditions,omitempty"`
}

type CapacityProviderNormalizedCapacity struct {
    // flavors contains capacity per flavor and resource.
    //
    // +listType=map
    // +listMapKey=name
    // +kubebuilder:validation:MaxItems=64
    Flavors []CapacityProviderNormalizedCapacityFlavor `json:"flavors"`
}

type CapacityProviderNormalizedCapacityFlavor struct {
    // name identifies the ResourceFlavor whose capacity is reported.
    //
    // +required
    Name ResourceFlavorReference `json:"name"`

    // resources contains total capacity by resource name.
    //
    // +required
    // +kubebuilder:validation:XValidation:rule="size(self) <= 64",message="resource capacity must have at most 64 entries"
    // +kubebuilder:validation:XValidation:rule="self.all(r, type(self[r]) == string ? quantity(self[r]).sign() >= 0 : self[r] >= 0)",message="resource capacity must be non-negative"
    Resources corev1.ResourceList `json:"resources"`
}

// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=253
type CapacityProviderControllerName string

// CapacityProvider condition types and reasons
const (
    // CapacityProviderCapacitySynchronized indicates whether status.capacity is synchronized
    // with observations from the underlying capacity source.
    CapacityProviderCapacitySynchronized string = "CapacitySynchronized"

    // CapacityProviderReasonSynchronized indicates that capacity was successfully observed and published.
    CapacityProviderReasonSynchronized string = "Synchronized"

    // CapacityProviderReasonSourceUnavailable indicates that the controller cannot reach the capacity source.
    CapacityProviderReasonSourceUnavailable string = "SourceUnavailable"

    // CapacityProviderReasonInvalidCapacity indicates that observed capacity contained negative or corrupt quantities.
    CapacityProviderReasonInvalidCapacity string = "InvalidCapacity"

    // CapacityProviderReasonMisconfigured indicates that spec parameters or flavor mappings are invalid.
    CapacityProviderReasonMisconfigured string = "Misconfigured"
)
```

##### Condition `CapacitySynchronized`

Tracks whether `status.capacity` is freshly synchronized with the observed capacity source:

| Status | Reason | Description |
|---|---|---|
| `True` | `Synchronized` | `status.capacity` is freshly synchronized with the observed capacity source for the current provider generation. |
| `False` | `SourceUnavailable` | The provider controller cannot query or reach the backend source (e.g., node API, cloud endpoint, or MultiKueue worker cluster). |
| `False` | `InvalidCapacity` | Discovered capacity contained negative, unparseable, or illegal resource quantities. |
| `False` | `Misconfigured` | The `spec.parameters` reference or `spec.orchestratedFlavors` configuration is invalid. |

Controllers publishing `CapacityProvider` status must set the `CapacitySynchronized` condition's `ObservedGeneration` to the provider's current `metadata.generation` when publishing capacity for the current specification. DQO treats a missing, zero, or mismatched generation as not ready for any nonzero current generation, even if the condition is `True`. Discovery resumes once a current-generation `True` condition is reported; existing applied effective quotas are not revoked immediately while discovery is not ready. They are not renewed either, so they expire at `expirationTime` when it is set (see [Stale Effective Quota](#stale-effective-quota)).

This set of condition types and reasons is provisional for Alpha and will be re-evaluated in Beta based on user and operational feedback.

### Enablement

The feature is opted-in by creation of the DynamicQuotaOrchestrator instance.

Additionally, in the early versions of the feature its enablement is controlled
by the DynamicQuotaOrchestration feature gate. This FG is responsible 
in particular for:
1. registration and start of the `DynamicQuotaOrchestration` controller
2. effectiveness of the `status.effectiveQuotas` field. When the FG is disabled
the field is inactive even if populated.
3. expiration of effective quota, including the `EffectiveQuotaActive` condition
(see [Stale Effective Quota](#stale-effective-quota)). No separate feature gate is added.

### Source of Truth for Quotas

The source of truth for quotas in Kueue components, such as scheduler or metric reporters,
is defined as follows:
1. when `DynamicQuotaOrchestration` feature gate is enabled and `status.effectiveQuotas` is
  defined, and the object does not have the `EffectiveQuotaActive=False` condition,
  then use `status.effectiveQuotas.resourceGroups`
2. otherwise use `spec.resourceGroups`

An update to the effective quotas refreshes the scheduler cache
for the affected ClusterQueues or Cohorts, and requests retry of affected inadmissible
workloads.

This entails:
- all scheduler decisions (preemptions, admission, scaling of Jobs, etc.) consider the
effective quotas defined in `status.effectiveQuotas.resourceGroups` as they would
consider `.spec.resourceGroups` otherwise.
- the presence of `status.effectiveQuotas` indicates the effective quotas,
even if `.resourceGroups` is empty, ie. `.status.effectiveQuotas.resourceGroups: []`
exposes no quota resource groups as `spec.resourceGroups: []` would.
- the metrics such as `kueue_cluster_queue_nominal_quota`,
`borrowing_limit` or `cohort_subtree_quota` will report using
`status.effectiveQuotas.resourceGroups` when (1.) is satisfied.

### Proportional distribution and rounding

Effective quota is computed independently for each `(ResourceFlavor, Resource)`
pair. Each pair defines a separate distribution slice.

For a given slice, every ClusterQueue or Cohort in the managed subtree that
defines the pair in `spec.resourceGroups` participates in the distribution. 

For example, if the configured nominal quotas are `100` for `cq1` and `200` for
`cq2`, and the aggregated capacity is `600`, the resulting effective quotas are
`200` and `400`, respectively.

Excluded ClusterQueues and Cohorts do not participate, see
[Excluded ClusterQueues and Cohorts](#excluded-clusterqueues-and-cohorts).

The ideal result may not be representable in the integral units, so 
Kueue uses the largest-remainder method:
- Compute every ideal allocation and round it down.
- Subtract the sum of the rounded allocations from the aggregated capacity, the
  result is the expected capacity which can be collected from the fractional remainders.
- Collect the capacity in descending order of the fractional remainders.

Equal remainders are resolved by the UUIDs of the ClusterQueue or Cohorts.

For example, distributing 10 units among three ClusterQueues initially assigns
3 units to each. After the largest-remainder method we obtain: 4, 3, and 3.
Here the value 4 is picked for the ClusterQueue with the smallest UUID.

For CPU the distribution unit is milliCPU (1m), while for other resources - 1.
For example, one byte for memory or one item for an extended scalar resource.

### Effective quota construction

For each managed ClusterQueue or Cohort, DQO constructs `status.effectiveQuotas.resourceGroups`
by copying `spec.resourceGroups`. It then overlays nominalQuota for `(ResourceFlavor, resource)` 
pairs of every flavor present in `status.effectiveCapacity`.

`status.effectiveCapacity` contains every flavor listed in `spec.orchestratedFlavors` of the
specified providers, with the union of the resources they report for it; a flavor that no
provider reports capacity for is present with an empty `resources` map. A provider orchestrates
all resources of its flavors (partial orchestration of a flavor for a subset of resources is not
supported), so a pair of a present flavor that is missing from its `resources` is distributed as
zero capacity. This lets a provider report that capacity disappeared (for example, all nodes of
a flavor left) by omitting it. A pair of a flavor that no specified provider orchestrates remains
unchanged from `spec.resourceGroups`.

Specifically, `status.effectiveQuotas` does not override the administrator-configured
borrowing or lending limits. DQO treats borrowingLimit and lendingLimit as absolute quantities
and does not scale them proportionally with nominalQuota.

More precisely, borrowingLimit is copied unchanged. A non-null lendingLimit is copied unchanged
for Cohorts, but capped at the effective nominalQuota for ClusterQueues.

This behavior is subject to be re-evaluated in the later releases.

### Order of effective quota updates

DQO updates `status.effectiveQuotas` one ClusterQueue or Cohort at a time.
If the scheduler sees a decrease before the corresponding increase, total
quota can fall below usage and trigger unnecessary preemptions.

For Alpha, DQO writes each object's quotas together at most once per
reconciliation. Changes to `nominalQuota` determine the write order.
Removing a positive quota counts as a decrease.

1. Increases only.
2. Mixed changes (both increases and decreases).
3. Decreases only or unchanged quotas, including expirationTime renewals.

If an increase-only or mixed update fails, DQO stops applying quota changes
for the remainder of the reconciliation. If a decrease-only update fails, DQO
continues with the remaining updates.

DQO retries failed reconciliations by recomputing the distribution from the
current state. Successful updates remain in effect.

### Excluded ClusterQueues and Cohorts

`spec.capacityDistribution.excludedSubtreeRootQuotaRefs` lists the ClusterQueues
and Cohorts in the subtree that keep the quota from `spec.resourceGroups`.
An entry for a Cohort in the subtree also excludes all ClusterQueues and Cohorts below it.
The excluded objects stay in the Cohort tree, so they borrow and lend as before.

#### Validation

Kueue rejects a DynamicQuotaOrchestrator whose `excludedSubtreeRootQuotaRefs`:
- has more than 64 entries;
- has two entries with the same `kind` and `name`;
- contains `subtreeRootQuotaRef`; or
- is not empty while `subtreeRootQuotaRef` is a ClusterQueue, because a
  ClusterQueue has no objects below it.

The field is mutable.
Kueue accepts an entry that matches no ClusterQueue or Cohort in the subtree.
Such an entry has no effect.
No separate feature gate is added.

#### Handling

DQO does not write `status.effectiveQuotas` of an excluded ClusterQueue or
Cohort.
It applies the same ownership check to an excluded object as to the other
objects in the subtree, see
[Condition `Distributed`](#condition-distributed-phase-2-quota-distribution):
- If the check passes, DQO removes `status.effectiveQuotas` of the excluded
  object.
  Examples are a quota that this DQO wrote before the object was excluded, and
  a quota of a deactivated DQO with a lower root.
- If the check fails, DQO reports `Distributed=False` with reason
  `EffectiveQuotasConflict` and does not distribute.
  For example, a controller that is not a DQO owns `status.effectiveQuotas` of
  the excluded object.

As a result, an excluded object uses the quota from `spec.resourceGroups` while
`Distributed` is `True`.

For each `(ResourceFlavor, resource)` pair of an orchestrated flavor, DQO
subtracts the nominal quotas that the excluded objects have in
`spec.resourceGroups` from the aggregated capacity.
It distributes the rest to the other objects in the subtree, see
[Proportional distribution and rounding](#proportional-distribution-and-rounding).
If the excluded quotas are higher than the aggregated capacity, the other
objects get zero.
A successful distribution still reports `Distributed=True` in this case.
Beta re-evaluates reporting when excluded quotas exceed the aggregated
capacity.

For example, the aggregated capacity is `15000`, and the nominal quotas are
`10000` for `critical`, `6000` for `cq1` and `4000` for `cq2`.
If `critical` is excluded, it keeps `10000`, and DQO distributes the remaining
`5000` as `3000` to `cq1` and `2000` to `cq2`.

When DQO removes `status.effectiveQuotas` of an excluded object, the quota of
the object changes from the quota that Kueue uses now to the quota in
`spec.resourceGroups`.
DQO orders the removal by this change, see
[Order of effective quota updates](#order-of-effective-quota-updates).
After a failed update or removal with an increase, DQO defers the remaining
quota changes and removals to the next reconciliation.
If a removal fails, DQO reports `Distributed=Unknown` with reason
`DistributionIncomplete` and retries.

DQO removes `status.effectiveQuotas` only when it distributes.
While `Distributed` is `False`, an excluded object keeps the
`status.effectiveQuotas` that it has, see
[Stale Effective Quota](#stale-effective-quota).

When an administrator removes an entry, DQO distributes quota to the object
again at the next reconciliation.

When the `DynamicQuotaOrchestration` feature gate is disabled, the DQO
controller does not run, so Kueue ignores the list.
After the feature gate is enabled again, Kueue uses the `status.effectiveQuotas`
that an excluded object still has, until DQO removes it or it expires.

[Soft validation of overlapping orchestrators](#soft-validation-of-overlapping-orchestrators)
does not consider the list.
A DQO whose subtree root is excluded by a DQO with a higher root stays
deactivated.

### Resource transformations and DRA resource mappings

DQO does not apply resource transformations or DRA resource mappings during capacity aggregation or distribution.

Instead, the responsibilities are handled at the existing system boundaries:
1. **CapacityProvider controllers** discover underlying resources (such as physical nodes, accelerator devices, or DRA `ResourceSlice` objects) and publish them as normalized `(ResourceFlavor, resource)` pairs into `CapacityProvider.status.capacity`.
2. **DQO controller** operates strictly on normalized `(ResourceFlavor, resource)` tuples to compute `status.effectiveQuotas.resourceGroups`.
3. **Kueue Scheduler** applies any administrator-configured `resourceTransformations` and DRA `resourceMappings`
when evaluating and admitting workloads against `status.effectiveQuotas`.

### Stale Effective Quota

Effective quota may become stale in multiple scenarios, for example:
1. DQO is deleted, deactivated or unpinned.
2. DQO has capacityDistribution disabled.
3. DQO cannot compute the effective capacity, for example a `CapacityProvider`
   stops reporting (`Distributed=False` with reason `EffectiveCapacityNotComputed`).
4. Another external controller managing the field no longer does that.

Until v0.20, a stale effective quota stays in effect until an administrator
clears it. Since v0.21, the manager of the effective quota can make it expire
unless the manager keeps renewing it. After expiry, Kueue falls back to
`spec.resourceGroups`. For the DQO, this is opt-in with
`spec.capacityDistribution.effectiveQuotasTTLSeconds`.

#### Expiration with `expirationTime` (since v0.21)

`status.effectiveQuotas.expirationTime` is an absolute timestamp set by the manager
of the effective quota. We prefer a single absolute timestamp over a heartbeat
(a renew time plus a duration, as in the `Lease` API), because the writer picks
the validity period, so external controllers can use their own period without
Kueue knowing it.

When `expirationTime` is omitted, the effective quota never expires. This keeps
the alpha behavior for external controllers that do not set the field.

#### Renewal

When `spec.capacityDistribution.effectiveQuotasTTLSeconds` is set, the DQO sets
`expirationTime` to `now + effectiveQuotasTTLSeconds` for every ClusterQueue and Cohort
in its subtree that is not excluded, only when the distribution succeeds
(`Distributed=True`, reason `QuotasDistributed`). In all scenarios listed above
the DQO stops renewing, so the effective quota expires within the TTL.

When the field is not set, the DQO does not set `expirationTime`, so the effective
quota does not expire, as before this KEP. The field has no default, because falling
back to `spec.resourceGroups` can raise the quota above the reported capacity
(see [Quota above capacity after expiry](#quota-above-capacity-after-expiry)).
The administrator decides per DQO. Beta re-evaluates enabling expiration by
default with a sensible TTL.

The DQO renews each target it writes. If the status update of a target fails,
the reconcile returns the error and the DQO retries with backoff. `Distributed`
keeps its last value. The targets written before the failure keep their new
`expirationTime`, and the target that failed keeps its old one, so it can expire
first and fall back to `spec.resourceGroups` until a retry succeeds. The error
is logged by the DQO controller.

The field is mutable. A new value, or removing the field,
applies at the next successful distribution, because the DQO writes `expirationTime`
only then. During an outage, an existing `expirationTime` stays as it is. When the `DynamicQuotaOrchestration` feature gate is
disabled, the DQO controller does not run, so Kueue ignores the field.

To bound the number of writes, the DQO renews `expirationTime` only when at most
half of the TTL remains, or when the effective quota changes. It also rewrites
a `expirationTime` further away than the TTL, so a shorter TTL applies at the next
reconcile. Since DQO reconciles are event-driven, the DQO also requeues itself
for the time when half of the TTL remains. This results in about two status
writes per TTL for each ClusterQueue and Cohort in the subtree that is not
excluded.

#### Condition `EffectiveQuotaActive`

The ClusterQueue and Cohort controllers own the `EffectiveQuotaActive` condition,
set on `ClusterQueue.status.conditions` and `Cohort.status.conditions`
(the latter is added by this KEP). When `expirationTime` is in the future, they
requeue the object for `expirationTime`.

| Status | Reason | Description |
| --- | --- | --- |
| `True` | `Issued` | `status.effectiveQuotas` was set, or `expirationTime` was removed after it passed. `status.effectiveQuotas` is in effect. |
| `True` | `Renewed` | `expirationTime` was moved to the future after it passed. `status.effectiveQuotas` is in effect. |
| `False` | `Expired` | `expirationTime` has passed. Kueue ignores `status.effectiveQuotas` and uses `spec.resourceGroups`. |

```
               effectiveQuotas set
(no condition) -------------------> EffectiveQuotaActive=True (Issued)
                                        |                   ^
                 expirationTime passes  |                   | expirationTime removed
                                        v                   |
                                    EffectiveQuotaActive=False (Expired)
                                        |                   ^
               expirationTime moved to  |                   | expirationTime passes
                            the future  v                   |
                                    EffectiveQuotaActive=True (Renewed)
```

While the condition is `True`, renewing `expirationTime` keeps the reason, so
regular renewals do not rewrite the condition.

The condition is absent when `status.effectiveQuotas` is not set, or when the
feature gate is disabled.

The scheduler, queue manager and metrics ignore `status.effectiveQuotas`
only when the object has `EffectiveQuotaActive=False`. Without the condition,
or with `True`, they use it. Another reason for an inactive effective quota
later only needs a new `False` reason, not a scheduler change. They do not compare `expirationTime`
with the current time, because nothing triggers an update when that time passes.
Setting the condition is an update, so they see the expiry right away.
The Cohort controller also reacts when only `expirationTime` changes, so it
requeues for the new time, for example when the DQO adds `expirationTime` after an
administrator sets the TTL, without changing the quota.

As a result, when the TTL is set, an effective quota stays in effect at most for
the TTL plus the controller reaction time after the last successful distribution.

Falling back to `spec.resourceGroups` may increase the quota above the
capacity which was last reported, for example when the capacity was reduced.
Administrators who prefer to keep the last distributed quota during an outage
can leave `effectiveQuotasTTLSeconds` unset, or set a longer value, up to
604800 (7 days), before an outage. The maximum bounds how long an abandoned effective quota stays
in effect when expiration is enabled.

#### Clock skew

The DQO writes `expirationTime` and the ClusterQueue and Cohort controllers check it.
In the default deployment they run in the same kueue-controller-manager leader,
so they use the same clock. After a leader change, the skew between the nodes
is expected to be small compared to the minimum TTL of 1m. Renewal at half of the
TTL also gives margin for slow reconciles. External controllers setting
`expirationTime` must keep their clock skew small compared to their validity period.
Kueue does not add a grace period.

### DQO Discovery-only mode

When `spec.capacityDistribution` is absent, the DQO aggregates the capacity
from referenced providers and updates `status.effectiveCapacity`. It does not write
`status.effectiveQuotas` on ClusterQueues or Cohorts.

This mode allows an administrator to validate discovery before enabling quota
distribution.

### DQO Distribution mode

When `spec.capacityDistribution` is present, the controller:

1. resolves the referenced quota subtree;
2. aggregates capacity from the referenced providers;
3. computes proportional quota for the ClusterQueues and Cohorts in the subtree
   that are not excluded;
4. writes their `status.effectiveQuotas`, including an `orchestratorRef` to the
   DQO, and `expirationTime` when `effectiveQuotasTTLSeconds` is set, and
   removes `status.effectiveQuotas` of the
   [excluded ClusterQueues and Cohorts](#excluded-clusterqueues-and-cohorts),
   in one sequence that follows the
   [Order of effective quota updates](#order-of-effective-quota-updates); and
5. updates the DQO status and conditions.

### Soft validation of overlapping orchestrators

Nested distributing DQOs are not rejected by admission. Instead, the controller
performs soft validation against the quota tree.

If another DQO's `subtreeRootQuotaRef` points to a strict ancestor of this DQO's
subtree root, this DQO is deactivated, with condition:
```yaml
type: Distributed
status: False
reason: ConflictingDynamicQuotaOrchestrator
```

The higher DQO remains active. The controller continuously reevaluates the
condition, so the lower DQO can become active after the conflict is removed.
A discovery-only DQO has no subtree root and therefore does not participate in
this check. If there are two DQO instances pointing to the same root, then
the older wins. UUID is used as the final tie-break if created at the same time.

### Validation for aggregated capacity

DQO aggregates capacity from multiple capacity providers which may manage
different sets of flavors. Thus the total number of flavors output by DQO
in the `status.effectiveCapacity` is only capped by the multiplication of the
total number of capacity providers and their cap on the number of managed flavors.

In order to solve this problem in alpha DQO allows to output capacity for a higher
number of flavors (and resources within) than an individual capacity provider.

This is acceptable, because the computation of the EffectiveQuotas truncate large
set to only those which are specified in the spec.resourceGroups.

When the cap is exceeded, the DQO gets deactivated with a dedicated reason:
`TooManyFlavorsInAggregatedCapacity` or `TooManyResourcesInAggregatedCapacity`.

### Examples

Capacity provider using the local-capacity controller:

```yaml
kind: CapacityProvider
apiVersion: kueue.x-k8s.io/v1alpha1
metadata:
  name: local-nodes
spec:
  orchestratedFlavors:
  - name: cpu-flavor
  - name: gpu-flavor
  controllerName: kueue.x-k8s.io/local-capacity
status:
  capacity:
    flavors:
    - name: cpu-flavor
      resources:
        cpu: "900"
        memory: 3.6Ti
    - name: gpu-flavor
      resources:
        nvidia.com/gpu: "32"
```

DQO referencing the provider and distributing capacity from a Cohort root:

```yaml
kind: DynamicQuotaOrchestrator
apiVersion: kueue.x-k8s.io/v1alpha1
metadata:
  name: production-capacity
spec:
  capacityDiscovery:
    providers:
    - name: local-nodes
      effectiveCapacityMultiplier: 0.95
  capacityDistribution:
    subtreeRootQuotaRef:
      kind: Cohort
      name: production
```

Illustrative effective quota written to a ClusterQueue:

```yaml
status:
  effectiveQuotas:
    orchestratorRef:
      apiGroup: kueue.x-k8s.io
      kind: DynamicQuotaOrchestrator
      name: production-capacity
    resourceGroups:
    - coveredResources: [cpu, memory]
      flavors:
      - name: cpu-flavor
        resources:
        - name: cpu
          nominalQuota: "18"
        - name: memory
          nominalQuota: 72Gi
```

### Test Plan

[x] I/we understand the owners of the involved components may require updates
to existing tests to make this code solid enough prior to committing the
changes necessary to implement this enhancement.

#### Unit Tests

Unit tests will cover:

- aggregation of capacity from multiple providers per flavor/resource pair;
- application of `effectiveCapacityMultiplier` and its default;
- scheduling based on `status.effectiveQuotas`
- `DynamicQuotaOrchestrator` reconcile (discovery, distribution)
- renewal of `expirationTime`: set on successful distribution when the TTL is set,
  not set or removed when the TTL is not set, renewed only when at most half of
  the TTL remains, not renewed when discovery or distribution fails,
  and the requeue time (with a fake clock)
- the ClusterQueue and Cohort controllers setting and clearing `EffectiveQuotaActive`,
  each transition between the reasons `Issued`, `Renewed` and `Expired`,
  and the requeue for `expirationTime` (with a fake clock)
- the source of truth helpers ignoring `status.effectiveQuotas` with
  `EffectiveQuotaActive=False`, and never expiring it without `expirationTime`
- the order of `status.effectiveQuotas` updates in a redistribution: objects
  that only increase, then objects with mixed changes, then objects that only
  decrease or renew, each updated at most once; and after a failed update with
  an increase, no further quota change and only renewals of the current quotas
- excluded ClusterQueues and Cohort subtrees: no update of
  `status.effectiveQuotas`, the capacity that the other objects share, zero for
  the other objects when the excluded quotas are higher than the capacity, and
  entries that match no object
- `status.effectiveQuotas` of excluded objects: the removal of a quota that the
  DQO owns or can take over, the order of the removal among the other updates,
  a failed removal, and `EffectiveQuotasConflict` when another orchestrator
  owns the quota

#### Integration Tests

Integration tests will cover:

- The Kueue scheduler using effective quota instead of spec quota;
- Distributing DQO writing effective quota throughout its subtree;
- CapacityProvider update propagating to DQO aggregated capacity;
- Discovery-only DQO not writing effective quota;
- Conflicting pointers by two different DQO instances disable the lower one (soft validation)
- Effective quota expiring and the scheduler falling back to `spec.resourceGroups`
  after the DQO is deleted, its `capacityDistribution` is removed, or its
  `CapacityProvider` stops being ready
- Expired effective quota becoming effective again, with reason `Renewed`, after
  the DQO resumes distribution
- Effective quota without `expirationTime` (external controller) not expiring
- `effectiveQuotasTTLSeconds` not set by default, and its range of 60 to 604800
- Excluded ClusterQueues and Cohort subtrees keeping the quota from
  `spec.resourceGroups` when the capacity changes, and when an administrator
  removes or adds an entry
- Workloads of excluded ClusterQueues and of the other ClusterQueues borrowing
  from each other
- A DQO in an excluded subtree staying deactivated, and the DQO with the higher
  root removing its `status.effectiveQuotas`
- `EffectiveQuotasConflict` when another orchestrator owns
  `status.effectiveQuotas` of an excluded object
- Validation of `excludedSubtreeRootQuotaRefs`

Integration tests do not wait for a real TTL, since the minimum is 1m. They move
`expirationTime` a few seconds ahead to stand in for the TTL passing.

#### E2E Tests

No e2e tests are planned for excluded ClusterQueues and Cohorts.
The exclusion changes only the `status.effectiveQuotas` that DQO writes and
removes.
Integration tests cover DQO and the scheduler with a real API server, and the
exclusion adds no dependency on the kubelet or on a Job controller.

### Graduation Criteria

#### Alpha

- Introduce the `CapacityProvider`, `DynamicQuotaOrchestrator`, and `status.effectiveQuotas` APIs.
- Introduce the `DynamicQuotaOrchestration` feature gate (disabled by default).
- Implement the `DynamicQuotaOrchestrator` controller.
- Make the scheduler consume effective quota when present (and FG enabled).
- Implement tests using the "external" `CapacityProvider` controller implemented for tests.
- Implement opt-in expiration of effective quota using `expirationTime` and the
  `EffectiveQuotaActive` condition, see [Stale Effective Quota](#stale-effective-quota).
- Support excluding ClusterQueues and Cohorts from the distribution, see
  [Excluded ClusterQueues and Cohorts](#excluded-clusterqueues-and-cohorts).

#### Beta

- Fix all known bugs.
- Address user feedback.
- Demonstrate the mechanism with supported capacity-provider integrations.
- Document operational behavior, observability, and upgrade expectations.
- Introduce the `DynamicQuotaOrchestration` feature gate (enabled by default).
- Re-evaluate enabling expiration by default, with a sensible default for
  `effectiveQuotasTTLSeconds` based on user feedback.
- Define stricter rules and responsibilities between the `EffectiveQuotaActive`
  condition and `status.effectiveQuotas.expirationTime`, so controllers have
  one clear way to manage both.
- Revisit validating updates of `status.effectiveQuotas.expirationTime`, so
  external controllers cannot set unintended values. For example, allow an
  update only while `EffectiveQuotaActive` is set, or together with it, and
  only within a range such as now + 60s to now + 7 days, with a buffer of
  about 1 minute for the request time. This is similar to the status
  validation Kubernetes does for Jobs with `managedBy`.
- Re-evaluate the `EffectiveQuotaActive` reasons, `Issued` and `Renewed` or a
  single positive reason, based on user feedback.
- Re-evaluate the idea for DQO scaling borrowing or lending limit.
- Re-evaluate the exclusion API with user feedback: selecting objects by
  labels, reporting entries that match no object, reporting when excluded
  quotas exceed the aggregated capacity, and letting another orchestrator
  manage an excluded subtree.
- Revisit and refine the condition types, reasons, and state transitions across `CapacityProvider` and `DynamicQuotaOrchestrator` (and evaluate introducing dedicated `ClusterQueue`/`Cohort` status conditions) based on operational feedback.

#### Stable

- Fix all known bugs.
- Production feedback has been addressed.
- Scalability tests.
- Introduce the `DynamicQuotaOrchestration` feature gate (locked to be enabled).

## Implementation History

- 2026 Aug 09: Initial KEP draft.
- 2026 Oct 30: Move automatic expiration of effective quota from Alternatives to the design, for Beta.
- 2026 Nov 05: Make expiration opt-in for Alpha with no default `effectiveQuotaTTLSeconds`, and raise its maximum to 7 days.
- 2026 Nov 06: Rename the condition to `EffectiveQuotaActive`, with reasons `Ready` and `Expired`, and set it to `True` also when `validUntil` is not set.
- 2026 Nov 19: Rename `validUntil` to `expirationTime` and `effectiveQuotaTTLSeconds` to `effectiveQuotasTTLSeconds`, and replace the reason `Ready` with `Issued` and `Renewed`.
- 2026 Dec 16: Describe the order of effective quota updates: increases before decreases.
- 2026 Dec 16: Add `excludedSubtreeRootQuotaRefs` to exclude ClusterQueues and Cohorts from the distribution.

## Drawbacks

Increased conceptual and operational complexity of quota management. 
In particular, inspecting the spec alone may no longer be sufficient to
determine the quota currently in effect. 

## Alternatives

### Internal quota transformation pipeline

An internal `QuotaManager` could apply a hard-coded pipeline of transformations
and store only the final result in ClusterQueue status.

**Reasons for deferring/rejecting**:

This was not selected because it is not extensible to external capacity
providers, overloads the ClusterQueue controller, and makes the active pipeline
less transparent.

### Effective quota override in spec

The DQO could write an override into ClusterQueue or Cohort spec.

**Reasons for deferring/rejecting**:

This was not selected because it requires write access to administrator-owned
spec, conflicts with GitOps reconciliation, and causes frequent desired-state
changes.

### Clearing expired effective quota

When `expirationTime` passes, the ClusterQueue and Cohort controllers could remove
`status.effectiveQuotas` instead of setting a condition.

**Reasons for deferring/rejecting**:

This was not selected because it removes the last distributed values and the
`orchestratorRef`, which administrators use for troubleshooting and which DQO
uses to detect ownership conflicts. It would also make the expiry indistinguishable
from a DQO which never distributed.

### Expiry from the condition lastTransitionTime

Kueue could compute the expiry from `effectiveQuotasTTLSeconds` and the
`lastTransitionTime` of the `EffectiveQuotaActive` condition, without a
dedicated `expirationTime` field.

**Reasons for deferring/rejecting**:

This was not selected because `lastTransitionTime` changes only when the
condition status changes. It records when the effective quota became active,
not when it was last renewed. Renewal has to move the expiry forward while the
condition stays `True`, so the expiry needs a field that the manager updates.
External controllers also have no TTL field, so they need to set the expiry
themselves.

### TTL as a `metav1.Duration`

`effectiveQuotasTTLSeconds` could be a `metav1.Duration`, for example `ttl: 10m`.

**Reasons for deferring/rejecting**:

This was not selected because the Kubernetes API conventions represent
durations as integer fields with the unit in the name, such as
`*Seconds`, and other durations in the Kueue API follow that.

### Store all distributed quota in DQO status

The DQO could store every computed ClusterQueue and Cohort quota in its own
status, with another controller copying or consuming the result.

**Reasons for deferring/rejecting**:

This was not selected because the DQO object could approach the Kubernetes
object-size limit in large clusters and would duplicate responsibility between
controllers.

### Sparse effective quota overrides

Effective quota could contain only overridden `(ResourceFlavor, resource)`
pairs.

**Reasons for deferring/rejecting**:

This was not selected because matching the `spec.resourceGroups` structure
simplifies scheduler consumption and leaves room for future distribution logic
that needs the full quota structure.

### One CRD per capacity provider

Each provider could define a separate capacity CRD with a standardized status
shape.

**Reasons for deferring/rejecting**:

This was not selected because it creates many CRDs to maintain and allows their
status and condition conventions to diverge.

### Typed union of built-in providers

`CapacityProvider.spec` could contain a union with built-in variants such as
Specified, Local, MultiKueue, and Controller.

**Reasons for deferring/rejecting**:

This was not selected because adding providers would grow the core API. A
generic `controllerName` plus optional provider parameters keeps the provider
API canonical while provider-specific configuration evolves independently.

### CapacityProvider referencing namespaced config

The capacity provider's `parameters` field could contain the `Namespace`
and read from a namespaced object.

**Reasons for deferring/rejecting**:

CapacityProvider itself is cluster-scoped and affects cluster-scoped quota,
so this keeps the ownership and authorization model straightforward.

Also, this follows the model of Parameters used for modeling AdmissionChecks.

### Nested ResourceCapacity for CapacitySnapshot

We could consider nested structure for resources produced by CapacityProviders,
within a flavor, ie:

```yaml
flavors:
- name: cpu-flavor
  resources:
  - name: "cpu"
    value: "900"
  - name: "memory"
    value: "3.6Ti"
```

**Reasons for deferring/rejecting**:

Since capacity providers are scraping the capacity information rather
than quotas it seems preferred to use the k8s native model for representing
capacities.

### Mark excluded objects on the ClusterQueue or Cohort

A label, an annotation, or a spec field of the ClusterQueue or Cohort could
exclude the object, instead of a list in the DQO.

**Reasons for deferring/rejecting**:

This was not selected because an administrator configures the DQO to manage a
subtree, and one list shows all exclusions.
Kueue also does not validate a label or an annotation, and a spec field changes
the beta ClusterQueue and Cohort APIs for an alpha feature.

### Exclude a Cohort without its subtree

An entry for a Cohort could exclude only the quota of the Cohort itself.

**Reasons for deferring/rejecting**:

This was not selected because `subtreeRootQuotaRef` already selects a Cohort
with everything below it.
With this alternative, an administrator has to list every object of a subtree,
and update the list when a ClusterQueue is added.

### Distribute the whole capacity to the objects that are not excluded

DQO could ignore the excluded objects, and distribute the whole aggregated
capacity to the other objects.

**Reasons for deferring/rejecting**:

This was not selected because the sum of the quotas in the subtree would always
be above the aggregated capacity, by the quota of the excluded objects.

### Write the spec quota as the effective quota of excluded objects

DQO could keep writing `status.effectiveQuotas` of an excluded object, with the
values from `spec.resourceGroups`.

**Reasons for deferring/rejecting**:

This was not selected because a change of `spec.resourceGroups` would apply only
after DQO reconciles, and the object would still look managed by the DQO.

### Ignore the effective quota of another orchestrator on excluded objects

DQO could skip the ownership check for the excluded objects, and leave the
`status.effectiveQuotas` of another orchestrator on them.

**Reasons for deferring/rejecting**:

This was not selected because Kueue uses that effective quota, while DQO
subtracts the quota from `spec.resourceGroups`.
The sum of the quotas in the subtree can then be above the aggregated capacity,
and no condition reports it.
Beta re-evaluates letting another orchestrator manage an excluded subtree.
