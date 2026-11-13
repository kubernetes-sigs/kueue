/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package features

import (
	"maps"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/util/version"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/component-base/featuregate"
)

const (
	// owner: @trasc
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/420-partial-admission
	//
	// Enables partial admission.
	PartialAdmission featuregate.Feature = "PartialAdmission"

	// owner: @yaroslava-serdiuk
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/12100-partial-scale-up

	// Enables partial scale up for elastic jobs.
	ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp featuregate.Feature = "ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp"

	// owner: @KunWuLuan
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/582-preempt-based-on-flavor-order
	//
	// Enables flavor fungibility.
	FlavorFungibility featuregate.Feature = "FlavorFungibility"

	// owner: @pbundyra
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/168-2-pending-workloads-visibility
	//
	// Enables Kueue visibility on demand
	VisibilityOnDemand featuregate.Feature = "VisibilityOnDemand"

	// Allows disabling WaitForPodsReady during the migration period.
	//
	// Deprecated: planned to be removed in 0.23. Temporary option while WaitForPodsReady is enabled by default.
	DisableWaitForPodsReady featuregate.Feature = "DisableWaitForPodsReady"

	// owner: @tenzen-y
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/13502-unscheduled-pods-timeout
	//
	// Tracks Pod scheduling and enables a separate timeout for unscheduled Pods.
	WaitForPodsReadyUnscheduledTimeout featuregate.Feature = "WaitForPodsReadyUnscheduledTimeout"

	// owner: @j-skiba
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/15423-wait-for-pods-ready-max-not-ready
	//
	// Enables the kueue.x-k8s.io/pod-group-max-not-ready-count annotation, which sets the
	// maximum number of not-ready Pods tolerated for a Pod group to satisfy PodsReady.
	WaitForPodsReadyMaxNotReady featuregate.Feature = "WaitForPodsReadyMaxNotReady"

	// owner: @yaroslava-serdiuk
	// kep: https://github.com/kubernetes-sigs/kueue/issues/1283
	//
	// Enable priority sorting within the cohort.
	PrioritySortingWithinCohort featuregate.Feature = "PrioritySortingWithinCohort"

	// owner: @mukund-wayve
	// kep: https://github.com/kubernetes-sigs/kueue/issues/9406
	//
	// In fair sharing preemption, allow preemption when the preemptor's
	// AlmostLCA with the target is within nominal quota for the requested
	// resources, bypassing DRS gates.
	FairSharingPreemptWithinNominal featuregate.Feature = "FairSharingPreemptWithinNominal"

	// owner: @mukund-wayve
	// kep: https://github.com/kubernetes-sigs/kueue/issues/9406
	//
	// In fair sharing admission ordering, prefer workloads whose subtree
	// is not borrowing on the workload's requested flavors, checked at
	// every level of the cohort hierarchy.
	FairSharingPrioritizeNonBorrowing featuregate.Feature = "FairSharingPrioritizeNonBorrowing"

	// owner: @apullo777
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/14596-fair-sharing-refill
	// issue: https://github.com/kubernetes-sigs/kueue/issues/9345
	//
	// In fair sharing, when a workload is admitted, pop the next workload
	// from the same ClusterQueue so it joins the running scheduling cycle
	// instead of waiting for the next one, bounded by a per-cycle budget. A
	// refilled workload is only admitted when its assignment mode is Fit; it
	// never preempts or reserves capacity mid-cycle. The gate has no effect
	// when waitForPodsReady blocks admission.
	FairSharingRefill featuregate.Feature = "FairSharingRefill"

	// owner: @trasc
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/693-multikueue
	//
	// Enables MultiKueue support.
	MultiKueue featuregate.Feature = "MultiKueue"

	// owner: @kevin85421
	// issue: https://github.com/kubernetes-sigs/kueue/issues/14779
	//
	// Enables clearing ttlSecondsAfterFinished when creating remote batch Jobs.
	MultiKueueBatchJobClearingTTLSecondsAfterFinishedOnWorkerCluster featuregate.Feature = "MultiKueueBatchJobClearingTTLSecondsAfterFinishedOnWorkerCluster"

	// owner: @kevin85421
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/13243-multikueue-ray-worker-autoscaling
	//
	// Enables in-tree autoscaling for MultiKueue-managed Ray workloads.
	MultiKueueRayInTreeAutoscaling featuregate.Feature = "MultiKueueRayInTreeAutoscaling"

	// owner: @mimowo
	//
	// Enable Topology Aware Scheduling allowing to optimize placement of Pods
	// to put them on closely located nodes (e.g. within the same rack or block).
	TopologyAwareScheduling featuregate.Feature = "TopologyAwareScheduling"

	// owner: @gola
	// issue: https://github.com/kubernetes-sigs/kueue/issues/16337
	//
	// Account for bound TAS Pods after their Workload reservation ends and defer
	// admission rather than preempting additional Workloads while they release.
	TASResidualPodAccounting featuregate.Feature = "TASResidualPodAccounting"

	// owner: @kpostoffice
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/1833-metrics-for-local-queue
	//
	// Enabled gathering of LocalQueue metrics
	LocalQueueMetrics featuregate.Feature = "LocalQueueMetrics"

	// owner: @pbundyra
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2724-topology-aware-scheduling
	//
	// Enable to set use Mixed algorithm (BestFit or LeastFreeCapacity) for TAS which switch the algorithm based on TAS requirements level.
	TASProfileMixed featuregate.Feature = "TASProfileMixed"

	// owner: @pbundyra
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/4136-admission-fair-sharing
	//
	// Enable admission fair sharing
	AdmissionFairSharing featuregate.Feature = "AdmissionFairSharing"

	// owner: @apullo777
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/4136-admission-fair-sharing
	//
	// Move the AFS accounting anchor from admission to actively holding a quota
	// reservation. Entry-penalty settlement and sampled LocalQueue usage move
	// together, so Workloads waiting on their AdmissionChecks already count
	// towards AFS usage.
	AdmissionFairSharingAnchorAtQuotaReservation featuregate.Feature = "AdmissionFairSharingAnchorAtQuotaReservation"

	// owner: @pajakd
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2724-topology-aware-scheduling
	//
	// Enable replacement of failed node in TAS.
	TASFailedNodeReplacement featuregate.Feature = "TASFailedNodeReplacement"

	// owner: @ichekrygin
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/77-dynamically-sized-jobs
	//
	// ElasticJobsViaWorkloadSlices enables workload-slices support.
	ElasticJobsViaWorkloadSlices featuregate.Feature = "ElasticJobsViaWorkloadSlices"

	// owner: @neilb-dotcom
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/14615-elastic-jobs-provisioning-request-scope
	//
	// Enables ProvisioningRequest integration with elastic workload slices.
	ElasticJobsViaWorkloadSlicesForProvisioningRequests featuregate.Feature = "ElasticJobsViaWorkloadSlicesForProvisioningRequests"

	// owner: @sohankunkerkar
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/77-dynamically-sized-jobs
	//
	// ElasticJobsViaWorkloadSlicesWithTAS enables TAS integration with elastic workload slices.
	// Requires both ElasticJobsViaWorkloadSlices and TopologyAwareScheduling to be enabled.
	ElasticJobsViaWorkloadSlicesWithTAS featuregate.Feature = "ElasticJobsViaWorkloadSlicesWithTAS"

	// owner: @neilb-dotcom
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/77-dynamically-sized-jobs
	//
	// Allows a replacement workload slice to be assigned a different resource
	// flavor than the slice it replaces when the replaced PodSet has zero pods,
	// so an elastic job scaling up from zero is not pinned to the flavor chosen
	// while it was empty.
	ElasticJobsViaWorkloadSlicesFlavorChangeFromZero featuregate.Feature = "ElasticJobsViaWorkloadSlicesFlavorChangeFromZero"

	// owner: @reruno
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/77-dynamically-sized-jobs
	//
	// Enables elastic SparkApplications with dynamic allocation via workload slices.
	ElasticJobsViaWorkloadSlicesForSparkApplication featuregate.Feature = "ElasticJobsViaWorkloadSlicesForSparkApplication"

	// owner: @pbundyra
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2724-topology-aware-scheduling
	//
	// Evict Workload if Kueue couldn't find replacement for a failed node in TAS in the first attempt.
	TASFailedNodeReplacementFailFast featuregate.Feature = "TASFailedNodeReplacementFailFast"

	// owner: @bolubo
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2724-topology-aware-scheduling
	//
	// Defers the fail-fast eviction of a TAS replacement when in-flight
	// evictions may free a suitable placement for the replacement.
	TASNodeReplacementDeferFailFastWhenUsefulInflightEvictions featuregate.Feature = "TASNodeReplacementDeferFailFastWhenUsefulInflightEvictions"

	// owner: @pajakd
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2724-topology-aware-scheduling
	//
	// In TAS, treat node as failed if the node is not ready and the pods assigned to this node terminate.
	TASReplaceNodeOnPodTermination featuregate.Feature = "TASReplaceNodeOnPodTermination"

	// owner: @Narwhal-fish
	// issue: https://github.com/kubernetes-sigs/kueue/issues/17379
	//
	// In TAS, keep a failed node healthy for a Workload when every Pod index that the
	// Workload's TopologyAssignment places on the node has succeeded, and the Pods are annotated
	// with kueue.x-k8s.io/podset-failed-node-with-succeeded-pods: Keep, so no Pod runs in
	// their place.
	TASKeepNodeWithSucceededPods featuregate.Feature = "TASKeepNodeWithSucceededPods"

	// owner: @tg123
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2724-topology-aware-scheduling
	//
	// TASReplaceMultipleFailedNodes allows up to eight unhealthy nodes per Workload
	// to be replaced incrementally without eviction due to multiple node failures.
	// TASFailedNodeReplacementFailFast remains independent; a ninth distinct node failure triggers eviction.
	TASReplaceMultipleFailedNodes featuregate.Feature = "TASReplaceMultipleFailedNodes"

	// owner: @yakticus
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2724-topology-aware-scheduling
	//
	// Skip TAS assignment recomputation (failed-node replacement and
	// post-eviction requeue) for Workloads owned by a single Pod; the pod
	// cannot relocate and the Workload cannot outlive it, so a recomputed
	// topologyAssignment only diverges from the node the pod runs on.
	// The post-eviction skip applies only once the pod is no longer suspended
	// (its scheduling gate was removed); a pod that is still gated has nothing
	// placed, and its Workload is requeued.
	SkipReassignmentForPodOwnedWorkloads featuregate.Feature = "SkipReassignmentForPodOwnedWorkloads"

	// owner: @pajakd
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2724-topology-aware-scheduling
	//
	// Use balanced placement algorithm in TAS. This feature gate is going to be replaced by an API
	// before graduation or deprecation.
	TASBalancedPlacement featuregate.Feature = "TASBalancedPlacement"

	// owner: @ShaanveerS
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2724-topology-aware-scheduling
	//
	// Enable grouping v1beta2 TopologyAssignments by reusable hostname prefixes.
	TASAssignmentsEncodingByHostnamePrefix featuregate.Feature = "TASAssignmentsEncodingByHostnamePrefix"

	// owner: @alaypatel07
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2941-DRA
	//
	// Enable quota accounting for Dynamic Resource Allocation (DRA) devices in workloads.
	KueueDRAIntegration featuregate.Feature = "KueueDRAIntegration"

	// owner: @sohankunkerkar
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2941-DRA
	//
	// Enable extended resources support for DRA. Allows workloads to request DRA devices
	// via standard resources.requests using DeviceClass extendedResourceName.
	KueueDRAIntegrationExtendedResource featuregate.Feature = "KueueDRAIntegrationExtendedResource"

	// owner: @thc1006
	// issue: https://github.com/kubernetes-sigs/kueue/issues/14763
	//
	// Refuse `pods` in a resource transformation, and as a deviceClassMappings name
	// once KueueDRAIntegration builds the mapper. With it off such a configuration
	// loads, and flavor assignment then overwrites the key with the PodSet count.
	ReservedResourceNameValidation featuregate.Feature = "ReservedResourceNameValidation"

	// owner: @MaysaMacedo
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/7513-quota-check-strategy
	//
	// Enable QuotaCheckStrategy for quota admission.
	QuotaCheckStrategy featuregate.Feature = "QuotaCheckStrategy"

	// owner: @kannon92
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2941-DRA
	//
	// Reject workloads that use DRA resources when the KueueDRAIntegration feature gate is disabled.
	KueueDRARejectWorkloadsWhenDRADisabled featuregate.Feature = "KueueDRARejectWorkloadsWhenDRADisabled"

	// owner: @PannagaRao
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2941-DRA
	//
	// Enable counter-based quota for partitionable DRA devices (e.g., MIG). Tracks
	// counter consumption from ResourceSlice devices via consumesCounters configuration.
	KueueDRAIntegrationPartitionableDevices featuregate.Feature = "KueueDRAIntegrationPartitionableDevices"

	// owner: @sohankunkerkar
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2941-DRA
	//
	// Enable capacity-based quota for DRA devices that allow multiple allocations
	// (consumable capacity, KEP-5075). Tracks consumed capacity dimensions from the
	// device's Capacity field and the workload's capacity.requests.
	KueueDRAIntegrationConsumableCapacity featuregate.Feature = "KueueDRAIntegrationConsumableCapacity"

	// owner: @thc1006
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2941-DRA
	//
	// Charge a DRA firstAvailable request once, the count every alternative asks
	// for on the logical resource every alternative maps to.
	KueueDRAIntegrationPrioritizedList featuregate.Feature = "KueueDRAIntegrationPrioritizedList"

	// owner: @khrm
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2349-multikueue-external-custom-job-support
	//
	// Enable MultiKueue support for external custom Jobs via configurable adapters.
	MultiKueueAdaptersForCustomJobs featuregate.Feature = "MultiKueueAdaptersForCustomJobs"

	// owner: @mszadkow
	//
	// Enable all updates to Workload objects to use Patch Merge instead of Patch Apply.
	WorkloadRequestUseMergePatch featuregate.Feature = "WorkloadRequestUseMergePatch"

	// owner: @kannon92
	// issue: https://github.com/kubernetes-sigs/kueue/issues/12144
	//
	// Enforce safe path validation for locationType=Path MultiKueueCluster
	// kubeconfig references. When enabled (the default), only paths under
	// /etc/multikueue/kubeconfigs/ are accepted. When disabled, the
	// controller falls back to the legacy behavior of allowing any path.
	MultiKueueKubeConfigPathValidation featuregate.Feature = "MultiKueueKubeConfigPathValidation"

	// owner: @pbundyra
	//
	// Enables reclaimable pods counting towards quota.
	ReclaimablePods featuregate.Feature = "ReclaimablePods"

	// owner: @hdp617
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/693-multikueue
	//
	// Enables ClusterProfile integration for MultiKueue.
	MultiKueueClusterProfile featuregate.Feature = "MultiKueueClusterProfile"

	// owner: @kshalot
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/6757
	// Enabled failure recovery of pods stuck in terminating state.
	FailureRecoveryPolicy featuregate.Feature = "FailureRecoveryPolicy"

	// owner: @kannon92
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/8190
	// Enables TLSOptions for TLS MinVersion, CipherSuites, and CurvePreferences for kueue servers
	TLSOptions featuregate.Feature = "TLSOptions"

	// owner: @mykysha
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/3899-remove-finalizers-with-strict-patch
	//
	// Finalizers are removed using a strict patch not to cause race conditions.
	RemoveFinalizersWithStrictPatch featuregate.Feature = "RemoveFinalizersWithStrictPatch"

	// owner: @j-skiba
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/8828
	// Enable workload eviction when node is tainted and pods are not able to run.
	TASReplaceNodeOnNodeTaints featuregate.Feature = "TASReplaceNodeOnNodeTaints"

	// owner: @dkaluza
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/9156
	// Enables pod labeling with corresponding cluster and local queue names
	AssignQueueLabelsForPods featuregate.Feature = "AssignQueueLabelsForPods"

	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2724-topology-aware-scheduling
	//
	// Enable multi-layer topology constraints for TAS, allowing up to 3 slice
	// layers (in addition to the podset-level constraint) for fine-grained
	// placement across deep topology hierarchies.
	TASMultiLayerTopology featuregate.Feature = "TASMultiLayerTopology"

	// owner: @sohankunkerkar
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/9694
	// Skip equivalent inadmissible workloads in BestEffortFIFO scheduling.
	SchedulingEquivalenceHashing featuregate.Feature = "SchedulingEquivalenceHashing"

	// owner: @venuchitta
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/14534
	// Exclude the PodSet name from the scheduling equivalence hash. Flavor assignment
	// does not use the name, so including it splits otherwise equivalent Workloads.
	SchedulingEquivalenceHashingIgnorePodSetName featuregate.Feature = "SchedulingEquivalenceHashingIgnorePodSetName"

	//
	// PodGroupSchedulingShapeOrdering enables ordering PodSets in Pod groups
	// according to their scheduling shape rather than their role hash.
	PodGroupSchedulingShapeOrdering featuregate.Feature = "PodGroupSchedulingShapeOrdering"

	// owner: @IrvingMg
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/7066-custom-metric-labels
	//
	// Enable custom metadata labels on Kueue metrics
	CustomMetricLabels featuregate.Feature = "CustomMetricLabels"

	// owner: @ankushbbbr
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/16029-metrics-access-control
	//
	// Allows disabling metrics authentication and authorization on loopback listeners.
	MetricsAccessControl featuregate.Feature = "MetricsAccessControl"

	// owner: @everpeace
	//
	// pr: https://github.com/kubernetes-sigs/kueue/pull/7268#issuecomment-3890609376
	// Enables the Kubeflow's SparkApplication integration
	SparkApplicationIntegration featuregate.Feature = "SparkApplicationIntegration"

	// owner: @kshalot
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/8303
	// Enables preemption orchestration in MultiKueue worker clusters, preventing
	// concurrent preemptions causing disruptions to other workloads.
	MultiKueueOrchestratedPreemption featuregate.Feature = "MultiKueueOrchestratedPreemption"

	// owner: @vladikkuzn
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/7990-priority-boost
	//
	// Enable priority boost via the Workload spec.priorityBoost field,
	// allowing external controllers to adjust a workload's effective priority.
	PriorityBoost featuregate.Feature = "PriorityBoost"

	// owner: @VassilisVassiliadis
	//
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/6915-scheduling-gated-by-annotation
	//
	// Enables gating the admission of workloads based on annotations.
	AdmissionGatedBy featuregate.Feature = "AdmissionGatedBy"

	// owner: @mbobrovskyi
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/9872
	//
	// ShortWorkloadNames ensures that generated Workload names do not exceed
	// 63 characters, making them compatible with Kubernetes label value limits.
	ShortWorkloadNames featuregate.Feature = "ShortWorkloadNames"

	// owner: @tkillian
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/6143-quota-release-strategy
	//
	// When enabled, pods with a DeletionTimestamp are treated as inactive in the
	// Pod integration's IsActive() check, allowing quota to be released immediately
	// when preempted pods begin terminating rather than waiting for the grace period.
	FastQuotaReleaseInPodIntegration featuregate.Feature = "FastQuotaReleaseInPodIntegration"

	// owner: @anguszzzz
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/15148
	// When enabled, the Pod integration does not build pod group Workloads from
	// terminating pods. A group whose pods are all terminating, with no Workload left,
	// is finalized without one (introduced in https://github.com/kubernetes-sigs/kueue/pull/15154).
	// A new group Workload is built without the pods that are being deleted on a node,
	// and Kueue removes their finalizer.
	FinalizeTerminatingPodGroups featuregate.Feature = "FinalizeTerminatingPodGroups"

	// owner: @ShaanveerS
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/7259
	// Enables rejecting updates to ClusterQueues with invalid
	// AdmissionCheckStrategy.OnFlavors references.
	RejectUpdatesToCQWithInvalidOnFlavors featuregate.Feature = "RejectUpdatesToCQWithInvalidOnFlavors"

	// owner: @sebest
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/1789
	// Finish workloads whose controller owner no longer exists, preventing
	// stale workload accumulation (e.g., after PodsReady timeout eviction
	// deletes a Deployment-owned pod).
	FinishOrphanedWorkloads featuregate.Feature = "FinishOrphanedWorkloads"

	// owner: @Mostafahassen1
	//
	// kep: https://github.com/kubernetes-sigs/kueue/pull/10877#issuecomment-4412688735
	// Enables configurable stepSize for the MultiKueue Incremental Dispatcher.
	MultiKueueIncrementalDispatcherConfig featuregate.Feature = "MultiKueueIncrementalDispatcherConfig"

	// owner: @andrewseif
	//
	// kep: https://github.com/kubernetes-sigs/kueue/issues/12854
	// Enables the MultiKueue Incremental Dispatcher to nominate worker clusters in the
	// order defined in MultiKueueConfig.spec.clusters. When disabled, clusters are
	// nominated in alphabetical order.
	MultiKueueIncrementalDispatcherRespectConfigOrder featuregate.Feature = "MultiKueueIncrementalDispatcherRespectConfigOrder"

	// owner: @pbundyra
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/8691-concurrent-admission
	//
	// Enables Concurrent Admission feature which allows pursuing multiple ResourceFlavors in parallel.
	ConcurrentAdmission featuregate.Feature = "ConcurrentAdmission"

	// Enable recording of WorkloadCreationLatency metric.
	MetricForWorkloadCreationLatency featuregate.Feature = "MetricForWorkloadCreationLatency"

	// owner: @j-skiba
	// issue: https://github.com/kubernetes-sigs/kueue/issues/10902
	// Enable evaluation of preferredDuringSchedulingIgnoredDuringExecution node affinities during scheduling in TAS.
	// The preferred affinity will take precedence over the placement policy (eg. BestFit , LeastFreeCapacity).
	TASRespectNodeAffinityPreferred featuregate.Feature = "TASRespectNodeAffinityPreferred"

	// owner: @ivnovakov
	// issue: https://github.com/kubernetes-sigs/kueue/issues/10032
	//
	// WorkloadIdentifierAnnotations makes Kueue read and write the workload identifiers
	// (pod-group-name and prebuilt-workload-name) via annotations. When the gate is
	// disabled, the label-based identifiers are used instead.
	WorkloadIdentifierAnnotations featuregate.Feature = "WorkloadIdentifierAnnotations"

	// owner: @atosatto
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/10765-workload-priority-class-defaulting
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/10765
	// Enable defaulting of WorkloadPriorityClass to a WorkloadPriorityClass
	// named "default" when no explicit priority class label is set.
	WorkloadPriorityClassDefaulting featuregate.Feature = "WorkloadPriorityClassDefaulting"

	// owner: @mszadkow
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/7539
	// Enable reporting of Cohort related metrics (also including ClusterQueueInfo metric).
	MetricsForCohorts featuregate.Feature = "MetricsForCohorts"

	// owner: @MatteoFari
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/11677
	// Enables cleaning up ProvisioningRequests owned by an evicted Workload.
	CleanupProvisioningRequestsOnEviction featuregate.Feature = "CleanupProvisioningRequestsOnEviction"

	// owner: @tenzen-y
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2724-topology-aware-scheduling
	// issue: https://github.com/kubernetes-sigs/kueue/issues/10659
	// Enable accurately topology aware scheduling when multiple flavors cover the same Node.
	TASHandleOverlappingFlavors featuregate.Feature = "TASHandleOverlappingFlavors"

	// owner: @sohankunkerkar
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2724-topology-aware-scheduling
	// issue: https://github.com/kubernetes-sigs/kueue/issues/10548
	// Enable per-node capacity and feasibility checks on Topologies which do not
	// declare kubernetes.io/hostname as their lowest level. Without it such a
	// Topology is evaluated per declared domain, so a Workload fitting a domain's
	// total capacity is admitted even when no single node can hold a Pod, and a
	// rack of CPU-only nodes passes for a Workload requesting devices.
	TASNodeFeasibilityForAllLevels featuregate.Feature = "TASNodeFeasibilityForAllLevels"

	// owner: @sohankunkerkar
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2724-topology-aware-scheduling
	// issue: https://github.com/kubernetes-sigs/kueue/issues/15373
	// Check the leader PodSet's own node selector, tolerations and node affinity
	// when choosing a domain for a PodSet group. Without it TAS filters nodes with
	// the workers' PodSet alone, so a leader with a different template is admitted
	// onto a node it cannot run on and stays Pending holding quota.
	TASLeaderPodSetFeasibility featuregate.Feature = "TASLeaderPodSetFeasibility"

	// owner: @j-skiba
	// kep: https://github.com/kubernetes-sigs/kueue/issues/10852
	//
	// UnadmittedWorkloadsObservability enables granular Prometheus metrics and
	// updates status reasons for QuotaReserved/Admitted conditions to use tiered reasons.
	UnadmittedWorkloadsObservability featuregate.Feature = "UnadmittedWorkloadsObservability"

	// owner: @mimowo
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2724-topology-aware-scheduling
	//
	// Enable re-computing the assignment within the same scheduling cycle when a TAS workload doesn't fit.
	// Requires TopologyAwareScheduling to be enabled.
	TASRecomputeAssignmentWithinSchedulingCycle featuregate.Feature = "TASRecomputeAssignmentWithinSchedulingCycle"

	// owner: @j-skiba
	// kep: https://github.com/kubernetes-sigs/kueue/issues/10852
	//
	// UnadmittedWorkloadsExplicitStatus gates the immediate, proactive
	// initialization of both QuotaReserved and Admitted status conditions
	// to False during a workload's first reconciliation.
	// This feature gate requires UnadmittedWorkloadsObservability to be enabled to take effect.
	UnadmittedWorkloadsExplicitStatus featuregate.Feature = "UnadmittedWorkloadsExplicitStatus"

	// owner: @kevin85421
	// pr: https://github.com/kubernetes-sigs/kueue/pull/17591
	//
	// Uses the HeadPodReady condition to determine RayCluster readiness instead of
	// the cluster state, so unready workers do not block readiness of a usable head.
	// Requires KubeRay v1.3.0 or later.
	RayClusterHeadPodReady featuregate.Feature = "RayClusterHeadPodReady"

	// owner: @kevin85421
	// pr: https://github.com/kubernetes-sigs/kueue/pull/16094
	//
	// Enables webhook validation that requires zero-downtime RayService upgrades
	// to use elastic workload slicing.
	RayServiceValidateUpgradeStrategy featuregate.Feature = "RayServiceValidateUpgradeStrategy"

	// owner: @kevin85421
	// pr: https://github.com/kubernetes-sigs/kueue/pull/16870
	//
	// Enables using the top-level RayService suspend field. Disable this gate
	// when using a KubeRay version older than 1.7.
	KubeRayServiceUsingTopLevelSuspend featuregate.Feature = "KubeRayServiceUsingTopLevelSuspend"

	// owner: @j-skiba
	//
	// Enable caching node matching results (NodeSelector, Tolerations, Affinity) per workload/PodSet
	// to be reused within a single scheduling cycle by TAS evaluations corresponding to different
	// sets of preemption candidates.
	TASCacheNodeMatchResults featuregate.Feature = "TASCacheNodeMatchResults"

	// owner: @j-skiba
	//
	// Enables caching of remaining capacity and clone reduction in TAS Flavor Snapshot.
	TASCachingRemainingResources featuregate.Feature = "TASCachingRemainingResources"

	// owner: @tenzen-y
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/12580
	// Enables caching the immutable TAS topology tree on the TASFlavorCache and reusing it
	// across scheduling cycles while the nodesCache generation is unchanged. When disabled,
	// every snapshot builds a tree of its own and none is ever shared between snapshots,
	// which is the behavior before the tree cache was introduced. Kept as an off-switch in
	// case a stale or shared tree is suspected in a production TAS deployment.
	TASCacheTopologyTree featuregate.Feature = "TASCacheTopologyTree"

	// owner: @kshalot
	//
	// issue: https://github.com/kubernetes-sigs/kueue/issues/8871
	// Enable shallow integration of the https://github.com/kubernetes-sigs/scheduler-library.
	// The core scheduling loop is still calculated by native kueue logic.
	// Scheduler library is used as feasibility-checker.
	SchedulerLibraryIntegration featuregate.Feature = "SchedulerLibraryIntegration"

	// owner: @sohankunkerkar
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2941-DRA
	// issue: https://github.com/kubernetes-sigs/kueue/issues/10548
	//
	// Enable per-node DRA device feasibility checking before admission, so a Workload
	// with ResourceClaims is not admitted when no node can satisfy them.
	KueueDRADeviceFeasibility featuregate.Feature = "KueueDRADeviceFeasibility"

	// owner: @sohankunkerkar
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2941-DRA
	// issue: https://github.com/kubernetes-sigs/kueue/issues/16112
	//
	// Enable DRA device taints and tolerations in device feasibility, for taints that drivers
	// publish in ResourceSlices and taints applied by DeviceTaintRules.
	KueueDRAIntegrationDeviceTaints featuregate.Feature = "KueueDRAIntegrationDeviceTaints"

	// owner: @j-skiba
	//
	// VectorizedResourceRequests enables slice-based indexing for resource requests in TAS snapshots,
	// replacing map lookups for higher performance during scheduling and preemption.
	VectorizedResourceRequests featuregate.Feature = "VectorizedResourceRequests"

	// owner: @zhengchenyu
	//
	// Enables caching and reusing the per-ClusterQueue candidate ordering across
	// preemptors within a single scheduling cycle in classical preemption, and the
	// lazy segment/bucket merge iterator that consumes it, instead of re-sorting a
	// flat candidate list for every preemptor.
	ClassicalPreemptionCandidateOrderCache featuregate.Feature = "ClassicalPreemptionCandidateOrderCache"

	// owner: @vladikkuzn
	//
	// When an existing PodTemplate at the deterministic name differs from the Kueue-derived
	// spec, replace it (delete+create) so the ProvisioningRequest never adopts foreign/stale
	// contents. A recreate that races the still-finalizing delete returns the error and is
	// retried by the next reconcile with backoff. Disable to reuse the existing PodTemplate
	// without content validation (previous dangerous behavior).
	EnforceProvisioningPodTemplateContents featuregate.Feature = "EnforceProvisioningPodTemplateContents"

	// owner: @vladikkuzn
	//
	// Rejects Workloads with negative container or pod-level resource requests/limits.
	WorkloadValidateResourcesAreNonNegative featuregate.Feature = "WorkloadValidateResourcesAreNonNegative"

	// owner: mszadkow
	//
	// Rejects Workloads with non-positive TAS slice sizes in PodSet topology requests.
	TASValidateWorkloadSliceSize featuregate.Feature = "TASValidateWorkloadSliceSize"

	// owner: @cryo-zd
	//
	// pr: https://github.com/kubernetes-sigs/kueue/pull/15262
	// Rejects an explicit false value for the unconstrained TAS annotation.
	// Disable temporarily to preserve compatibility with existing workloads that
	// used the previously accepted value while they are corrected.
	TASRejectFalseUnconstrainedTopology featuregate.Feature = "TASRejectFalseUnconstrainedTopology"

	// owner: @Dasmat13
	// issue: https://github.com/kubernetes-sigs/kueue/issues/12775
	//
	// WorkloadValidationForPodSetMetadata enables validation of labels and annotations
	// in PodSet template metadata during Workload creation and update.
	WorkloadValidationForPodSetMetadata featuregate.Feature = "WorkloadValidationForPodSetMetadata"

	// owner: @Nilsachy
	// issue: https://github.com/kubernetes-sigs/kueue/issues/13662
	//
	// PrioritizePreemptorWorkloads enables prioritization of workloads waiting for preemption
	// to complete to prevent quota stealing and thrashing during desynchronized evictions.
	PrioritizePreemptorWorkloads featuregate.Feature = "PrioritizePreemptorWorkloads"

	// owner: @pajakd
	//
	// Enable PodSet slicing alongside PodSet grouping in TAS.
	TASGroupedPodSetSlicing featuregate.Feature = "TASGroupedPodSetSlicing"

	// owner: @ivnovakov
	//
	// pr: https://github.com/kubernetes-sigs/kueue/pull/13279#discussion_r3655384989
	// Keeps spec.leaderWorkerTemplate.size immutable while a LeaderWorkerSet is managed by
	// Kueue. Workload updates never recompute PodSets, so growing size would ungate extra
	// pods per group without accounting for quota. Recreate the LeaderWorkerSet to change
	// the size, or disable this gate to accept the previous behavior.
	LWSImmutableGroupSize featuregate.Feature = "LWSImmutableGroupSize"

	// owner: @varunsyal
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/582-preempt-based-on-flavor-order
	//
	// Keeps the flavor scan progress recorded in FlavorScanState.TriedFlavors usable in the next
	// scheduling cycle. Without this the progress is discarded whenever the ClusterQueue's
	// AllocatableResourceGeneration advances, which happens on every admission or eviction
	// in the Cohort, and whenever a Workload is skipped because another Workload processed
	// earlier in the cycle took the capacity or the preemption targets it had been assigned.
	// Under sustained load either can happen every cycle, leaving the scan to restart from
	// the first flavor indefinitely.
	FlavorFungibilityPreserveScanProgress featuregate.Feature = "FlavorFungibilityPreserveScanProgress"

	// owner: @iaalm
	//
	// pr: https://github.com/kubernetes-sigs/kueue/pull/10009
	// Tolerates a missing owner while walking the ownership chain of an object that is
	// already being deleted (GC teardown with mixed foreground/background deletion), so
	// Kueue webhooks do not block finalizer removal. Disable to restore the previous
	// behavior of failing the admission request when an owner cannot be found.
	//
	// Note: the tolerance cannot apply at creation time — the API server never creates
	// an object with a deletionTimestamp itself (one could technically be injected by a
	// mutating webhook, which is deliberately not covered) — so the strict missing-owner
	// handling on CREATE (which
	// protects against acting on a stale informer view of a just-created owner) is
	// unchanged. The earliest the tolerance can apply is an update after deletion has
	// begun, and suspend defaulting only ever adds suspend, so no path exists to
	// unsuspend an object or bypass quota via create-then-delete.
	SkipAncestorCheckForDeletedWorkloads featuregate.Feature = "SkipAncestorCheckForDeletedWorkloads"

	// owner: @kevin85421
	// kep: https://github.com/kubernetes-sigs/kueue/pull/16370
	//
	// Leaves managed child job suspension to the ancestor's controller.
	// When disabled, child jobs are suspended based on the ancestor Workload's state.
	SkipChildJobSuspension featuregate.Feature = "SkipChildJobSuspension"

	// owner: @kevin85421
	//
	// Enables MultiKueue to forward manager-side spec changes (currently a RayService
	// serveConfigV2 edit) onto the worker copy after admission, and to watch the manager
	// job so such a change is forwarded promptly instead of on the next periodic requeue.
	MultiKueueRemoteSpecSync featuregate.Feature = "MultiKueueRemoteSpecSync"

	// owner: @pajakd
	// issue: https://github.com/kubernetes-sigs/kueue/issues/13320
	//
	// Enable recomputing preemption targets if they overlap with another workload's targets
	// within the same scheduling cycle. This recomputation is done assuming that the earlier
	// preemptions issued in this cycle are already completed. If the outcome of the new assuignment
	// is Preempt, we issue preemptions for the new set of targets. If the outcome is Fit,
	// it means that the preemptions issued by other workloads in this cycle are sufficient also
	// for the considered workload to get it. We don't immediately admit this workload as we have
	// to wait for these preemptions to complete.
	RecomputeAssignmentUponPreemptionTargetsOverlap featuregate.Feature = "RecomputeAssignmentUponPreemptionTargetsOverlap"

	// owner: @vladikkuzn
	//
	// issue: https://github.com/kubernetes-sigs/kueue/pull/13014
	// Refuse to adopt an existing Workload by pod-group name when it was not created
	// by the pod-group framework (missing is-group-workload annotation).
	PodIntegrationValidateGroupOwner featuregate.Feature = "PodIntegrationValidateGroupOwner"

	// owner: @vladikkuzn
	//
	// pr: https://github.com/kubernetes-sigs/kueue/pull/13382
	// Before ungating a pod-group Pod, verify that it fits the PodSet named by its
	// kueue.x-k8s.io/role-hash annotation. The annotation is treated as an untrusted
	// PodSet name, not a credential. A Pod requesting more than that PodSet reserves
	// is kept gated with a Warning event; it does not fail the Workload or disturb
	// already-running peers, but the group cannot become PodsReady until the Pod is
	// replaced by one that fits (with waitForPodsReady the Workload is evicted and
	// requeued). When disabled, Pods are ungated without this check, which
	// allows a forged role hash to run an oversized Pod under a cheaper role's
	// reservation.
	PodIntegrationVerifyRoleRequests featuregate.Feature = "PodIntegrationVerifyRoleRequests"

	// owner: @ivnovakov
	//
	// Validates an update in the RayCluster, RayJob, RayService and SparkApplication
	// webhooks when the object carried a queue-name label before the update, so removing
	// that label cannot leave a job running unmanaged. Jobs that Kueue manages neither
	// before nor after the update are never validated. When disabled, those webhooks only
	// validate an update if manageJobsWithoutQueueName is set or the new object carries a
	// queue-name label.
	ValidateRayAndSparkJobUpdates featuregate.Feature = "ValidateRayAndSparkJobUpdates"

	// owner: @lightZebra
	//
	// pr: https://github.com/kubernetes-sigs/kueue/pull/14128
	// Runs the first strategy again for fair preemption algorithm if DRS was decreased
	// during processing. This allows to preempt more workloads if first run missed some
	// candidates because of previously high DRS, preemptions are still fair.
	FairSharingReevaluatePreemptionCandidates featuregate.Feature = "FairSharingReevaluatePreemptionCandidates"

	// owner: @j-skiba
	//
	// Enables Dynamic Quota Orchestration and respecting Effective Quota in ClusterQueue/Cohort status.
	DynamicQuotaOrchestration featuregate.Feature = "DynamicQuotaOrchestration"

	// owner: @sumukha-radhakrishna
	// issue: https://github.com/kubernetes-sigs/kueue/issues/10270
	//
	// Enables the built-in local-capacity CapacityProvider controller, which publishes node capacity
	// per ResourceFlavor for Dynamic Quota Orchestration. Requires DynamicQuotaOrchestration.
	DQOLocalCapacityProvider featuregate.Feature = "DQOLocalCapacityProvider"

	// owner: @alien1403
	// issue: https://github.com/kubernetes-sigs/kueue/issues/14973
	//
	// Reuse clientConnection (QPS and Burst) for MultiKueue worker clusters instead of creating a new client for each request.
	MultiKueueReuseClientConnectionConfigForWorkers featuregate.Feature = "MultiKueueReuseClientConnectionConfigForWorkers"

	// owner: @reruno
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/13746-tas-topology-spreading
	//
	// Enable cross-Workload topology spreading, limiting how many Workloads
	// matching a label selector may be placed in a single topology domain.
	TASTopologySpreading featuregate.Feature = "TASTopologySpreading"

	// owner: @rjgoyln
	// issue: https://github.com/kubernetes-sigs/kueue/issues/15613
	//
	// Label the Workload of a Pod that Kueue manages through a Deployment with the
	// Deployment UID rather than the Pod UID, so that all Workloads of one Deployment
	// share a job-uid value. The Pod UID is kept when the gate is disabled, and for Pods
	// that Kueue does not manage through a Deployment.
	DeploymentJobUIDLabel featuregate.Feature = "DeploymentJobUIDLabel"

	// owner: @nilsachy
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/13396-configurable-preemptions
	//
	// Enables configurable preemptions, letting administrators declare preemption
	// triggers and candidate selectors in a cluster-scoped PreemptionConfig that a
	// ClusterQueue references. The classical and fair sharing preemption logic is
	// unchanged; new candidates following configurable preemption configs only applies to a ClusterQueue that
	// references a PreemptionConfig.
	ConfigurablePreemptions featuregate.Feature = "ConfigurablePreemptions"

	// owner: @henry3260
	// pr: https://github.com/kubernetes-sigs/kueue/pull/15734
	//
	// Counts a Succeeded pod as ready when the pod integration evaluates PodsReady.
	// The kubelet sets PodReady to False once a pod completes, so when disabled a pod
	// group reports PodsReady=False as soon as any member finishes, which can evict a
	// healthy group once waitForPodsReady.recoveryTimeout elapses.
	PodIntegrationCountSucceededPodsAsReady featuregate.Feature = "PodIntegrationCountSucceededPodsAsReady"

	// owner: @MaysaMacedo
	//
	// Enables setting a per-workload WaitForPodsReady timeout and recovery timeout via the
	// kueue.x-k8s.io/wait-for-pods-ready annotation, overriding the cluster-wide
	// WaitForPodsReady.Timeout and WaitForPodsReady.RecoveryTimeout for that workload.
	WorkloadLevelWaitForPodsReady featuregate.Feature = "WorkloadLevelWaitForPodsReady"

	// owner: @pajakd
	//
	// Allow a PodSet slice size that does not evenly divide the PodSet count.
	// The trailing pods form one partial slice, which is placed in a single
	// topology domain just like a full slice. Without this gate the trailing
	// pods are dropped from the assignment.
	TASPartialSlices featuregate.Feature = "TASPartialSlices"

	// owner: @alien1403
	//
	// Enable the usage of the ScheduleWorkload() method from
	// https://github.com/kubernetes-sigs/scheduler-library to plan Pod placement.
	SchedulerLibraryDeepIntegration featuregate.Feature = "SchedulerLibraryDeepIntegration"

	// owner: @olekzabl
	//
	// Increases max parallelism for batch operations within a single reconcile thread from 8 to 32.
	HighMaxParallelismWithinReconcile featuregate.Feature = "HighMaxParallelismWithinReconcile"

	// owner: @spencer-p
	//
	// Enables strict comparison in ComparePodSets for Ray TopologyRequest
	// index and subgroup fields. When disabled (the default), relaxed
	// comparison is used to prevent eviction of existing workloads created
	// before rank-based ordering was added.
	KubeRayEvictOnInconsistentTopologyRequest featuregate.Feature = "KubeRayEvictOnInconsistentTopologyRequest"

	// owner: @JanKaczmarski
	// issue: https://github.com/kubernetes-sigs/kueue/issues/14543
	//
	// Verifies fair sharing preemption targets after fillBackWorkloads
	// to prevent preemption loops caused by temporary share deflation.
	FairSharingVerifyFinalTargets featuregate.Feature = "FairSharingVerifyFinalTargets"

	// owner: @tenzen-y
	// issue: https://github.com/kubernetes-sigs/kueue/issues/18154
	//
	// Finishes the Workload of a Pod group with reason Failed when the group finishes
	// because a Pod has the kueue.x-k8s.io/retriable-in-group: "false" annotation and
	// not all Pods of the group succeeded. When disabled, such a Workload finishes with
	// reason Succeeded, as before https://github.com/kubernetes-sigs/kueue/pull/16156.
	DeclareWorkloadFailureOnUnretriablePodGroups featuregate.Feature = "DeclareWorkloadFailureOnUnretriablePodGroups"

	// owner: @rjgoyln
	// pr: https://github.com/kubernetes-sigs/kueue/pull/15867
	//
	// Reject a Pod whose kueue.x-k8s.io/pod-group-pod-index-label annotation names a
	// label that does not hold the Pod's index within its group, rather than admitting
	// the group without rank-based ordering. Disable where a controller creating Pods
	// cannot guarantee the index label on every Pod, replacements included.
	TASRejectInvalidPodIndexLabel featuregate.Feature = "TASRejectInvalidPodIndexLabel"

	// owner: @Dasmat13
	// issue: https://github.com/kubernetes-sigs/kueue/issues/17936
	//
	// Disables the fallback mechanism in the StatefulSet controller and webhook that looked up
	// workloads using the legacy name without the owner UID. When enabled (the default), StatefulSet
	// workloads are only looked up by UID-based names. When disabled, the controller falls back to checking
	// for legacy-named workloads.
	DisableStatefulSetWorkloadNameFallback featuregate.Feature = "DisableStatefulSetWorkloadNameFallback"

	// owner: @JanKaczmarski
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/17401-dqo-multikueue-provider
	//
	// Enables the MultiKueue CapacityProvider, which sums the quotas of the related
	// worker ClusterQueues of a manager ClusterQueue and reports them in
	// CapacityProvider.status for Dynamic Quota Orchestration.
	DQOMultiKueueCapacityProvider featuregate.Feature = "DQOMultiKueueCapacityProvider"

	// owner: @mbobrovskyi
	// issue: https://github.com/kubernetes-sigs/kueue/issues/15570
	//
	// Allows adding tolerations to pod templates:
	// - to the PodSets of a Workload that holds a quota reservation, because the
	//   admission stays valid: the pods tolerate at least the taints that they
	//   tolerated when the Workload was admitted;
	// - to the pod templates of a LeaderWorkerSet managed by Kueue. Kueue copies
	//   them to the Workloads of the LeaderWorkerSet and, in MultiKueue, to the
	//   remote Workloads and LeaderWorkerSet.
	AllowAddingPodTemplateTolerations featuregate.Feature = "AllowAddingPodTemplateTolerations"

	// owner: @HristoMohamed
	// pr: https://github.com/kubernetes-sigs/kueue/pull/18516
	//
	// Break ties between equal-capacity TAS topology domains by comparing
	// ancestor free capacity bottom-up (ascending) before falling back to
	// alphabetical domain names, so smaller or partially-occupied parent
	// domains are packed before splitting larger intact ancestor blocks.
	TASAncestorCapacityTieBreak featuregate.Feature = "TASAncestorCapacityTieBreak"

	// owner: @k-ngs
	// issue: https://github.com/kubernetes-sigs/kueue/issues/11863
	//
	// MultiKueueJobSuspendedWorkaroundDisabled disables the workaround that patches
	// JobSuspended=True on the local Job for compatibility with Kubernetes 1.36.0 and 1.36.1.
	// Enable this gate when running on Kubernetes 1.36.2+ where the underlying issue
	// (kubernetes/kubernetes#139281) is fixed.
	MultiKueueJobSuspendedWorkaroundDisabled featuregate.Feature = "MultiKueueJobSuspendedWorkaroundDisabled"

	// owner: @henry3260
	// pr: https://github.com/kubernetes-sigs/kueue/pull/18250#discussion_r4512379423
	//
	// Rejects spec.groupIdentity Hash on a LeaderWorkerSet that is created under
	// Kueue management, or that an update brings under Kueue management. It also
	// warns on updates of an already managed Hash LeaderWorkerSet, and skips the
	// default LocalQueue on updates of a Hash LeaderWorkerSet without a queue name.
	// Kueue does not support Hash: the leader Pods run without admission, while the
	// worker Pods stay gated. Disable this gate to accept that the leader Pods run
	// without admission.
	LeaderWorkerSetRejectGroupIdentityHash featuregate.Feature = "LeaderWorkerSetRejectGroupIdentityHash"

	// owner: @thc1006
	// pr: https://github.com/kubernetes-sigs/kueue/pull/16459#discussion_r4564454144
	//
	// Makes the WorkloadPriorityClass controller watch Workloads and requeue the
	// class of a Workload whose priority differs from the class value, which also
	// sets back a priority changed directly on the Workload. Disable this gate to
	// keep such a priority until the class is reconciled again.
	WorkloadPriorityClassWatchesWorkloads featuregate.Feature = "WorkloadPriorityClassWatchesWorkloads"

	// owner: @7xuanlu
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/2941-DRA
	// issue: https://github.com/kubernetes-sigs/kueue/issues/18171
	//
	// Enable resources.excludeDeviceClassNames in the Kueue Configuration. Kueue does not
	// charge DRA requests for the listed DeviceClasses, or reject them for their
	// allocation mode or a missing mapping. A firstAvailable request that mixes listed
	// and unlisted DeviceClasses is still rejected.
	KueueDRAExcludeDeviceClasses featuregate.Feature = "KueueDRAExcludeDeviceClasses"

	// owner: @mbobrovskyi
	// issue: https://github.com/kubernetes-sigs/kueue/issues/15570
	//
	// Allows adding, removing and changing the containers and the init containers
	// in the pod templates of a job managed by Kueue, when the effective resource
	// requests of the pods stay the same and no host port is added. The quota of
	// the Workloads stays valid, so Kueue does not change them.
	//
	// Supported integrations:
	// - LeaderWorkerSet: in MultiKueue, when MultiKueueRemoteSpecSync is enabled,
	//   Kueue also copies the containers, the init containers and the rolling
	//   update partition to the remote LeaderWorkerSet.
	AllowMutatingContainersWhenEffectiveRequestsDontChange featuregate.Feature = "AllowMutatingContainersWhenEffectiveRequestsDontChange"

	// owner: @vivekk16
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/11952-disaggregatedset-integration
	//
	// Enables the LeaderWorkerSet's DisaggregatedSet integration.
	DisaggregatedSetIntegration featuregate.Feature = "DisaggregatedSetIntegration"

	// owner: @nsega
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/16471-copy-annotations-into-workload
	//
	// Enable integrations.annotationKeysToCopy in the Kueue Configuration. Kueue copies
	// the listed annotations from a job into its Workload, and keeps annotation keys in
	// the kueue.x-k8s.io domain out of the keys to copy. Disable this gate to ignore the
	// field and build the keys to copy as Kueue did before this feature.
	AnnotationKeysToCopy featuregate.Feature = "AnnotationKeysToCopy"

	// owner: @zhengchenyu
	// issue: https://github.com/kubernetes-sigs/kueue/issues/975
	//
	// PartialPreemption enables preempting only a subset of an elastic workload's PodSet
	// (scaling it down towards its minCount) instead of evicting the whole workload, when the
	// workload tolerates downscaling.
	PartialPreemption featuregate.Feature = "PartialPreemption"

	// owner: @jigisha620
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/5133-capacity-buffer-support
	//
	// Enables the CapacityBuffer admission check controller, which ensures there
	// is enough capacity in the cluster before admitting a workload by using
	// autoscaler CapacityBuffers.
	CapacityBufferACC featuregate.Feature = "CapacityBufferACC"

	// owner: @danylott
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/16925-preemption-limits
	//
	// Enables PreemptionLimits for configurable preemptions, rate-limiting the
	// preemptions they issue. Requires the ConfigurablePreemptions feature gate.
	ConfigurablePreemptionLimits featuregate.Feature = "ConfigurablePreemptionLimits"

	// owner: @henry3260
	// issue: https://github.com/kubernetes-sigs/kueue/issues/17899
	//
	// Rejects Workloads with more than one podSetUpdates entry for the same PodSet in one admission check.
	WorkloadValidateUniquePodSetUpdates featuregate.Feature = "WorkloadValidateUniquePodSetUpdates"

	// owner: @anguszzzz
	// issue: https://github.com/kubernetes-sigs/kueue/issues/19007
	//
	// Falls back to preempting workloads of the preemptor's own ClusterQueue, as
	// withinClusterQueue allows, when fair sharing picks the targets that make
	// room but the final verification of FairSharingVerifyFinalTargets rejects
	// them. The fallback runs the same search over those workloads only.
	FairSharingPreemptWithinClusterQueueFallback featuregate.Feature = "FairSharingPreemptWithinClusterQueueFallback"

	// owner: @tenzen-y
	// kep: https://github.com/kubernetes-sigs/kueue/tree/main/keps/16450-configurable-inadmissible-workload-requeuer
	//
	// Enables inadmissibleWorkloadRequeuer.batchPeriod in the Kueue Configuration.
	ConfigurableInadmissibleWorkloadRequeuer featuregate.Feature = "ConfigurableInadmissibleWorkloadRequeuer"

	// owner: @nikhil3495
	// pr: https://github.com/kubernetes-sigs/kueue/pull/18863
	//
	// Rejects a kueue.x-k8s.io/pod-group-total-count annotation above the int32
	// maximum, which would otherwise wrap around in the Workload PodSet count.
	// The Pod webhook rejects such a Pod on create and on update, and the Pod
	// controller does not build a Workload for it. Disable this gate to update
	// existing Pods that carry such a count.
	PodGroupValidateTotalCountAnnotation featuregate.Feature = "PodGroupValidateTotalCountAnnotation"

	// owner: @unaimeds
	// issue: https://github.com/kubernetes-sigs/kueue/issues/19041
	//
	// Rejects an update to the pod template of a job managed by Kueue when the
	// update changes the quota that Kueue computes for the pods, which would
	// make the quota of the Workload stale. Besides changes to the requests,
	// Kueue rejects changes to a container or pod-level limit without a matching
	// request, or turning an init container into a sidecar, when they change
	// this quota.
	// When disabled, the webhooks validate the pod template as before.
	//
	// Supported integrations:
	// - StatefulSet
	// - LeaderWorkerSet
	// - DisaggregatedSet
	ValidateEffectiveRequestsOnPodTemplateUpdate featuregate.Feature = "ValidateEffectiveRequestsOnPodTemplateUpdate"

	// owner: @thc1006
	// issue: https://github.com/kubernetes-sigs/kueue/issues/13779
	//
	// Makes each job controller watch WorkloadPriorityClasses and, when a class is
	// created, reconcile the objects whose kueue.x-k8s.io/priority-class label
	// names it. Disable this gate to leave such objects to the reconcile retry,
	// which can take up to about 17 minutes.
	JobsWatchWorkloadPriorityClasses featuregate.Feature = "JobsWatchWorkloadPriorityClasses"

	// owner: @nataliekung
	// issue: https://github.com/kubernetes-sigs/kueue/issues/16985
	//
	// Keeps the quota of a finished RayJob with shutdownAfterJobFinishes and
	// ttlSecondsAfterFinished reserved until KubeRay deletes its RayCluster.
	RayJobRetainQuotaUntilClusterShutdown featuregate.Feature = "RayJobRetainQuotaUntilClusterShutdown"

	// owner: @bolubo
	// issue: https://github.com/kubernetes-sigs/kueue/issues/15702
	//
	// Mirrors the pod-level resource defaulting order of the API server version
	// Kueue runs against: servers 1.37 and newer default the pod-level requests
	// after admission, so the container LimitRange defaults are part of the
	// aggregates they read; older servers default them before admission and only
	// see what the user wrote. Disable it on a 1.37+ cluster that runs the API
	// server with PodLevelResourcesFixDefaulting off, which Kueue cannot detect.
	// Remove it together with the server version detection (the
	// podLevelDefaultingAfterAdmissionMinor constant) once the old order is gone.
	PodLevelResourceFixDefaultingForNewServer featuregate.Feature = "PodLevelResourceFixDefaultingForNewServer"
)

