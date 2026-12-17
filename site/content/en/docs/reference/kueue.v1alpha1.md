---
title: Kueue v1alpha1 API
content_type: tool-reference
package: kueue.x-k8s.io/v1alpha1
auto_generated: true
description: Generated API reference documentation for kueue.x-k8s.io/v1alpha1.
---


## Resource Types 


- [CapacityBufferConfig](#kueue-x-k8s-io-v1alpha1-CapacityBufferConfig)
- [CapacityProvider](#kueue-x-k8s-io-v1alpha1-CapacityProvider)
- [DynamicQuotaOrchestrator](#kueue-x-k8s-io-v1alpha1-DynamicQuotaOrchestrator)
- [MultiKueueCapacityProviderConfig](#kueue-x-k8s-io-v1alpha1-MultiKueueCapacityProviderConfig)
- [PreemptionConfig](#kueue-x-k8s-io-v1alpha1-PreemptionConfig)
- [PreemptionLimit](#kueue-x-k8s-io-v1alpha1-PreemptionLimit)
  

## `CapacityBufferConfig`     {#kueue-x-k8s-io-v1alpha1-CapacityBufferConfig}
    

**Appears in:**



<p>CapacityBufferConfig is the Schema for the capacitybufferconfig API</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
<tr><td><code>apiVersion</code><br/>string</td><td><code>kueue.x-k8s.io/v1alpha1</code></td></tr>
<tr><td><code>kind</code><br/>string</td><td><code>CapacityBufferConfig</code></td></tr>
    
  
<tr><td><code>spec</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityBufferConfigSpec"><code>CapacityBufferConfigSpec</code></a>
</td>
<td>
   <p>spec is the specification of the CapacityBufferConfig.</p>
</td>
</tr>
</tbody>
</table>

## `CapacityProvider`     {#kueue-x-k8s-io-v1alpha1-CapacityProvider}
    

**Appears in:**



<p>CapacityProvider reports capacity for ResourceFlavors.
DQO uses this capacity only when CapacitySynchronized=True.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
<tr><td><code>apiVersion</code><br/>string</td><td><code>kueue.x-k8s.io/v1alpha1</code></td></tr>
<tr><td><code>kind</code><br/>string</td><td><code>CapacityProvider</code></td></tr>
    
  
<tr><td><code>spec</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityProviderSpec"><code>CapacityProviderSpec</code></a>
</td>
<td>
   <p>spec defines the desired state of the CapacityProvider.</p>
</td>
</tr>
<tr><td><code>status</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityProviderStatus"><code>CapacityProviderStatus</code></a>
</td>
<td>
   <p>status defines the capacity observed and published by the provider.</p>
</td>
</tr>
</tbody>
</table>

## `DynamicQuotaOrchestrator`     {#kueue-x-k8s-io-v1alpha1-DynamicQuotaOrchestrator}
    

**Appears in:**



<p>DynamicQuotaOrchestrator is the Schema for the dynamicquotaorchestrators API</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
<tr><td><code>apiVersion</code><br/>string</td><td><code>kueue.x-k8s.io/v1alpha1</code></td></tr>
<tr><td><code>kind</code><br/>string</td><td><code>DynamicQuotaOrchestrator</code></td></tr>
    
  
<tr><td><code>spec</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-DynamicQuotaOrchestratorSpec"><code>DynamicQuotaOrchestratorSpec</code></a>
</td>
<td>
   <p>spec defines the desired state of the DynamicQuotaOrchestrator.</p>
</td>
</tr>
<tr><td><code>status</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-DynamicQuotaOrchestratorStatus"><code>DynamicQuotaOrchestratorStatus</code></a>
</td>
<td>
   <p>status defines the observed state of the DynamicQuotaOrchestrator.</p>
</td>
</tr>
</tbody>
</table>

## `MultiKueueCapacityProviderConfig`     {#kueue-x-k8s-io-v1alpha1-MultiKueueCapacityProviderConfig}
    

**Appears in:**



<p>MultiKueueCapacityProviderConfig is the Schema for the multikueuecapacityproviderconfigs API.
Its name must be a valid CapacityProvider spec.parameters.name (at most 63 characters, no dots),
so that a CapacityProvider can refer to it.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
<tr><td><code>apiVersion</code><br/>string</td><td><code>kueue.x-k8s.io/v1alpha1</code></td></tr>
<tr><td><code>kind</code><br/>string</td><td><code>MultiKueueCapacityProviderConfig</code></td></tr>
    
  
<tr><td><code>spec</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-MultiKueueCapacityProviderConfigSpec"><code>MultiKueueCapacityProviderConfigSpec</code></a>
</td>
<td>
   <p>spec defines the desired state of the MultiKueueCapacityProviderConfig.</p>
</td>
</tr>
</tbody>
</table>

## `PreemptionConfig`     {#kueue-x-k8s-io-v1alpha1-PreemptionConfig}
    

**Appears in:**



<p>PreemptionConfig is the Schema for the preemptionconfigs API</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
<tr><td><code>apiVersion</code><br/>string</td><td><code>kueue.x-k8s.io/v1alpha1</code></td></tr>
<tr><td><code>kind</code><br/>string</td><td><code>PreemptionConfig</code></td></tr>
    
  
<tr><td><code>spec</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionConfigSpec"><code>PreemptionConfigSpec</code></a>
</td>
<td>
   <p>spec defines the preemption rules of the PreemptionConfig.</p>
</td>
</tr>
</tbody>
</table>

## `PreemptionLimit`     {#kueue-x-k8s-io-v1alpha1-PreemptionLimit}
    

**Appears in:**



<p>PreemptionLimit is the Schema for the preemptionlimits API</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
<tr><td><code>apiVersion</code><br/>string</td><td><code>kueue.x-k8s.io/v1alpha1</code></td></tr>
<tr><td><code>kind</code><br/>string</td><td><code>PreemptionLimit</code></td></tr>
    
  
<tr><td><code>spec</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionLimitSpec"><code>PreemptionLimitSpec</code></a>
</td>
<td>
   <p>spec defines the desired state of the PreemptionLimit.</p>
</td>
</tr>
<tr><td><code>status</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionLimitStatus"><code>PreemptionLimitStatus</code></a>
</td>
<td>
   <p>status defines the observed state of the PreemptionLimit.</p>
</td>
</tr>
</tbody>
</table>

## `CapacityBufferConfigSpec`     {#kueue-x-k8s-io-v1alpha1-CapacityBufferConfigSpec}
    

**Appears in:**

- [CapacityBufferConfig](#kueue-x-k8s-io-v1alpha1-CapacityBufferConfig)


<p>CapacityBufferConfigSpec defines the desired state of CapacityBufferConfig</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>managedResources</code><br/>
<a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#resourcename-v1-core"><code>[]k8s.io/api/core/v1.ResourceName</code></a>
</td>
<td>
   <p>managedResources contains the list of resources managed by this check.</p>
<p>If empty, all resources are considered managed.</p>
<p>If not empty, CapacityBuffers are created only for the podsets that are
requesting at least one of them, one CapacityBuffer per podset.</p>
<p>If none of the workload's podsets is requesting at least a managed resource,
the workload is considered ready.</p>
</td>
</tr>
<tr><td><code>timeoutSeconds</code><br/>
<code>int32</code>
</td>
<td>
   <p>timeoutSeconds is how long Kueue waits for the CapacityBuffers to reach
FitsExistingCapacity before setting the AdmissionCheck to Retry, which
evicts the workload and releases its quota. The timeout is measured from
the quota reservation, so it also applies when the CapacityBuffers cannot
be created. With Topology Aware Scheduling, it also limits the wait for the
topology assignment after the check is Ready. That wait is measured from
the time the check became Ready.</p>
<p>If unset, Kueue waits indefinitely.</p>
</td>
</tr>
<tr><td><code>retryStrategy</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityBufferRetryStrategy"><code>CapacityBufferRetryStrategy</code></a>
</td>
<td>
   <p>retryStrategy defines how long Kueue waits before it requeues a workload
that was evicted after timeoutSeconds.
If null, backoffBaseSeconds is 60 and backoffMaxSeconds is 1800.</p>
</td>
</tr>
</tbody>
</table>

## `CapacityBufferRetryStrategy`     {#kueue-x-k8s-io-v1alpha1-CapacityBufferRetryStrategy}
    

**Appears in:**

- [CapacityBufferConfigSpec](#kueue-x-k8s-io-v1alpha1-CapacityBufferConfigSpec)


<p>CapacityBufferRetryStrategy defines the backoff for requeuing a workload
after its CapacityBuffers did not fit existing capacity within timeoutSeconds.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>backoffBaseSeconds</code><br/>
<code>int32</code>
</td>
<td>
   <p>backoffBaseSeconds is the base of the exponential backoff for requeuing
a workload after a timeout. The delays are about b*2^(n-1), where n is
the number of retries.</p>
<p>It must be at least 1, since Kueue retries without a limit, and at most
backoffMaxSeconds. Defaults to 60.</p>
</td>
</tr>
<tr><td><code>backoffMaxSeconds</code><br/>
<code>int32</code>
</td>
<td>
   <p>backoffMaxSeconds is the maximum backoff.</p>
<p>It must be at least 1. Defaults to 1800.</p>
</td>
</tr>
</tbody>
</table>

## `CapacityDiscovery`     {#kueue-x-k8s-io-v1alpha1-CapacityDiscovery}
    

**Appears in:**

- [DynamicQuotaOrchestratorSpec](#kueue-x-k8s-io-v1alpha1-DynamicQuotaOrchestratorSpec)



<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>providers</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityDiscoveryProviderContribution"><code>[]CapacityDiscoveryProviderContribution</code></a>
</td>
<td>
   <p>providers lists CapacityProvider objects consumed by this DQO.</p>
</td>
</tr>
</tbody>
</table>

## `CapacityDiscoveryProviderContribution`     {#kueue-x-k8s-io-v1alpha1-CapacityDiscoveryProviderContribution}
    

**Appears in:**

- [CapacityDiscovery](#kueue-x-k8s-io-v1alpha1-CapacityDiscovery)



<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>name</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityProviderName"><code>CapacityProviderName</code></a>
</td>
<td>
   <p>name identifies a CapacityProvider.</p>
</td>
</tr>
<tr><td><code>effectiveCapacityMultiplier</code><br/>
<a href="https://pkg.go.dev/k8s.io/apimachinery/pkg/api/resource#Quantity"><code>k8s.io/apimachinery/pkg/api/resource.Quantity</code></a>
</td>
<td>
   <p>effectiveCapacityMultiplier specifies the multiplier applied to the
discovered capacity from this provider. It defaults to 1.</p>
</td>
</tr>
</tbody>
</table>

## `CapacityDistribution`     {#kueue-x-k8s-io-v1alpha1-CapacityDistribution}
    

**Appears in:**

- [DynamicQuotaOrchestratorSpec](#kueue-x-k8s-io-v1alpha1-DynamicQuotaOrchestratorSpec)



<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>subtreeRootQuotaRef</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityDistributionSubtreeRootRef"><code>CapacityDistributionSubtreeRootRef</code></a>
</td>
<td>
   <p>subtreeRootQuotaRef identifies the root of the quota subtree.</p>
</td>
</tr>
<tr><td><code>excludedSubtreeRootQuotaRefs</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityDistributionSubtreeRootRef"><code>[]CapacityDistributionSubtreeRootRef</code></a>
</td>
<td>
   <p>excludedSubtreeRootQuotaRefs lists the ClusterQueues and Cohorts in the
subtree that keep the quota from spec.resourceGroups. An entry for a
Cohort also excludes all ClusterQueues and Cohorts below that Cohort.
DQO does not write status.effectiveQuotas of an excluded object, and
removes the status.effectiveQuotas that it wrote before. For each flavor
and resource, DQO subtracts the nominal quota of the excluded objects
from the effective capacity, and distributes the rest to the other
objects in the subtree. The other objects get zero when the excluded
quota is higher than the effective capacity.
An entry that matches no ClusterQueue or Cohort in the subtree has no
effect. The list must not contain subtreeRootQuotaRef.</p>
</td>
</tr>
<tr><td><code>effectiveQuotasTTLSeconds</code><br/>
<code>int32</code>
</td>
<td>
   <p>effectiveQuotasTTLSeconds is how long, in seconds, the effective quota
written by this DQO stays valid without renewal. When set, DQO sets
status.effectiveQuotas.expirationTime to the time it writes the effective
quota plus this value, and renews it while distribution keeps succeeding.
When not set, DQO writes the effective quota without expirationTime, so it
does not expire. A change applies the next time DQO writes the effective
quota, so during an outage an existing expirationTime stays as it is.</p>
<p>Must be between 60 (1 minute) and 604800 (7 days).</p>
</td>
</tr>
</tbody>
</table>

## `CapacityDistributionSubtreeRootRef`     {#kueue-x-k8s-io-v1alpha1-CapacityDistributionSubtreeRootRef}
    

**Appears in:**

- [CapacityDistribution](#kueue-x-k8s-io-v1alpha1-CapacityDistribution)

- [MultiKueueCapacityProviderConfigSpec](#kueue-x-k8s-io-v1alpha1-MultiKueueCapacityProviderConfigSpec)



<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>kind</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-SubtreeRootRefKind"><code>SubtreeRootRefKind</code></a>
</td>
<td>
   <p>kind indicates the kind of the quota node, i.e. ClusterQueue or Cohort.</p>
</td>
</tr>
<tr><td><code>name</code> <B>[Required]</B><br/>
<code>string</code>
</td>
<td>
   <p>name indicates the name of the quota node, i.e. ClusterQueue or Cohort.</p>
</td>
</tr>
</tbody>
</table>

## `CapacityProviderControllerName`     {#kueue-x-k8s-io-v1alpha1-CapacityProviderControllerName}
    
(Alias of `string`)

**Appears in:**

- [CapacityProviderSpec](#kueue-x-k8s-io-v1alpha1-CapacityProviderSpec)





## `CapacityProviderName`     {#kueue-x-k8s-io-v1alpha1-CapacityProviderName}
    
(Alias of `string`)

**Appears in:**

- [CapacityDiscoveryProviderContribution](#kueue-x-k8s-io-v1alpha1-CapacityDiscoveryProviderContribution)





## `CapacityProviderNormalizedCapacity`     {#kueue-x-k8s-io-v1alpha1-CapacityProviderNormalizedCapacity}
    

**Appears in:**

- [CapacityProviderStatus](#kueue-x-k8s-io-v1alpha1-CapacityProviderStatus)



<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>flavors</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityProviderNormalizedCapacityFlavor"><code>[]CapacityProviderNormalizedCapacityFlavor</code></a>
</td>
<td>
   <p>flavors reports capacity for each flavor and resource.
The list must contain at least one flavor.
It should contain the same flavors as spec.orchestratedFlavors.
An empty resources map means zero capacity for all resources of the flavor.</p>
</td>
</tr>
</tbody>
</table>

## `CapacityProviderNormalizedCapacityFlavor`     {#kueue-x-k8s-io-v1alpha1-CapacityProviderNormalizedCapacityFlavor}
    

**Appears in:**

- [CapacityProviderNormalizedCapacity](#kueue-x-k8s-io-v1alpha1-CapacityProviderNormalizedCapacity)



<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>name</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-ResourceFlavorReference"><code>ResourceFlavorReference</code></a>
</td>
<td>
   <p>name identifies the ResourceFlavor whose capacity is reported.</p>
</td>
</tr>
<tr><td><code>resources</code> <B>[Required]</B><br/>
<a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#resourcelist-v1-core"><code>k8s.io/api/core/v1.ResourceList</code></a>
</td>
<td>
   <p>resources contains total capacity by resource name.
The provider orchestrates all resources of the flavor: a resource that is
not listed, including when the map is empty, has zero capacity.</p>
</td>
</tr>
</tbody>
</table>

## `CapacityProviderOrchestratedFlavor`     {#kueue-x-k8s-io-v1alpha1-CapacityProviderOrchestratedFlavor}
    

**Appears in:**

- [CapacityProviderSpec](#kueue-x-k8s-io-v1alpha1-CapacityProviderSpec)


<p>CapacityProviderOrchestratedFlavor identifies a flavor managed by a provider.
The container allows the mapping to be extended in a future API version.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>name</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-ResourceFlavorReference"><code>ResourceFlavorReference</code></a>
</td>
<td>
   <p>name identifies the ResourceFlavor managed by this provider.</p>
</td>
</tr>
</tbody>
</table>

## `CapacityProviderParametersReference`     {#kueue-x-k8s-io-v1alpha1-CapacityProviderParametersReference}
    

**Appears in:**

- [CapacityProviderSpec](#kueue-x-k8s-io-v1alpha1-CapacityProviderSpec)



<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>apiGroup</code> <B>[Required]</B><br/>
<code>string</code>
</td>
<td>
   <p>apiGroup is the group for the resource being referenced.</p>
</td>
</tr>
<tr><td><code>kind</code> <B>[Required]</B><br/>
<code>string</code>
</td>
<td>
   <p>kind is the type of the resource being referenced.</p>
</td>
</tr>
<tr><td><code>name</code> <B>[Required]</B><br/>
<code>string</code>
</td>
<td>
   <p>name is the name of the resource being referenced.</p>
</td>
</tr>
</tbody>
</table>

## `CapacityProviderSpec`     {#kueue-x-k8s-io-v1alpha1-CapacityProviderSpec}
    

**Appears in:**

- [CapacityProvider](#kueue-x-k8s-io-v1alpha1-CapacityProvider)



<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>orchestratedFlavors</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityProviderOrchestratedFlavor"><code>[]CapacityProviderOrchestratedFlavor</code></a>
</td>
<td>
   <p>orchestratedFlavors identifies the ResourceFlavors for which this provider may
publish capacity. DQO ignores entries in status.capacity.flavors whose
names are not listed here. The provider orchestrates all resources of the
listed flavors: capacity that is not reported for a listed flavor is zero.</p>
</td>
</tr>
<tr><td><code>controllerName</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityProviderControllerName"><code>CapacityProviderControllerName</code></a>
</td>
<td>
   <p>controllerName identifies the controller publishing capacity.
This field is immutable.</p>
</td>
</tr>
<tr><td><code>parameters</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityProviderParametersReference"><code>CapacityProviderParametersReference</code></a>
</td>
<td>
   <p>parameters optionally references implementation-specific configuration.
DQO does not read or validate the referenced object.</p>
</td>
</tr>
</tbody>
</table>

## `CapacityProviderStatus`     {#kueue-x-k8s-io-v1alpha1-CapacityProviderStatus}
    

**Appears in:**

- [CapacityProvider](#kueue-x-k8s-io-v1alpha1-CapacityProvider)



<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>conditions</code><br/>
<a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#condition-v1-meta"><code>[]k8s.io/apimachinery/pkg/apis/meta/v1.Condition</code></a>
</td>
<td>
   <p>conditions represents the current state of this provider.</p>
</td>
</tr>
<tr><td><code>capacity</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityProviderNormalizedCapacity"><code>CapacityProviderNormalizedCapacity</code></a>
</td>
<td>
   <p>capacity is the normalized capacity published by the provider.</p>
</td>
</tr>
</tbody>
</table>

## `DynamicQuotaOrchestratorSpec`     {#kueue-x-k8s-io-v1alpha1-DynamicQuotaOrchestratorSpec}
    

**Appears in:**

- [DynamicQuotaOrchestrator](#kueue-x-k8s-io-v1alpha1-DynamicQuotaOrchestrator)



<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>capacityDiscovery</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityDiscovery"><code>CapacityDiscovery</code></a>
</td>
<td>
   <p>capacityDiscovery specifies capacity aggregation.</p>
</td>
</tr>
<tr><td><code>capacityDistribution</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityDistribution"><code>CapacityDistribution</code></a>
</td>
<td>
   <p>capacityDistribution specifies how aggregated capacity is distributed.
When omitted, the DQO is discovery-only: it reports aggregated capacity
but does not write effectiveQuotas status.</p>
</td>
</tr>
</tbody>
</table>

## `DynamicQuotaOrchestratorStatus`     {#kueue-x-k8s-io-v1alpha1-DynamicQuotaOrchestratorStatus}
    

**Appears in:**

- [DynamicQuotaOrchestrator](#kueue-x-k8s-io-v1alpha1-DynamicQuotaOrchestrator)



<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>conditions</code><br/>
<a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#condition-v1-meta"><code>[]k8s.io/apimachinery/pkg/apis/meta/v1.Condition</code></a>
</td>
<td>
   <p>conditions represents the current state of the DQO.</p>
</td>
</tr>
<tr><td><code>effectiveCapacity</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-EffectiveCapacity"><code>EffectiveCapacity</code></a>
</td>
<td>
   <p>effectiveCapacity is the combined capacity from the referenced providers.
Each provider's capacity is multiplied by its effectiveCapacityMultiplier.
DQO clears this field if any referenced provider is missing or does not
report CapacitySynchronized=True for its current generation.</p>
</td>
</tr>
</tbody>
</table>

## `EffectiveCapacity`     {#kueue-x-k8s-io-v1alpha1-EffectiveCapacity}
    

**Appears in:**

- [DynamicQuotaOrchestratorStatus](#kueue-x-k8s-io-v1alpha1-DynamicQuotaOrchestratorStatus)



<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>flavors</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-EffectiveCapacityFlavor"><code>[]EffectiveCapacityFlavor</code></a>
</td>
<td>
   <p>flavors contains the total capacity for each flavor and resource.
It includes all flavors listed in spec.orchestratedFlavors of the
referenced providers, up to 128 distinct flavors. If the referenced
providers together orchestrate more distinct flavors, the DQO sets
EffectiveCapacityComputed=False with reason AggregationFailed and
clears status.effectiveCapacity.
An empty resources map means zero capacity for all resources of the flavor.</p>
</td>
</tr>
</tbody>
</table>

## `EffectiveCapacityFlavor`     {#kueue-x-k8s-io-v1alpha1-EffectiveCapacityFlavor}
    

**Appears in:**

- [EffectiveCapacity](#kueue-x-k8s-io-v1alpha1-EffectiveCapacity)



<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>name</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-ResourceFlavorReference"><code>ResourceFlavorReference</code></a>
</td>
<td>
   <p>name identifies the ResourceFlavor whose capacity is reported.</p>
</td>
</tr>
<tr><td><code>resources</code> <B>[Required]</B><br/>
<a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#resourcelist-v1-core"><code>k8s.io/api/core/v1.ResourceList</code></a>
</td>
<td>
   <p>resources contains total capacity by resource name, up to 64 distinct
resources. If the referenced providers together report more distinct
resources for the flavor, the DQO sets EffectiveCapacityComputed=False
with reason AggregationFailed and clears status.effectiveCapacity.
A resource that is not listed, including when the map is empty, has zero
capacity for the flavor.</p>
</td>
</tr>
</tbody>
</table>

## `MultiKueueCapacityProviderConfigSpec`     {#kueue-x-k8s-io-v1alpha1-MultiKueueCapacityProviderConfigSpec}
    

**Appears in:**

- [MultiKueueCapacityProviderConfig](#kueue-x-k8s-io-v1alpha1-MultiKueueCapacityProviderConfig)



<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>managerSubtreeRootRef</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-CapacityDistributionSubtreeRootRef"><code>CapacityDistributionSubtreeRootRef</code></a>
</td>
<td>
   <p>managerSubtreeRootRef identifies the manager ClusterQueue whose related
worker ClusterQueues the provider sums. Only the ClusterQueue kind is supported.</p>
</td>
</tr>
</tbody>
</table>

## `NumericComparison`     {#kueue-x-k8s-io-v1alpha1-NumericComparison}
    
(Alias of `string`)

**Appears in:**

- [PreemptionConfigDurationConstraint](#kueue-x-k8s-io-v1alpha1-PreemptionConfigDurationConstraint)

- [PreemptionConfigNumericLabelConstraint](#kueue-x-k8s-io-v1alpha1-PreemptionConfigNumericLabelConstraint)

- [PreemptionConfigPriorityConstraint](#kueue-x-k8s-io-v1alpha1-PreemptionConfigPriorityConstraint)


<p>NumericComparison defines how a specified numeric property (e.g., priority or custom numeric
label value) of the candidate compares to the same property of the preemptor.
Possible values are:</p>
<ul>
<li>&quot;LessThan&quot;: permits preemption if candidate field value &lt; preemptor field value</li>
<li>&quot;GreaterThan&quot;: permits preemption if candidate field value &gt; preemptor field value</li>
<li>&quot;LessThanOrEqual&quot;: permits preemption if candidate field value &lt;= preemptor field value</li>
<li>&quot;GreaterThanOrEqual&quot;: permits preemption if candidate field value &gt;= preemptor field value</li>
</ul>




## `PreemptionConfigActivationPolicy`     {#kueue-x-k8s-io-v1alpha1-PreemptionConfigActivationPolicy}
    

**Appears in:**

- [PreemptionConfigPreemptionRule](#kueue-x-k8s-io-v1alpha1-PreemptionConfigPreemptionRule)


<p>PreemptionConfigActivationPolicy defines when a preemption rule contributes candidates.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>trigger</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionConfigActivationTrigger"><code>PreemptionConfigActivationTrigger</code></a>
</td>
<td>
   <p>trigger specifies the prerequisite for contributing candidates.</p>
<p>Possible values are:</p>
<ul>
<li>Always: contributes matching candidates unconditionally.</li>
<li>InsufficientQuota: contributes matching candidates only if preempting baseline candidates
does not yield sufficient quota to admit the preemptor workload.</li>
<li>QuotaFeasibleAndInsufficientTopology: contributes matching candidates only if quota
is feasible for the entire preemptor under at least one eligible flavor assignment
(after preempting baseline candidates and any candidates from InsufficientQuota rules),
but the workload cannot be admitted because no eligible flavor assignment satisfies
its topology requirements.</li>
</ul>
<p>Baseline candidates are the deduplicated union of:</p>
<ul>
<li>candidates selected by the preemptor's ClusterQueue.spec.preemption policy;</li>
<li>candidates selected by applicable rules in the referenced PreemptionConfig
whose activationPolicy.trigger is Always.</li>
</ul>
</td>
</tr>
</tbody>
</table>

## `PreemptionConfigActivationTrigger`     {#kueue-x-k8s-io-v1alpha1-PreemptionConfigActivationTrigger}
    
(Alias of `string`)

**Appears in:**

- [PreemptionConfigActivationPolicy](#kueue-x-k8s-io-v1alpha1-PreemptionConfigActivationPolicy)


<p>PreemptionConfigActivationTrigger specifies when preemption rule should be treated as active.</p>




## `PreemptionConfigDurationConstraint`     {#kueue-x-k8s-io-v1alpha1-PreemptionConfigDurationConstraint}
    

**Appears in:**

- [PreemptionConfigTimeConstraints](#kueue-x-k8s-io-v1alpha1-PreemptionConfigTimeConstraints)


<p>PreemptionConfigDurationConstraint describes the rules for filtering preemption candidates
based on an elapsed duration, such as cumulative execution duration or duration since creation.
For example, this can be used to protect newly admitted workloads from immediate preemption by
setting minSeconds on execution, or to protect older workloads near completion by setting
maxSeconds on sinceCreation.
Multiple fields are joined using logical AND (all specified bounds and comparisons must be satisfied).
At least one property must be specified.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>minSeconds</code><br/>
<code>int32</code>
</td>
<td>
   <p>minSeconds specifies the minimum elapsed duration, in seconds (inclusive), a candidate workload must have
accumulated for the time metric to be considered for preemption.
If not specified, no lower bound is enforced.</p>
</td>
</tr>
<tr><td><code>maxSeconds</code><br/>
<code>int32</code>
</td>
<td>
   <p>maxSeconds specifies the maximum elapsed duration, in seconds (inclusive),a candidate workload can have
accumulated for the time metric to be considered for preemption.
If not specified, no upper bound is enforced.</p>
</td>
</tr>
<tr><td><code>comparison</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-NumericComparison"><code>NumericComparison</code></a>
</td>
<td>
   <p>comparison defines how the candidate's duration compares to the preemptor's
duration for the same constraint.
If not specified, no relative comparison against the preemptor is enforced.</p>
</td>
</tr>
</tbody>
</table>

## `PreemptionConfigNumericLabelConstraint`     {#kueue-x-k8s-io-v1alpha1-PreemptionConfigNumericLabelConstraint}
    

**Appears in:**

- [PreemptionConfigPreemptionCandidateSelector](#kueue-x-k8s-io-v1alpha1-PreemptionConfigPreemptionCandidateSelector)


<p>PreemptionConfigNumericLabelConstraint describes the rule for filtering a custom numerical label.
For example, this can be used to filter candidates based on the label describing the
required topology domain size, such as the &quot;number of TPUs&quot;.
If a user has a label &quot;number-of-tpus&quot; that describes the number of TPUs required in a single cube,
it can be used to create a rule that selects only workloads requiring smaller cube slices
by defining comparison: &quot;LessThan&quot;. Such a configuration would allow preemption of &quot;smaller&quot;
workloads, to achieve better cluster utilization and decrease fragmentation.
Please note that those labels are not copied out of the box from job-like objects.
You should remember to append the designated labels to the list of labels
copied to the workload via the Kueue main configuration if you wish to use a custom label.
As Kubernetes label values cannot start with '-', integer labels are always non-negative.
A negative fallbackValue can thus ensure workloads without the label compare smaller than any
labeled workload if this is desired.
If neither comparison, minValue, nor maxValue are specified, the constraint checks only that
candidate workloads possess the designated label key with a valid integer.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>key</code> <B>[Required]</B><br/>
<code>string</code>
</td>
<td>
   <p>key is the label key that stores the integer value in the workload that will
be used for candidate selection.</p>
</td>
</tr>
<tr><td><code>fallbackValue</code><br/>
<code>int32</code>
</td>
<td>
   <p>fallbackValue is used when a workload does not have the label key
or the value under the key cannot be parsed as an integer.
If not specified, workloads without the label or
with a label value not parsable as int are treated as incomparable,
and therefore excluded from preemption candidates.</p>
</td>
</tr>
<tr><td><code>comparison</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-NumericComparison"><code>NumericComparison</code></a>
</td>
<td>
   <p>comparison defines how the candidate's label value compares to the preemptor's.</p>
</td>
</tr>
<tr><td><code>minValue</code><br/>
<code>int32</code>
</td>
<td>
   <p>minValue specifies the lowest label value a candidate workload can have to be
considered for preemption.
If not specified, no lower bound is enforced.</p>
</td>
</tr>
<tr><td><code>maxValue</code><br/>
<code>int32</code>
</td>
<td>
   <p>maxValue specifies the highest label value a candidate workload can have to be
considered for preemption.
If not specified, no upper bound is enforced.</p>
</td>
</tr>
</tbody>
</table>

## `PreemptionConfigPreemptionCandidateSelector`     {#kueue-x-k8s-io-v1alpha1-PreemptionConfigPreemptionCandidateSelector}
    

**Appears in:**

- [PreemptionConfigPreemptionRule](#kueue-x-k8s-io-v1alpha1-PreemptionConfigPreemptionRule)


<p>PreemptionConfigPreemptionCandidateSelector defines the selection criteria for workloads that are candidates for preemption.
All specified criteria within a candidate selector are combined using logical AND (a candidate workload must satisfy all set fields).</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>scope</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionConfigPreemptionQueueScope"><code>PreemptionConfigPreemptionQueueScope</code></a>
</td>
<td>
   <p>scope specifies the queue or cohort relation boundary of candidates to the preemptor workload.</p>
</td>
</tr>
<tr><td><code>clusterQueueSelector</code><br/>
<a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#labelselector-v1-meta"><code>k8s.io/apimachinery/pkg/apis/meta/v1.LabelSelector</code></a>
</td>
<td>
   <p>clusterQueueSelector defines label selector constraints on candidate ClusterQueues.
Defaults to an empty selector, which accepts all ClusterQueues.</p>
</td>
</tr>
<tr><td><code>labelSelector</code><br/>
<a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#labelselector-v1-meta"><code>k8s.io/apimachinery/pkg/apis/meta/v1.LabelSelector</code></a>
</td>
<td>
   <p>labelSelector defines label selector constraints on candidate Workloads.
Defaults to an empty selector, which accepts all Workloads.</p>
</td>
</tr>
<tr><td><code>numericLabels</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionConfigNumericLabelConstraint"><code>[]PreemptionConfigNumericLabelConstraint</code></a>
</td>
<td>
   <p>numericLabels defines rules for filtering candidates using custom numeric labels on the Workload resource.
Multiple numeric labels are joined using AND-rule (all have to be satisfied).
Accepts all if not set.</p>
</td>
</tr>
<tr><td><code>priority</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionConfigPriorityConstraint"><code>PreemptionConfigPriorityConstraint</code></a>
</td>
<td>
   <p>priority defines the requirements for the priority of candidates.
Workloads not matching those requirements will not be considered as preemption candidates.
If nil, no priority requirements are enforced.</p>
</td>
</tr>
<tr><td><code>priorityClassSelector</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionConfigPriorityClassSelector"><code>PreemptionConfigPriorityClassSelector</code></a>
</td>
<td>
   <p>priorityClassSelector filters candidate workloads by their priority class
(matched against spec.priorityClassRef).
Accepts all if not set.</p>
</td>
</tr>
<tr><td><code>timeConstraints</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionConfigTimeConstraints"><code>PreemptionConfigTimeConstraints</code></a>
</td>
<td>
   <p>timeConstraints defines time-based constraints (such as cumulative execution
duration or elapsed duration since creation) for preemption candidates.
Workloads not matching these constraints will not be considered as preemption candidates.
If not specified, no time constraints are enforced.</p>
</td>
</tr>
</tbody>
</table>

## `PreemptionConfigPreemptionQueueScope`     {#kueue-x-k8s-io-v1alpha1-PreemptionConfigPreemptionQueueScope}
    
(Alias of `string`)

**Appears in:**

- [PreemptionConfigPreemptionCandidateSelector](#kueue-x-k8s-io-v1alpha1-PreemptionConfigPreemptionCandidateSelector)


<p>PreemptionConfigPreemptionQueueScope specifies the relational boundary between
the preempting workload's queue and candidate workloads' queues.
Possible values are:</p>
<ul>
<li>&quot;WithinLocalQueue&quot;: restricts preemption candidates to workloads submitted to the exact same LocalQueue (matching name and namespace).</li>
<li>&quot;WithinClusterQueue&quot;: restricts preemption candidates to workloads submitted to the same ClusterQueue as the preemptor.</li>
<li>&quot;WithinParentCohort&quot;: restricts preemption candidates to workloads in ClusterQueues that share the exact same immediate direct Cohort, as well as workloads in the preemptor's own ClusterQueue (even if standalone).</li>
<li>&quot;WithinCohortTree&quot;: restricts preemption candidates to workloads in ClusterQueues that belong to the same Cohort Tree (sharing the same root ancestor Cohort), as well as workloads in the preemptor's own ClusterQueue (even if standalone).</li>
<li>&quot;AnyClusterQueue&quot;: places no relationship restrictions on preemption candidates.</li>
</ul>




## `PreemptionConfigPreemptionRule`     {#kueue-x-k8s-io-v1alpha1-PreemptionConfigPreemptionRule}
    

**Appears in:**

- [PreemptionConfigSpec](#kueue-x-k8s-io-v1alpha1-PreemptionConfigSpec)


<p>PreemptionConfigPreemptionRule defines a single rule under which preemptions can be triggered
and the candidate workloads eligible for preemption.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>name</code> <B>[Required]</B><br/>
<code>string</code>
</td>
<td>
   <p>name is the identifier of the preemption rule.</p>
</td>
</tr>
<tr><td><code>preemptorSelector</code><br/>
<a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#labelselector-v1-meta"><code>k8s.io/apimachinery/pkg/apis/meta/v1.LabelSelector</code></a>
</td>
<td>
   <p>preemptorSelector is a label selector indicating which workloads can trigger preemptions
using this rule. Defaults to an empty selector, which accepts all workloads.</p>
</td>
</tr>
<tr><td><code>preemptorPriorityClassSelector</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionConfigPriorityClassSelector"><code>PreemptionConfigPriorityClassSelector</code></a>
</td>
<td>
   <p>preemptorPriorityClassSelector filters which preempting workloads can activate this rule
based on their priority class (matched against spec.priorityClassRef).
When set alongside preemptorSelector, a preempting workload must satisfy both selectors (logical AND).
If omitted or empty, workloads of any priority class can trigger this rule.</p>
</td>
</tr>
<tr><td><code>activationPolicy</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionConfigActivationPolicy"><code>PreemptionConfigActivationPolicy</code></a>
</td>
<td>
   <p>activationPolicy determines when this rule contributes matching
candidates to preemption evaluation.</p>
</td>
</tr>
<tr><td><code>candidateSelectors</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionConfigPreemptionCandidateSelector"><code>[]PreemptionConfigPreemptionCandidateSelector</code></a>
</td>
<td>
   <p>candidateSelectors specifies the selection rules for workloads that are candidates for preemption.
Candidates resulting from multiple selectors are summed into one set.
No selectors result in an empty candidate set, thereby disallowing any preemptions with this rule.</p>
</td>
</tr>
</tbody>
</table>

## `PreemptionConfigPriorityClassSelector`     {#kueue-x-k8s-io-v1alpha1-PreemptionConfigPriorityClassSelector}
    

**Appears in:**

- [PreemptionConfigPreemptionCandidateSelector](#kueue-x-k8s-io-v1alpha1-PreemptionConfigPreemptionCandidateSelector)

- [PreemptionConfigPreemptionRule](#kueue-x-k8s-io-v1alpha1-PreemptionConfigPreemptionRule)


<p>PreemptionConfigPriorityClassSelector filters workloads by their priority class
(matched against the Workload's spec.priorityClassRef, which is populated by Kueue
for both WorkloadPriorityClass and Pod PriorityClass).
When both sourceRef and nameExpressions are specified, a workload must satisfy both (logical AND).
When WorkloadPriorityClassDefaulting is enabled and a &quot;default&quot; WorkloadPriorityClass exists,
or when a globalDefault Pod PriorityClass is configured, its name (e.g., &quot;default&quot;) can be used
in nameExpressions to match or exclude workloads that do not explicitly specify a priority class.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>sourceRef</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PriorityClassSourceRef"><code>PriorityClassSourceRef</code></a>
</td>
<td>
   <p>sourceRef filters workloads by the API group and kind of their priority class
(matched against Workload.spec.priorityClassRef.group and Workload.spec.priorityClassRef.kind;
workloads without a priorityClassRef do not match when sourceRef is set).
If omitted, priority classes of any supported source (WorkloadPriorityClass or Pod PriorityClass) match.</p>
</td>
</tr>
<tr><td><code>nameExpressions</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PriorityClassSelectorRequirement"><code>[]PriorityClassSelectorRequirement</code></a>
</td>
<td>
   <p>nameExpressions is a list of priority class name selector requirements
(matched against Workload.spec.priorityClassRef.name). The requirements are ANDed.
If omitted, no priority class name restrictions are enforced.
When set, nameExpressions must contain at least one requirement.</p>
</td>
</tr>
</tbody>
</table>

## `PreemptionConfigPriorityConstraint`     {#kueue-x-k8s-io-v1alpha1-PreemptionConfigPriorityConstraint}
    

**Appears in:**

- [PreemptionConfigPreemptionCandidateSelector](#kueue-x-k8s-io-v1alpha1-PreemptionConfigPreemptionCandidateSelector)


<p>PreemptionConfigPriorityConstraint defines the requirements for the priority of preemption candidates.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>mode</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionConfigPriorityMode"><code>PreemptionConfigPriorityMode</code></a>
</td>
<td>
   <p>mode specifies whether priority comparison uses base or boosted (effective) priority.</p>
</td>
</tr>
<tr><td><code>comparison</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-NumericComparison"><code>NumericComparison</code></a>
</td>
<td>
   <p>comparison defines how the candidate's priority compares to the preemptor's priority.
For example, &quot;LessThan&quot; means that only workloads with lower
priority will be allowed as preemption candidates.</p>
</td>
</tr>
</tbody>
</table>

## `PreemptionConfigPriorityMode`     {#kueue-x-k8s-io-v1alpha1-PreemptionConfigPriorityMode}
    
(Alias of `string`)

**Appears in:**

- [PreemptionConfigPriorityConstraint](#kueue-x-k8s-io-v1alpha1-PreemptionConfigPriorityConstraint)


<p>PreemptionConfigPriorityMode defines whether base or boosted (effective) priority is used when comparing candidates against the preemptor.
Possible values are:</p>
<ul>
<li>&quot;Base&quot;: uses the raw priority value as assigned in the Workload resource (<code>spec.priority</code>) for both the candidate and preemptor, ignoring any priority boost.</li>
<li>&quot;Boosted&quot;: uses the effective priority value, adjusted by the priority boost mechanism (if enabled), for both the candidate and preemptor.</li>
</ul>




## `PreemptionConfigSpec`     {#kueue-x-k8s-io-v1alpha1-PreemptionConfigSpec}
    

**Appears in:**

- [PreemptionConfig](#kueue-x-k8s-io-v1alpha1-PreemptionConfig)


<p>PreemptionConfigSpec defines the desired state of PreemptionConfig</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>rules</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionConfigPreemptionRule"><code>[]PreemptionConfigPreemptionRule</code></a>
</td>
<td>
   <p>rules specifies preemption candidate selection rules.</p>
</td>
</tr>
</tbody>
</table>

## `PreemptionConfigTimeConstraints`     {#kueue-x-k8s-io-v1alpha1-PreemptionConfigTimeConstraints}
    

**Appears in:**

- [PreemptionConfigPreemptionCandidateSelector](#kueue-x-k8s-io-v1alpha1-PreemptionConfigPreemptionCandidateSelector)


<p>PreemptionConfigTimeConstraints groups time-based constraints for filtering
preemption candidates.
Multiple constraints are joined using logical AND (all specified constraints must be satisfied).
At least one constraint must be specified.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>execution</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionConfigDurationConstraint"><code>PreemptionConfigDurationConstraint</code></a>
</td>
<td>
   <p>execution defines the requirements for candidates based on cumulative execution duration.
A workload's cumulative execution duration is the total duration spent in the Admitted
state across admission cycles (the sum of accumulated past execution duration and the
elapsed duration of the current admission, if currently admitted).
Workloads not matching these requirements will not be considered as preemption candidates.
If not specified, no execution requirements are enforced.</p>
</td>
</tr>
<tr><td><code>sinceCreation</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionConfigDurationConstraint"><code>PreemptionConfigDurationConstraint</code></a>
</td>
<td>
   <p>sinceCreation defines the requirements for candidates based on workload age since creation.
A workload's time since creation is the elapsed duration measured from metadata.creationTimestamp
until the time of preemption evaluation.
Workloads not matching these requirements will not be considered as preemption candidates.
If not specified, no since creation requirements are enforced.</p>
</td>
</tr>
</tbody>
</table>

## `PreemptionLimitAggregation`     {#kueue-x-k8s-io-v1alpha1-PreemptionLimitAggregation}
    
(Alias of `string`)

**Appears in:**

- [PreemptionLimitSpec](#kueue-x-k8s-io-v1alpha1-PreemptionLimitSpec)


<p>PreemptionLimitAggregation specifies the grouping level for counting preemption events.
Possible values are:</p>
<ul>
<li>&quot;Global&quot;: restricts the total number of preemption events across the entire cluster within the sliding time window.</li>
<li>&quot;ByPreemptorClusterQueue&quot;: restricts the number of preemption events triggered by workloads originating from a specific ClusterQueue within the sliding time window.</li>
<li>&quot;ByPreempteeClusterQueue&quot;: restricts the number of preemption events targeting workloads belonging to a specific ClusterQueue within the sliding time window.</li>
<li>&quot;ByPreempteeWorkload&quot;: restricts how many times an individual workload can be preempted within the sliding time window.</li>
</ul>




## `PreemptionLimitSpec`     {#kueue-x-k8s-io-v1alpha1-PreemptionLimitSpec}
    

**Appears in:**

- [PreemptionLimit](#kueue-x-k8s-io-v1alpha1-PreemptionLimit)


<p>PreemptionLimitSpec defines the desired state of PreemptionLimit</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>aggregation</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionLimitAggregation"><code>PreemptionLimitAggregation</code></a>
</td>
<td>
   <p>aggregation specifies the grouping level for counting preemption events under this limit.</p>
</td>
</tr>
<tr><td><code>configSelector</code> <B>[Required]</B><br/>
<a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#labelselector-v1-meta"><code>k8s.io/apimachinery/pkg/apis/meta/v1.LabelSelector</code></a>
</td>
<td>
   <p>configSelector selects PreemptionConfigs to which this limit applies.
An empty selector ({}) matches all PreemptionConfigs.</p>
</td>
</tr>
<tr><td><code>preemptorClusterQueueSelector</code><br/>
<a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#labelselector-v1-meta"><code>k8s.io/apimachinery/pkg/apis/meta/v1.LabelSelector</code></a>
</td>
<td>
   <p>preemptorClusterQueueSelector selects ClusterQueues of preempting workloads to which this limit applies.
Defaults to an empty selector, which accepts all ClusterQueues.</p>
</td>
</tr>
<tr><td><code>preempteeClusterQueueSelector</code><br/>
<a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#labelselector-v1-meta"><code>k8s.io/apimachinery/pkg/apis/meta/v1.LabelSelector</code></a>
</td>
<td>
   <p>preempteeClusterQueueSelector selects ClusterQueues of preemptee workloads to which this limit applies.
Defaults to an empty selector, which accepts all ClusterQueues.</p>
</td>
</tr>
<tr><td><code>limit</code> <B>[Required]</B><br/>
<code>int32</code>
</td>
<td>
   <p>limit defines how many preemption events can occur within the given time window.
An event is defined as a confirmed (preemptor, preemptee) eviction pair.
Setting limit to 0 blocks all matching preemptions under this limit.</p>
</td>
</tr>
<tr><td><code>windowSeconds</code> <B>[Required]</B><br/>
<code>int32</code>
</td>
<td>
   <p>windowSeconds specifies the sliding time window duration, in seconds.
Must be between 1 (to prevent sub-second thrashing) and 604800 (7 days), inclusive.</p>
</td>
</tr>
</tbody>
</table>

## `PreemptionLimitStatus`     {#kueue-x-k8s-io-v1alpha1-PreemptionLimitStatus}
    

**Appears in:**

- [PreemptionLimit](#kueue-x-k8s-io-v1alpha1-PreemptionLimit)


<p>PreemptionLimitStatus defines the observed state of PreemptionLimit</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>window</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionLimitWindowStatus"><code>PreemptionLimitWindowStatus</code></a>
</td>
<td>
   <p>window is the periodically refreshed state of the sliding time window of this limit.</p>
</td>
</tr>
</tbody>
</table>

## `PreemptionLimitTopAggregatedCount`     {#kueue-x-k8s-io-v1alpha1-PreemptionLimitTopAggregatedCount}
    

**Appears in:**

- [PreemptionLimitWindowStatus](#kueue-x-k8s-io-v1alpha1-PreemptionLimitWindowStatus)


<p>PreemptionLimitTopAggregatedCount tracks the number of preemptions issued for one of the top aggregation units.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>key</code> <B>[Required]</B><br/>
<code>string</code>
</td>
<td>
   <p>key identifies the aggregation unit.
For Global aggregation it is &quot;Global&quot;.
For ByPreemptorClusterQueue and ByPreempteeClusterQueue aggregations it is the ClusterQueue name.
For ByPreempteeWorkload aggregation it is <code>&lt;namespace&gt;/&lt;workload-name&gt;</code>.</p>
</td>
</tr>
<tr><td><code>value</code> <B>[Required]</B><br/>
<code>int32</code>
</td>
<td>
   <p>value is the number of preemptions recorded within the sliding time window.</p>
</td>
</tr>
</tbody>
</table>

## `PreemptionLimitWindowStatus`     {#kueue-x-k8s-io-v1alpha1-PreemptionLimitWindowStatus}
    

**Appears in:**

- [PreemptionLimitStatus](#kueue-x-k8s-io-v1alpha1-PreemptionLimitStatus)


<p>PreemptionLimitWindowStatus defines the state of the sliding time window for a PreemptionLimit.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>lastUpdateTime</code> <B>[Required]</B><br/>
<a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#time-v1-meta"><code>k8s.io/apimachinery/pkg/apis/meta/v1.Time</code></a>
</td>
<td>
   <p>lastUpdateTime is the time when the status was last updated.</p>
</td>
</tr>
<tr><td><code>topAggregatedCounts</code><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PreemptionLimitTopAggregatedCount"><code>[]PreemptionLimitTopAggregatedCount</code></a>
</td>
<td>
   <p>topAggregatedCounts shows number of issued preemptions
for this limit. Periodically updated
and only for informational purposes.
Restricted to the top 100 counts to fit within CRD size limits.</p>
</td>
</tr>
</tbody>
</table>

## `PriorityClassGroup`     {#kueue-x-k8s-io-v1alpha1-PriorityClassGroup}
    
(Alias of `string`)

**Appears in:**

- [PriorityClassSourceRef](#kueue-x-k8s-io-v1alpha1-PriorityClassSourceRef)


<p>PriorityClassGroup indicates the API group of the PriorityClass object.</p>




## `PriorityClassKind`     {#kueue-x-k8s-io-v1alpha1-PriorityClassKind}
    
(Alias of `string`)

**Appears in:**

- [PriorityClassSourceRef](#kueue-x-k8s-io-v1alpha1-PriorityClassSourceRef)


<p>PriorityClassKind is the kind of the PriorityClass object.</p>




## `PriorityClassSelectorOperator`     {#kueue-x-k8s-io-v1alpha1-PriorityClassSelectorOperator}
    
(Alias of `string`)

**Appears in:**

- [PriorityClassSelectorRequirement](#kueue-x-k8s-io-v1alpha1-PriorityClassSelectorRequirement)


<p>PriorityClassSelectorOperator is the set of operators that can be used in a PriorityClassSelectorRequirement.</p>




## `PriorityClassSelectorRequirement`     {#kueue-x-k8s-io-v1alpha1-PriorityClassSelectorRequirement}
    

**Appears in:**

- [PreemptionConfigPriorityClassSelector](#kueue-x-k8s-io-v1alpha1-PreemptionConfigPriorityClassSelector)


<p>PriorityClassSelectorRequirement is a selector that contains values and an operator
that relates the priority class name (Workload.spec.priorityClassRef.name) to the set of values.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>operator</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PriorityClassSelectorOperator"><code>PriorityClassSelectorOperator</code></a>
</td>
<td>
   <p>operator represents a priority class name's relationship to a set of values.
Valid operators are In and NotIn.</p>
</td>
</tr>
<tr><td><code>values</code> <B>[Required]</B><br/>
<code>[]string</code>
</td>
<td>
   <p>values is an array of priority class names (matched against Workload.spec.priorityClassRef.name).
For In, a workload matches only if its spec.priorityClassRef.name equals any value in this list
(workloads without a priorityClassRef do not match).
For NotIn, a workload matches only if its spec.priorityClassRef.name does not equal any value
in this list (workloads without a priorityClassRef always match).</p>
</td>
</tr>
</tbody>
</table>

## `PriorityClassSourceRef`     {#kueue-x-k8s-io-v1alpha1-PriorityClassSourceRef}
    

**Appears in:**

- [PreemptionConfigPriorityClassSelector](#kueue-x-k8s-io-v1alpha1-PreemptionConfigPriorityClassSelector)


<p>PriorityClassSourceRef identifies the API group and kind of a priority class source.</p>


<table class="table">
<thead><tr><th width="30%">Field</th><th>Description</th></tr></thead>
<tbody>
    
  
<tr><td><code>group</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PriorityClassGroup"><code>PriorityClassGroup</code></a>
</td>
<td>
   <p>group is the API group of the PriorityClass object.
Use &quot;kueue.x-k8s.io&quot; for WorkloadPriorityClass.
Use &quot;scheduling.k8s.io&quot; for Pod PriorityClass.</p>
</td>
</tr>
<tr><td><code>kind</code> <B>[Required]</B><br/>
<a href="#kueue-x-k8s-io-v1alpha1-PriorityClassKind"><code>PriorityClassKind</code></a>
</td>
<td>
   <p>kind is the kind of the PriorityClass object.
Use &quot;WorkloadPriorityClass&quot; for group &quot;kueue.x-k8s.io&quot;.
Use &quot;PriorityClass&quot; for group &quot;scheduling.k8s.io&quot;.</p>
</td>
</tr>
</tbody>
</table>

## `ResourceFlavorReference`     {#kueue-x-k8s-io-v1alpha1-ResourceFlavorReference}
    
(Alias of `string`)

**Appears in:**

- [CapacityProviderNormalizedCapacityFlavor](#kueue-x-k8s-io-v1alpha1-CapacityProviderNormalizedCapacityFlavor)

- [CapacityProviderOrchestratedFlavor](#kueue-x-k8s-io-v1alpha1-CapacityProviderOrchestratedFlavor)

- [EffectiveCapacityFlavor](#kueue-x-k8s-io-v1alpha1-EffectiveCapacityFlavor)


<p>TODO: once we graduate this API to beta, we should leverage beta API's ResourceFlavorReference type instead of Alpha one.
ResourceFlavorReference is the name of the ResourceFlavor.</p>




## `SubtreeRootRefKind`     {#kueue-x-k8s-io-v1alpha1-SubtreeRootRefKind}
    
(Alias of `string`)

**Appears in:**

- [CapacityDistributionSubtreeRootRef](#kueue-x-k8s-io-v1alpha1-CapacityDistributionSubtreeRootRef)




  