func init() {
	utilruntime.Must(utilfeature.DefaultMutableFeatureGate.AddVersioned(defaultVersionedFeatureGates))
	utilruntime.Must(utilfeature.DefaultMutableFeatureGate.AddDependencies(defaultFeatureGateDependencies))
}

// defaultFeatureGateDependencies defines feature gate dependencies.
//
// TAS sub-features that graduate to GA (e.g., TASProfileMixed,
// TASHandleOverlappingFlavors) are omitted here because a locked GA gate cannot
// depend on TopologyAwareScheduling while it remains in Beta as an on/off
// switch. Those features remain inactive when TopologyAwareScheduling is disabled.
//
// TASNodeReplacementDeferFailFastWhenUsefulInflightEvictions intentionally has
// no dependencies. It is on by default in 0.21, but its path is only reachable
// through the existing fail-fast gate. Adding prerequisites here would make
// older configs fail validation merely because they disabled TAS or failed-node
// replacement.
var defaultFeatureGateDependencies = map[featuregate.Feature][]featuregate.Feature{
	TASResidualPodAccounting:                            {TopologyAwareScheduling},
	DQOLocalCapacityProvider:                            {DynamicQuotaOrchestration},
	TASFailedNodeReplacement:                            {TopologyAwareScheduling},
	TASFailedNodeReplacementFailFast:                    {TopologyAwareScheduling, TASFailedNodeReplacement},
	TASReplaceNodeOnPodTermination:                      {TopologyAwareScheduling, TASFailedNodeReplacement},
	TASReplaceMultipleFailedNodes:                       {TopologyAwareScheduling, TASFailedNodeReplacement},
	TASBalancedPlacement:                                {TopologyAwareScheduling},
	TASReplaceNodeOnNodeTaints:                          {TopologyAwareScheduling},
	TASMultiLayerTopology:                               {TopologyAwareScheduling},
	TASRespectNodeAffinityPreferred:                     {TopologyAwareScheduling},
	TASGroupedPodSetSlicing:                             {TopologyAwareScheduling},
	TASRejectFalseUnconstrainedTopology:                 {TopologyAwareScheduling},
	UnadmittedWorkloadsExplicitStatus:                   {UnadmittedWorkloadsObservability},
	TASNodeFeasibilityForAllLevels:                      {TopologyAwareScheduling},
	TASLeaderPodSetFeasibility:                          {TopologyAwareScheduling},
	TASRecomputeAssignmentWithinSchedulingCycle:         {TopologyAwareScheduling},
	ElasticJobsViaWorkloadSlicesWithTAS:                 {ElasticJobsViaWorkloadSlices, TopologyAwareScheduling},
	ElasticJobsViaWorkloadSlicesFlavorChangeFromZero:    {ElasticJobsViaWorkloadSlices},
	MultiKueueRayInTreeAutoscaling:                      {MultiKueue, ElasticJobsViaWorkloadSlices},
	KueueDRAIntegrationExtendedResource:                 {KueueDRAIntegration},
	KueueDRAIntegrationPartitionableDevices:             {KueueDRAIntegration},
	KueueDRAIntegrationConsumableCapacity:               {KueueDRAIntegration},
	KueueDRAIntegrationPrioritizedList:                  {KueueDRAIntegration},
	FlavorFungibilityPreserveScanProgress:               {FlavorFungibility},
	SchedulingEquivalenceHashingIgnorePodSetName:        {SchedulingEquivalenceHashing},
	MultiKueueReuseClientConnectionConfigForWorkers:     {MultiKueue},
	TASTopologySpreading:                                {TopologyAwareScheduling},
	AdmissionFairSharingAnchorAtQuotaReservation:        {AdmissionFairSharing},
	KueueDRADeviceFeasibility:                           {KueueDRAIntegration, TopologyAwareScheduling, TASNodeFeasibilityForAllLevels},
	KueueDRAIntegrationDeviceTaints:                     {KueueDRADeviceFeasibility},
	TASPartialSlices:                                    {TopologyAwareScheduling},
	ElasticJobsViaWorkloadSlicesForProvisioningRequests: {ElasticJobsViaWorkloadSlices},
	ElasticJobsViaWorkloadSlicesForSparkApplication:     {ElasticJobsViaWorkloadSlices, SparkApplicationIntegration},
	SchedulerLibraryIntegration:                         {TopologyAwareScheduling},
	SchedulerLibraryDeepIntegration:                     {SchedulerLibraryIntegration},
	DQOMultiKueueCapacityProvider:                       {DynamicQuotaOrchestration, MultiKueue},
	KueueDRAExcludeDeviceClasses:                        {KueueDRAIntegration},
	ConfigurablePreemptionLimits:                        {ConfigurablePreemptions},
	FairSharingPreemptWithinClusterQueueFallback:        {FairSharingVerifyFinalTargets},
}

// defaultVersionedFeatureGates consists of all known Kueue-specific feature keys.
// To add a new feature, define a key for it above and add it here. The features will be
// available throughout Kueue binaries.
//
// Entries are separated from each other with blank lines to avoid sweeping gofmt changes
// when adding or removing one entry.
var defaultVersionedFeatureGates = map[featuregate.Feature]featuregate.VersionedSpecs{
	PartialAdmission: {
		{Version: version.MustParse("0.4"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.5"), Default: true, PreRelease: featuregate.Beta},
	},
	ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},
	FlavorFungibility: {
		{Version: version.MustParse("0.5"), Default: true, PreRelease: featuregate.Beta},
	},
	VisibilityOnDemand: {
		{Version: version.MustParse("0.6"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.9"), Default: true, PreRelease: featuregate.Beta},
	},
	DisableWaitForPodsReady: {
		{Version: version.MustParse("0.19"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.21"), Default: false, PreRelease: featuregate.Deprecated}, // remove in 0.23
	},
	WaitForPodsReadyUnscheduledTimeout: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},
	PrioritySortingWithinCohort: {
		{Version: version.MustParse("0.6"), Default: true, PreRelease: featuregate.Beta},
	},
	FairSharingPreemptWithinNominal: {
		{Version: version.MustParse("0.17"), Default: true, PreRelease: featuregate.Beta},
	},
	FairSharingPrioritizeNonBorrowing: {
		{Version: version.MustParse("0.17"), Default: true, PreRelease: featuregate.Beta},
	},
	FairSharingRefill: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},
	MultiKueue: {
		{Version: version.MustParse("0.6"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.9"), Default: true, PreRelease: featuregate.Beta},
	},
	MultiKueueBatchJobClearingTTLSecondsAfterFinishedOnWorkerCluster: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},
	MultiKueueRayInTreeAutoscaling: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},
	TopologyAwareScheduling: {
		{Version: version.MustParse("0.9"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.14"), Default: true, PreRelease: featuregate.Beta},
	},
	LocalQueueMetrics: {
		{Version: version.MustParse("0.10"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.17"), Default: true, PreRelease: featuregate.Beta},
	},
	TASProfileMixed: {
		{Version: version.MustParse("0.10"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.15"), Default: true, PreRelease: featuregate.Beta},                    // GA in 0.21
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.GA, LockToDefault: true}, // remove in 0.23
	},
	AdmissionFairSharing: {
		{Version: version.MustParse("0.12"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.15"), Default: true, PreRelease: featuregate.Beta},
	},
	AdmissionFairSharingAnchorAtQuotaReservation: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},
	TASFailedNodeReplacement: {
		{Version: version.MustParse("0.12"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.14"), Default: true, PreRelease: featuregate.Beta},
	},
	ElasticJobsViaWorkloadSlices: {
		{Version: version.MustParse("0.13"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.18"), Default: true, PreRelease: featuregate.Beta},
	},
	ElasticJobsViaWorkloadSlicesForProvisioningRequests: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},
	ElasticJobsViaWorkloadSlicesWithTAS: {
		{Version: version.MustParse("0.17"), Default: false, PreRelease: featuregate.Alpha},
	},
	ElasticJobsViaWorkloadSlicesFlavorChangeFromZero: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},
	ElasticJobsViaWorkloadSlicesForSparkApplication: {
		{Version: version.MustParse("0.21"), Default: false, PreRelease: featuregate.Alpha},
	},
	TASFailedNodeReplacementFailFast: {
		{Version: version.MustParse("0.13"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.14"), Default: true, PreRelease: featuregate.Beta},
	},
	TASNodeReplacementDeferFailFastWhenUsefulInflightEvictions: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},
	TASReplaceNodeOnPodTermination: {
		{Version: version.MustParse("0.13"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.14"), Default: true, PreRelease: featuregate.Beta},
	},
	TASKeepNodeWithSucceededPods: {
		{Version: version.MustParse("0.22"), Default: true, PreRelease: featuregate.Beta},
	},
	TASReplaceMultipleFailedNodes: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},
	SkipReassignmentForPodOwnedWorkloads: {
		{Version: version.MustParse("0.19"), Default: true, PreRelease: featuregate.Beta},
	},
	TASBalancedPlacement: {
		{Version: version.MustParse("0.15"), Default: false, PreRelease: featuregate.Alpha},
	},
	TASAssignmentsEncodingByHostnamePrefix: {
		{Version: version.MustParse("0.19"), Default: true, PreRelease: featuregate.Beta},
	},
	KueueDRAIntegration: {
		{Version: version.MustParse("0.18"), Default: true, PreRelease: featuregate.Beta},
	},
	KueueDRAIntegrationExtendedResource: {
		{Version: version.MustParse("0.18"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.19"), Default: true, PreRelease: featuregate.Beta},
	},
	ReservedResourceNameValidation: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	KueueDRARejectWorkloadsWhenDRADisabled: {
		{Version: version.MustParse("0.18"), Default: true, PreRelease: featuregate.Beta},
	},

	KueueDRAIntegrationPartitionableDevices: {
		{Version: version.MustParse("0.18"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.19"), Default: true, PreRelease: featuregate.Beta},
	},

	KueueDRAIntegrationConsumableCapacity: {
		{Version: version.MustParse("0.19"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	KueueDRAIntegrationPrioritizedList: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	MultiKueueAdaptersForCustomJobs: {
		{Version: version.MustParse("0.14"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.15"), Default: true, PreRelease: featuregate.Beta},
	},
	WorkloadRequestUseMergePatch: {
		{Version: version.MustParse("0.14"), Default: false, PreRelease: featuregate.Alpha},
	},
	MultiKueueKubeConfigPathValidation: {
		{Version: version.MustParse("0.19"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},
	ReclaimablePods: {
		{Version: version.MustParse("0.15"), Default: true, PreRelease: featuregate.Beta},
	},
	MultiKueueClusterProfile: {
		{Version: version.MustParse("0.15"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},
	FailureRecoveryPolicy: {
		{Version: version.MustParse("0.15"), Default: false, PreRelease: featuregate.Alpha},
	},
	TLSOptions: {
		{Version: version.MustParse("0.16"), Default: true, PreRelease: featuregate.Beta},                    // GA in 0.20
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.GA, LockToDefault: true}, // remove in 0.22
	},
	RemoveFinalizersWithStrictPatch: {
		{Version: version.MustParse("0.17"), Default: true, PreRelease: featuregate.Beta},                    // GA in 0.21
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.GA, LockToDefault: true}, // remove in 0.23
	},
	TASReplaceNodeOnNodeTaints: {
		{Version: version.MustParse("0.17"), Default: true, PreRelease: featuregate.Beta},
	},
	AssignQueueLabelsForPods: {
		{Version: version.MustParse("0.17"), Default: true, PreRelease: featuregate.Beta},                    // GA in 0.21
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.GA, LockToDefault: true}, // remove in 0.23
	},
	TASMultiLayerTopology: {
		{Version: version.MustParse("0.17"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.19"), Default: true, PreRelease: featuregate.Beta},
	},
	SchedulingEquivalenceHashing: {
		{Version: version.MustParse("0.17"), Default: false, PreRelease: featuregate.Beta},
		{Version: version.MustParse("0.18"), Default: true, PreRelease: featuregate.Beta},
	},
	SchedulingEquivalenceHashingIgnorePodSetName: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},
	PodGroupSchedulingShapeOrdering: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},
	MetricsAccessControl: {
		{Version: version.MustParse("0.21"), Default: false, PreRelease: featuregate.Alpha},
	},
	CustomMetricLabels: {
		{Version: version.MustParse("0.17"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},
	SparkApplicationIntegration: {
		{Version: version.MustParse("0.17"), Default: false, PreRelease: featuregate.Alpha},
	},
	MultiKueueOrchestratedPreemption: {
		{Version: version.MustParse("0.17"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},
	PriorityBoost: {
		{Version: version.MustParse("0.17"), Default: false, PreRelease: featuregate.Alpha},
	},
	AdmissionGatedBy: {
		{Version: version.MustParse("0.17"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.19"), Default: true, PreRelease: featuregate.Beta},
	},
	ShortWorkloadNames: {
		{Version: version.MustParse("0.17"), Default: false, PreRelease: featuregate.Alpha},
	},
	FastQuotaReleaseInPodIntegration: {
		{Version: version.MustParse("0.17"), Default: false, PreRelease: featuregate.Alpha},
	},
	FinalizeTerminatingPodGroups: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},
	RejectUpdatesToCQWithInvalidOnFlavors: {
		{Version: version.MustParse("0.18"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},
	FinishOrphanedWorkloads: {
		{Version: version.MustParse("0.18"), Default: true, PreRelease: featuregate.Beta},
	},
	MultiKueueIncrementalDispatcherConfig: {
		{Version: version.MustParse("0.19"), Default: true, PreRelease: featuregate.Beta},
	},
	MultiKueueIncrementalDispatcherRespectConfigOrder: {
		{Version: version.MustParse("0.19"), Default: true, PreRelease: featuregate.Beta},
	},
	ConcurrentAdmission: {
		{Version: version.MustParse("0.18"), Default: false, PreRelease: featuregate.Alpha},
	},
	QuotaCheckStrategy: {
		{Version: version.MustParse("0.18"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.19"), Default: true, PreRelease: featuregate.Beta},
	},
	MetricForWorkloadCreationLatency: {
		{Version: version.MustParse("0.18"), Default: true, PreRelease: featuregate.Beta},                    // GA in 0.21
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.GA, LockToDefault: true}, // remove in 0.22
	},
	TASRespectNodeAffinityPreferred: {
		{Version: version.MustParse("0.18"), Default: false, PreRelease: featuregate.Alpha},
	},
	WorkloadIdentifierAnnotations: {
		{Version: version.MustParse("0.18"), Default: true, PreRelease: featuregate.Beta},
	},
	WorkloadPriorityClassDefaulting: {
		{Version: version.MustParse("0.18"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},
	MetricsForCohorts: {
		{Version: version.MustParse("0.18"), Default: true, PreRelease: featuregate.Beta},
	},
	CleanupProvisioningRequestsOnEviction: {
		{Version: version.MustParse("0.19"), Default: true, PreRelease: featuregate.Beta},
	},
	TASHandleOverlappingFlavors: {
		{Version: version.MustParse("0.18"), Default: true, PreRelease: featuregate.Beta},                    // GA in 0.21
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.GA, LockToDefault: true}, // remove in 0.23
	},
	TASResidualPodAccounting: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},
	TASNodeFeasibilityForAllLevels: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},
	TASLeaderPodSetFeasibility: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},
	UnadmittedWorkloadsObservability: {
		{Version: version.MustParse("0.19"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	TASRecomputeAssignmentWithinSchedulingCycle: {
		{Version: version.MustParse("0.19"), Default: true, PreRelease: featuregate.Beta},
	},

	UnadmittedWorkloadsExplicitStatus: {
		{Version: version.MustParse("0.19"), Default: false, PreRelease: featuregate.Alpha},
	},

	RayClusterHeadPodReady: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	RayServiceValidateUpgradeStrategy: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	KubeRayServiceUsingTopLevelSuspend: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta}, // GA in 0.23
	},

	TASCacheNodeMatchResults: {
		{Version: version.MustParse("0.19"), Default: true, PreRelease: featuregate.Beta},
	},

	TASCachingRemainingResources: {
		{Version: version.MustParse("0.19"), Default: true, PreRelease: featuregate.Beta},
	},

	TASCacheTopologyTree: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	TASGroupedPodSetSlicing: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	SchedulerLibraryIntegration: {
		{Version: version.MustParse("0.19"), Default: false, PreRelease: featuregate.Alpha},
	},

	KueueDRADeviceFeasibility: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},

	KueueDRAIntegrationDeviceTaints: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},

	VectorizedResourceRequests: {
		{Version: version.MustParse("0.19"), Default: true, PreRelease: featuregate.Beta},
	},

	ClassicalPreemptionCandidateOrderCache: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	EnforceProvisioningPodTemplateContents: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	WorkloadValidateResourcesAreNonNegative: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	TASValidateWorkloadSliceSize: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},                    // GA in 0.21
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.GA, LockToDefault: true}, // remove in 0.22
	},

	TASRejectFalseUnconstrainedTopology: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},

	WorkloadValidationForPodSetMetadata: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	PrioritizePreemptorWorkloads: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},

	LWSImmutableGroupSize: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	FlavorFungibilityPreserveScanProgress: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	SkipAncestorCheckForDeletedWorkloads: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	SkipChildJobSuspension: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},

	MultiKueueRemoteSpecSync: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	RecomputeAssignmentUponPreemptionTargetsOverlap: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	PodIntegrationValidateGroupOwner: {
		{Version: version.MustParse("0.18"), Default: true, PreRelease: featuregate.Beta},
	},

	ValidateRayAndSparkJobUpdates: {
		{Version: version.MustParse("0.18"), Default: true, PreRelease: featuregate.Beta},                    // GA in 0.21
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.GA, LockToDefault: true}, // remove in 0.23
	},

	FairSharingReevaluatePreemptionCandidates: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	DynamicQuotaOrchestration: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},

	DQOLocalCapacityProvider: {
		{Version: version.MustParse("0.21"), Default: false, PreRelease: featuregate.Alpha},
	},

	MultiKueueReuseClientConnectionConfigForWorkers: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},
	TASTopologySpreading: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},

	DeploymentJobUIDLabel: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	ConfigurablePreemptions: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},

	PodIntegrationCountSucceededPodsAsReady: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},
	WorkloadLevelWaitForPodsReady: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},

	TASPartialSlices: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	WaitForPodsReadyMaxNotReady: {
		{Version: version.MustParse("0.20"), Default: false, PreRelease: featuregate.Alpha},
	},

	HighMaxParallelismWithinReconcile: {
		{Version: version.MustParse("0.20"), Default: true, PreRelease: featuregate.Beta},
	},

	SchedulerLibraryDeepIntegration: {
		{Version: version.MustParse("0.21"), Default: false, PreRelease: featuregate.Alpha},
	},

	KubeRayEvictOnInconsistentTopologyRequest: {
		{Version: version.MustParse("0.21"), Default: false, PreRelease: featuregate.Alpha}, // Beta in 0.22
	},

	FairSharingVerifyFinalTargets: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	PodIntegrationVerifyRoleRequests: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	DeclareWorkloadFailureOnUnretriablePodGroups: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	TASRejectInvalidPodIndexLabel: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	DisableStatefulSetWorkloadNameFallback: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta}, // GA in 0.22
	},

	DQOMultiKueueCapacityProvider: {
		{Version: version.MustParse("0.21"), Default: false, PreRelease: featuregate.Alpha},
	},

	AllowAddingPodTemplateTolerations: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	TASAncestorCapacityTieBreak: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	MultiKueueJobSuspendedWorkaroundDisabled: {
		{Version: version.MustParse("0.21"), Default: false, PreRelease: featuregate.Alpha},
	},

	LeaderWorkerSetRejectGroupIdentityHash: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	WorkloadPriorityClassWatchesWorkloads: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	KueueDRAExcludeDeviceClasses: {
		{Version: version.MustParse("0.21"), Default: false, PreRelease: featuregate.Alpha},
	},

	AllowMutatingContainersWhenEffectiveRequestsDontChange: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},
	DisaggregatedSetIntegration: {
		{Version: version.MustParse("0.21"), Default: false, PreRelease: featuregate.Alpha},
	},

	AnnotationKeysToCopy: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	PartialPreemption: {
		{Version: version.MustParse("0.21"), Default: false, PreRelease: featuregate.Alpha},
	},

	CapacityBufferACC: {
		{Version: version.MustParse("0.21"), Default: false, PreRelease: featuregate.Alpha},
	},

	ConfigurablePreemptionLimits: {
		{Version: version.MustParse("0.21"), Default: false, PreRelease: featuregate.Alpha},
	},

	WorkloadValidateUniquePodSetUpdates: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	FairSharingPreemptWithinClusterQueueFallback: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	ConfigurableInadmissibleWorkloadRequeuer: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	PodGroupValidateTotalCountAnnotation: {
		{Version: version.MustParse("0.21"), Default: true, PreRelease: featuregate.Beta},
	},

	ValidateEffectiveRequestsOnPodTemplateUpdate: {
		{Version: version.MustParse("0.22"), Default: true, PreRelease: featuregate.Beta},
	},

	JobsWatchWorkloadPriorityClasses: {
		{Version: version.MustParse("0.22"), Default: true, PreRelease: featuregate.Beta},
	},

	RayJobRetainQuotaUntilClusterShutdown: {
		{Version: version.MustParse("0.22"), Default: false, PreRelease: featuregate.Alpha},
	},

	PodLevelResourceFixDefaultingForNewServer: {
		{Version: version.MustParse("0.22"), Default: true, PreRelease: featuregate.Beta},
	},
}

var featureGatesPath = field.NewPath("featureGates")

// LoadAndValidateFeatureGates applies gates from either the CLI flag or configuration map to the process-wide registry.
// Tests should use LoadAndValidateFeatureGatesDuringTest.
func LoadAndValidateFeatureGates(featureGateCLI string, featureGateMap map[string]bool) field.ErrorList {
	var allErrs field.ErrorList
	if featureGateCLI != "" && featureGateMap != nil {
		allErrs = append(allErrs, field.Invalid(featureGatesPath, featureGateMap, "feature gates for CLI and configuration cannot both be specified"))
		return allErrs
	}

	if featureGateCLI != "" {
		if err := utilfeature.DefaultMutableFeatureGate.Set(featureGateCLI); err != nil {
			return field.ErrorList{field.Invalid(featureGatesPath, featureGateCLI, err.Error())}
		}
	} else {
		if err := utilfeature.DefaultMutableFeatureGate.SetFromMap(featureGateMap); err != nil {
			return field.ErrorList{field.Invalid(featureGatesPath, featureGateMap, err.Error())}
		}
	}

	return allErrs
}

func SetFeatureGateDuringTest(tb testing.TB, f featuregate.Feature, value bool) {
	tb.Helper()
	SetFeatureGatesDuringTest(tb, map[featuregate.Feature]bool{f: value})
}

// SetFeatureGatesDuringTest sets the given feature gates, with their dependencies,
// and restores them at test cleanup. Nil or empty overrides do nothing; tests that
// change the registry directly should call RestoreFeatureGatesAfterTest.
func SetFeatureGatesDuringTest(tb testing.TB, featureGates map[featuregate.Feature]bool) {
	tb.Helper()
	if len(featureGates) == 0 {
		return
	}
	overrides := make(map[featuregate.Feature]bool)
	var enableWithDependencies func(fg featuregate.Feature)
	enableWithDependencies = func(fg featuregate.Feature) {
		overrides[fg] = true
		for _, dep := range defaultFeatureGateDependencies[fg] {
			enableWithDependencies(dep)
		}
	}

	var disableWithDependents func(fg featuregate.Feature)
	disableWithDependents = func(fg featuregate.Feature) {
		overrides[fg] = false
		for dependent, parents := range defaultFeatureGateDependencies {
			for _, parent := range parents {
				if parent == fg {
					disableWithDependents(dependent)
				}
			}
		}
	}

	// Resolve dependencies before applying explicit caller choices.
	for fg, enable := range featureGates {
		if !enable {
			disableWithDependents(fg)
		}
	}
	for fg, enable := range featureGates {
		if enable {
			enableWithDependencies(fg)
		}
	}
	// Re-apply explicit caller choices so caller intent is never silently overwritten
	maps.Copy(overrides, featureGates)

	// Aggregate overrides can affect every unset alpha/beta feature, so they
	// require a complete snapshot.
	_, allAlpha := overrides["AllAlpha"]
	_, allBeta := overrides["AllBeta"]
	if allAlpha || allBeta {
		RestoreFeatureGatesAfterTest(tb)
	} else {
		restoreFeatureGatesOnCleanup(tb, slices.Collect(maps.Keys(overrides)))
	}
	stringValues := make(map[string]bool, len(overrides))
	for fg, enabled := range overrides {
		stringValues[string(fg)] = enabled
	}
	if err := utilfeature.DefaultMutableFeatureGate.SetFromMap(stringValues); err != nil {
		tb.Fatalf("Failed to set feature gates: %v", err)
	}
}

// RestoreFeatureGatesAfterTest snapshots all registered feature gates and restores them at test cleanup.
// Call it before the test changes the registry directly.
func RestoreFeatureGatesAfterTest(tb testing.TB) {
	tb.Helper()
	restoreFeatureGatesOnCleanup(tb, slices.Collect(maps.Keys(utilfeature.DefaultMutableFeatureGate.GetAll())))
}

// LoadAndValidateFeatureGatesDuringTest loads feature gates and restores them at test cleanup,
// including when loading returns errors. An unknown gate name stays in the registry and makes the restore fail.
func LoadAndValidateFeatureGatesDuringTest(tb testing.TB, featureGateCLI string, featureGateMap map[string]bool) field.ErrorList {
	tb.Helper()
	RestoreFeatureGatesAfterTest(tb)
	return LoadAndValidateFeatureGates(featureGateCLI, featureGateMap)
}

func restoreFeatureGatesOnCleanup(tb testing.TB, restoreGates []featuregate.Feature) {
	tb.Helper()
	if utilfeature.DefaultMutableFeatureGate.ExplicitlySet("AllAlpha") || utilfeature.DefaultMutableFeatureGate.ExplicitlySet("AllBeta") {
		// ResetFeatureValueToDefault also drops values inherited from aggregate
		// gates. Recompute those values after the per-feature cleanup below.
		tb.Cleanup(func() {
			if err := utilfeature.DefaultMutableFeatureGate.SetFromMap(nil); err != nil {
				tb.Errorf("error restoring inherited feature values: %v", err)
			}
		})
	}
	originalValues := make(map[string]bool, len(restoreGates))
	var originalUnset []featuregate.Feature
	for _, fg := range restoreGates {
		originalValues[string(fg)] = utilfeature.DefaultFeatureGate.Enabled(fg)
		if !utilfeature.DefaultMutableFeatureGate.ExplicitlySet(fg) {
			originalUnset = append(originalUnset, fg)
		}
	}
	// Register cleanup before applying the overrides, because even a failed
	// SetFromMap can change the raw registry values.
	tb.Cleanup(func() {
		if err := utilfeature.DefaultMutableFeatureGate.SetFromMap(originalValues); err != nil {
			tb.Errorf("error restoring features: %v", err)
		}
		for _, fg := range originalUnset {
			if err := utilfeature.DefaultMutableFeatureGate.ResetFeatureValueToDefault(fg); err != nil {
				tb.Errorf("error resetting feature %s: %v", fg, err)
			}
		}
	})
}

// Enabled is helper for `utilfeature.DefaultFeatureGate.Enabled()`
func Enabled(f featuregate.Feature) bool {
	return utilfeature.DefaultFeatureGate.Enabled(f)
}

// KueueFeatureGates returns the specs of Kueue's own feature gates, resolved at the
// running emulation version. Kueue shares the process-wide registry with the apiserver
// libraries it links against, so the registry also holds gates Kueue does not own;
// those are filtered out.
func KueueFeatureGates() map[featuregate.Feature]featuregate.FeatureSpec {
	gates := make(map[featuregate.Feature]featuregate.FeatureSpec, len(defaultVersionedFeatureGates))
	for f, spec := range utilfeature.DefaultMutableFeatureGate.GetAll() {
		if _, ok := defaultVersionedFeatureGates[f]; ok {
			gates[f] = spec
		}
	}
	return gates
}

func LogFeatureGates(log logr.Logger) {
	logV := log.V(1)
	if !logV.Enabled() {
		return
	}
	gates := KueueFeatureGates()
	features := make(map[featuregate.Feature]bool, len(gates))
	for f := range gates {
		features[f] = Enabled(f)
	}
	logV.Info("Loaded feature gates", "featureGates", features)
}
