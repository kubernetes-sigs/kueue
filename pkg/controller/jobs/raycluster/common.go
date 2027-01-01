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

package raycluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	rayctrlcommon "github.com/ray-project/kuberay/ray-operator/controllers/ray/common"
	rayutils "github.com/ray-project/kuberay/ray-operator/controllers/ray/utils"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobframeworktas "sigs.k8s.io/kueue/pkg/controller/jobframework/tas"
	"sigs.k8s.io/kueue/pkg/controller/jobs/ray"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	"sigs.k8s.io/kueue/pkg/util/equality"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utilpodset "sigs.k8s.io/kueue/pkg/util/podset"
	utilresource "sigs.k8s.io/kueue/pkg/util/resource"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const (
	// RayClusterPodsetReplicaSizesAnnotation is set on the job when autoscaling causes
	// PodSet replica sizes to differ from the original spec. The value is a JSON
	// array compatible with []kueue.PodSet, containing only the changed PodSets.
	// This annotation is alpha-level enabled by the ElasticJobsViaWorkloadSlices.
	RayClusterPodsetReplicaSizesAnnotation = "kueue.x-k8s.io/raycluster-podset-replica-sizes"
	// RayClusterGenerationAnnotation is set on the job when autoscaling causes
	// PodSet replica sizes to differ from the original spec. The value is the generation of
	// the RayCluster.
	RayClusterGenerationAnnotation = "kueue.x-k8s.io/raycluster-generation"
)

var (
	// errRedisCleanupMissingRayContainer is returned when GCS fault tolerance is
	// enabled but the head Pod template does not include the Ray container needed
	// to account for the Redis cleanup Job's resource requests.
	errRedisCleanupMissingRayContainer = errors.New("cannot account for Redis cleanup resources: head pod template must include the Ray container")
	// errPodSetNameMismatch is returned when a RayCluster's worker group has no
	// matching PodSet in the Ray object's spec.
	errPodSetNameMismatch = errors.New("PodSet name mismatch")
	// errUnmarshalPodSetReplicaSizes is returned when the
	// RayClusterPodsetReplicaSizesAnnotation value cannot be parsed.
	errUnmarshalPodSetReplicaSizes = fmt.Errorf("failed to unmarshal %s annotation", RayClusterPodsetReplicaSizesAnnotation)
)

// effectiveWorkerReplicas returns the replica count KubeRay runs for a worker
// group: Replicas clamped to [MinReplicas, MaxReplicas], or MinReplicas when
// Replicas is unset.
func effectiveWorkerReplicas(wgs *rayv1.WorkerGroupSpec) int32 {
	minReplicas := ptr.Deref(wgs.MinReplicas, int32(0))
	maxReplicas := ptr.Deref(wgs.MaxReplicas, int32(math.MaxInt32))
	// Replicas is defaulted by the CRD, but may be nil before admission.
	switch {
	case wgs.Replicas == nil || *wgs.Replicas < minReplicas:
		return minReplicas
	case *wgs.Replicas > maxReplicas:
		return maxReplicas
	default:
		return *wgs.Replicas
	}
}

// effectiveWorkerCount returns the worker pod count for a group: effectiveWorkerReplicas
// scaled by NumOfHosts. BuildPodSets, UpdatePodSets and the MultiKueue count comparison use it.
func effectiveWorkerCount(wgs *rayv1.WorkerGroupSpec) int32 {
	return effectiveWorkerReplicas(wgs) * max(wgs.NumOfHosts, 1)
}

// BuildPodSets builds PodSets from RayClusterSpec.
func BuildPodSets(rayClusterSpec *rayv1.RayClusterSpec, annotations map[string]string) ([]kueue.PodSet, error) {
	podSets := make([]kueue.PodSet, 0)
	var collectorOptions *rayv1.CollectorOptions
	if rayClusterSpec.HistoryServerOptions != nil {
		collectorOptions = rayClusterSpec.HistoryServerOptions.CollectorOptions
	}

	// head
	headPodSet := kueue.PodSet{
		Name:     headGroupPodSetName,
		Template: *rayClusterSpec.HeadGroupSpec.Template.DeepCopy(),
		Count:    1,
	}
	if features.Enabled(features.TopologyAwareScheduling) {
		topologyRequest, err := jobframeworktas.NewPodSetTopologyRequest(
			&rayClusterSpec.HeadGroupSpec.Template.ObjectMeta).Build()
		if err != nil {
			return nil, err
		}
		headPodSet.TopologyRequest = topologyRequest
	}
	if shouldAccountForRedisCleanup(rayClusterSpec, annotations) {
		if err := accountForRedisCleanupInHeadPodSet(&headPodSet); err != nil {
			return nil, err
		}
	}
	// When in-tree autoscaling is enabled, KubeRay injects an autoscaler sidecar
	// container into the head Pod. It is added at Pod-build time and is not part
	// of HeadGroupSpec.Template, so account for it here to keep quota accurate.
	if ptr.Deref(rayClusterSpec.EnableInTreeAutoscaling, false) {
		headPodSet.Template.Spec.Containers = append(
			headPodSet.Template.Spec.Containers,
			autoscalerContainer(rayClusterSpec.AutoscalerOptions),
		)
	}
	if collectorOptions != nil {
		headPodSet.Template.Spec.Containers = append(
			headPodSet.Template.Spec.Containers,
			historyServerCollectorContainer(collectorOptions),
		)
	}
	podSets = append(podSets, headPodSet)

	// workers
	for index := range rayClusterSpec.WorkerGroupSpecs {
		wgs := &rayClusterSpec.WorkerGroupSpecs[index]
		workerPodSet := kueue.PodSet{
			Name:     kueue.NewPodSetReference(wgs.GroupName),
			Template: *wgs.Template.DeepCopy(),
			Count:    effectiveWorkerCount(wgs),
		}
		if features.Enabled(features.TopologyAwareScheduling) {
			topologyRequest, err := buildWorkerTopologyRequest(wgs)
			if err != nil {
				return nil, err
			}
			workerPodSet.TopologyRequest = topologyRequest
		}
		if features.Enabled(features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp) &&
			annotations[constants.ElasticJobScaleUpStrategyAnnotationKey] == constants.ElasticJobScaleUpStrategyPartial {
			workerPodSet.MinCount = new(effectiveWorkerCount(wgs))
		}
		// Multi-host groups are not supported: KubeRay only reaches multiples of numOfHosts.
		if features.Enabled(features.PartialPreemption) && wgs.NumOfHosts <= 1 {
			if minRetainedCount, err := jobframework.ParsePartialPreemptionMinRetainedCount(wgs.Template.Annotations); err == nil && minRetainedCount != nil {
				workerPodSet.PartialPreemption = &kueue.PodSetPartialPreemption{MinRetainedCount: minRetainedCount}
			}
		}
		if collectorOptions != nil {
			workerPodSet.Template.Spec.Containers = append(
				workerPodSet.Template.Spec.Containers,
				historyServerCollectorContainer(collectorOptions),
			)
		}
		podSets = append(podSets, workerPodSet)
	}

	return podSets, nil
}

func buildWorkerTopologyRequest(wgs *rayv1.WorkerGroupSpec) (*kueue.PodSetTopologyRequest, error) {
	// The subgroups must describe the same replicas that effectiveWorkerCount counts pods for.
	replicas := effectiveWorkerReplicas(wgs)
	podIndexLabel, subGroupIndexLabel := workerTopologyIndexLabels(replicas, wgs.NumOfHosts)
	return jobframeworktas.NewPodSetTopologyRequest(&wgs.Template.ObjectMeta).
		SubGroupCount(&replicas).
		PodIndexLabel(podIndexLabel).
		SubGroupIndexLabel(subGroupIndexLabel).
		Build()
}

func workerTopologyIndexLabels(replicas, numOfHosts int32) (podIndexLabel, subGroupIndexLabel *string) {
	if numOfHosts > 1 {
		// For multi-host replicas, kuberay sets both a host index and
		// replica index label, where the replica index denotes a
		// subgroup that should schedule together (e.g. on a single TPU
		// slice).
		podIndexLabel = new(rayutils.RayHostIndexKey)
		if replicas > 1 {
			subGroupIndexLabel = new(rayutils.RayWorkerReplicaIndexKey)
		}
	} else if replicas > 1 {
		// In the more common single-host case, kuberay only sets a
		// replica index.
		podIndexLabel = new(rayutils.RayWorkerReplicaIndexKey)
	}
	return podIndexLabel, subGroupIndexLabel
}

func accountForRedisCleanupInHeadPodSet(headPodSet *kueue.PodSet) error {
	if len(headPodSet.Template.Spec.Containers) <= rayutils.RayContainerIndex {
		return errRedisCleanupMissingRayContainer
	}

	headContainer := &headPodSet.Template.Spec.Containers[rayutils.RayContainerIndex]
	headContainer.Resources.Requests = utilresource.MergeResourceListKeepMax(headContainer.Resources.Requests, redisCleanupResourceRequests())
	return nil
}

func redisCleanupResourceRequests() corev1.ResourceList {
	// KubeRay hardcodes the Redis cleanup Job CPU and memory requests/limits:
	// https://github.com/ray-project/kuberay/blob/24442570686d81b9e056315bd08df689887a0d8c/ray-operator/controllers/ray/raycluster_controller.go#L1481
	return corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("200m"),
		corev1.ResourceMemory: resource.MustParse("256Mi"),
	}
}

func shouldAccountForRedisCleanup(rayClusterSpec *rayv1.RayClusterSpec, annotations map[string]string) bool {
	return rayutils.IsGCSFaultToleranceEnabled(rayClusterSpec, annotations)
}

// autoscalerContainerName is the name KubeRay gives the autoscaler sidecar.
const autoscalerContainerName = "autoscaler"

// defaultAutoscalerResources mirrors the resources KubeRay assigns to the Ray
// autoscaler sidecar container when AutoscalerOptions.Resources is not set
// (ray-operator/controllers/ray/common/pod.go: BuildAutoscalerContainer).
func defaultAutoscalerResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}
}

// autoscalerContainer returns a container mirroring the Ray autoscaler sidecar
// that KubeRay injects into the head Pod when in-tree autoscaling is enabled.
// It uses AutoscalerOptions.Resources when provided, otherwise KubeRay's
// defaults, matching how KubeRay builds the actual container.
func autoscalerContainer(opts *rayv1.AutoscalerOptions) corev1.Container {
	resources := defaultAutoscalerResources()
	if opts != nil && opts.Resources != nil {
		resources = *opts.Resources.DeepCopy()
	}
	return corev1.Container{
		Name:      autoscalerContainerName,
		Resources: resources,
	}
}

// historyServerCollectorContainer returns a container mirroring the collector
// that KubeRay injects into every head and worker Pod when History Server
// collection is configured. Only the fields that affect quota and PodSpec
// validation are kept: the image is required by ProvisioningRequest, and is
// empty when unset because KubeRay rejects a missing collectorOptions.image.
func historyServerCollectorContainer(opts *rayv1.CollectorOptions) corev1.Container {
	collector := rayctrlcommon.BuildCollectorContainer(opts, rayv1.RayNodeType(""), "", "", "", nil)
	return corev1.Container{
		Name:      collector.Name,
		Image:     collector.Image,
		Resources: *collector.Resources.DeepCopy(),
	}
}

func ExpectedPodSetsCount(rayClusterSpec *rayv1.RayClusterSpec) int {
	return len(rayClusterSpec.WorkerGroupSpecs) + 1
}

func UpdatePodSets(ctx context.Context, podSets []kueue.PodSet, c client.Client, object client.Object, enableInTreeAutoscaling *bool, rayClusterName string) ([]kueue.PodSet, error) {
	// Only update podSets from RayCluster if the object is workload slicing
	// enabled, has enableInTreeAutoscaling, and its RayCluster name is known.
	if !workloadslicing.Enabled(object) || !ptr.Deref(enableInTreeAutoscaling, false) || rayClusterName == "" {
		return podSets, nil
	}

	log := ctrl.LoggerFrom(ctx)
	rayCluster, found, err := getRayCluster(ctx, c, object.GetNamespace(), rayClusterName)
	if err != nil {
		return nil, err
	}
	if !found {
		log.V(3).Info("RayCluster not found, skipping PodSet count update from RayCluster",
			"rayCluster", klog.KRef(object.GetNamespace(), rayClusterName))
		// On a MultiKueue manager the child RayCluster only exists on
		// the worker cluster; its per-group counts are reflected here
		// as an annotation by the MultiKueue workload controller.
		// Anywhere else NotFound is transient (the child is not
		// created yet) and the spec-derived counts stand.
		if isManagedByMultiKueue(object) {
			return applyRuntimeCountsAnnotation(log, podSets, object), nil
		}
		return podSets, nil
	}

	if err := applyWorkerGroupCounts(log, podSets, rayCluster, object); err != nil {
		return nil, err
	}
	return podSets, nil
}

// getRayCluster fetches the RayCluster, reporting found=false when it does not exist.
func getRayCluster(ctx context.Context, c client.Client, namespace, name string) (*rayv1.RayCluster, bool, error) {
	var rayCluster rayv1.RayCluster
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &rayCluster); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("failed to get RayCluster %s: %w", name, err)
	}
	return &rayCluster, true, nil
}

// applyWorkerGroupCounts updates, in place, the count of each PodSet that
// matches a RayCluster worker group with replicas set.
func applyWorkerGroupCounts(log logr.Logger, podSets []kueue.PodSet, rayCluster *rayv1.RayCluster, object client.Object) error {
	podSetMap := make(map[kueue.PodSetReference]*kueue.PodSet, len(podSets))
	for i := range podSets {
		podSetMap[podSets[i].Name] = &podSets[i]
	}

	for i := range rayCluster.Spec.WorkerGroupSpecs {
		wgs := &rayCluster.Spec.WorkerGroupSpecs[i]
		podSet, exists := podSetMap[kueue.NewPodSetReference(wgs.GroupName)]
		if !exists {
			return fmt.Errorf("%w: RayCluster %s has worker group %s which is not found in Ray object %s spec", errPodSetNameMismatch, rayCluster.Name, wgs.GroupName, object.GetName())
		}
		if err := syncPodSetWithWorkerGroup(log, podSet, wgs, rayCluster); err != nil {
			return err
		}
	}
	return nil
}

// syncPodSetWithWorkerGroup sets the PodSet count from the worker group, and
// rebuilds its topology request when the count changes.
func syncPodSetWithWorkerGroup(log logr.Logger, podSet *kueue.PodSet, wgs *rayv1.WorkerGroupSpec, rayCluster *rayv1.RayCluster) error {
	if wgs.Replicas == nil {
		return nil
	}
	count := effectiveWorkerCount(wgs)
	if podSet.Count == count {
		return nil
	}

	log.V(4).Info("Updated PodSet worker count from RayCluster",
		"rayCluster", klog.KObj(rayCluster),
		"workerGroup", wgs.GroupName,
		"previousCount", podSet.Count,
		"count", count)
	podSet.Count = count
	if !features.Enabled(features.TopologyAwareScheduling) {
		return nil
	}
	topologyRequest, err := buildWorkerTopologyRequest(wgs)
	if err != nil {
		return err
	}
	podSet.TopologyRequest = topologyRequest
	return nil
}

func UpdateRayClusterSpecToRunWithPodSetsInfo(log logr.Logger, rayClusterSpec *rayv1.RayClusterSpec, podSetsInfo []podset.PodSetInfo) error {
	// head
	headPod := &rayClusterSpec.HeadGroupSpec.Template
	info := podSetsInfo[0]
	if err := podset.Merge(log, &headPod.ObjectMeta, &headPod.Spec, info); err != nil {
		return err
	}
	jobframeworktas.DefaultPodIndexOffsetForPodSetGroup(&headPod.ObjectMeta)

	// workers
	for index := range rayClusterSpec.WorkerGroupSpecs {
		workerPod := &rayClusterSpec.WorkerGroupSpecs[index].Template
		info := podSetsInfo[index+1]
		if err := podset.Merge(log, &workerPod.ObjectMeta, &workerPod.Spec, info); err != nil {
			return err
		}
		jobframeworktas.DefaultPodIndexOffsetForPodSetGroup(&workerPod.ObjectMeta)
	}

	return nil
}

func RestorePodSetsInfo(ctx context.Context, rayClusterSpec *rayv1.RayClusterSpec, podSetsInfo []podset.PodSetInfo) bool {
	if expected := ExpectedPodSetsCount(rayClusterSpec); len(podSetsInfo) != expected {
		ctrl.LoggerFrom(ctx).V(1).Info(
			"Skipping pod set info restore because the pod set count does not match the admitted workload",
			"expectedCount", expected,
			"gotCount", len(podSetsInfo),
		)
		return false
	}

	// head
	headPod := &rayClusterSpec.HeadGroupSpec.Template
	changed := podset.RestorePodSpec(&headPod.ObjectMeta, &headPod.Spec, podSetsInfo[0])

	// workers
	for index := range rayClusterSpec.WorkerGroupSpecs {
		workerPod := &rayClusterSpec.WorkerGroupSpecs[index].Template
		info := podSetsInfo[index+1]
		changed = podset.RestorePodSpec(&workerPod.ObjectMeta, &workerPod.Spec, info) || changed
	}

	return changed
}

// IsAnElasticJob reports whether a Ray object uses workload slicing.
func IsAnElasticJob(obj metav1.Object) bool {
	return features.Enabled(features.ElasticJobsViaWorkloadSlices) && workloadslicing.Enabled(obj)
}

// GateElasticJobTemplates ensures the elastic job scheduling gate is present
// on the head and worker pod templates in rayClusterSpec.
func GateElasticJobTemplates(rayClusterSpec *rayv1.RayClusterSpec) {
	utilpod.GateTemplate(&rayClusterSpec.HeadGroupSpec.Template, kueue.ElasticJobSchedulingGate)
	for index := range rayClusterSpec.WorkerGroupSpecs {
		utilpod.GateTemplate(&rayClusterSpec.WorkerGroupSpecs[index].Template, kueue.ElasticJobSchedulingGate)
	}
}

// ValidateElasticJobSchedulingGates validates that the head and worker pod
// templates contain kueue.ElasticJobSchedulingGate.
func ValidateElasticJobSchedulingGates(rayClusterSpec *rayv1.RayClusterSpec, rayClusterSpecPath *field.Path) field.ErrorList {
	var allErrors field.ErrorList
	workloadSliceSchedulingGate := corev1.PodSchedulingGate{
		Name: kueue.ElasticJobSchedulingGate,
	}

	for index := range rayClusterSpec.WorkerGroupSpecs {
		wgs := &rayClusterSpec.WorkerGroupSpecs[index]
		if !slices.Contains(wgs.Template.Spec.SchedulingGates, workloadSliceSchedulingGate) {
			allErrors = append(
				allErrors,
				field.Invalid(
					rayClusterSpecPath.Child("workerGroupSpecs").Index(index).Child("template", "spec", "schedulingGates"),
					wgs.Template.Spec.SchedulingGates,
					"an elastic job must have the ElasticJobSchedulingGate",
				),
			)
		}
	}

	if !slices.Contains(rayClusterSpec.HeadGroupSpec.Template.Spec.SchedulingGates, workloadSliceSchedulingGate) {
		allErrors = append(
			allErrors,
			field.Invalid(
				rayClusterSpecPath.Child("headGroupSpec", "template", "spec", "schedulingGates"),
				rayClusterSpec.HeadGroupSpec.Template.Spec.SchedulingGates,
				"an elastic job must have the ElasticJobSchedulingGate",
			),
		)
	}

	return allErrors
}

// ValidateElasticJobSchedulingGatesUpdate rejects removing
// kueue.ElasticJobSchedulingGate from templates that already carried it while
// allowing unchanged omissions on legacy objects.
func ValidateElasticJobSchedulingGatesUpdate(oldSpec, newSpec *rayv1.RayClusterSpec, rayClusterSpecPath *field.Path) field.ErrorList {
	if oldSpec == nil || newSpec == nil {
		return nil
	}
	var allErrors field.ErrorList
	workloadSliceSchedulingGate := corev1.PodSchedulingGate{
		Name: kueue.ElasticJobSchedulingGate,
	}

	oldWorkerGated := make(map[string]bool, len(oldSpec.WorkerGroupSpecs))
	for index := range oldSpec.WorkerGroupSpecs {
		wgs := &oldSpec.WorkerGroupSpecs[index]
		oldWorkerGated[wgs.GroupName] = oldWorkerGated[wgs.GroupName] || slices.Contains(wgs.Template.Spec.SchedulingGates, workloadSliceSchedulingGate)
	}
	for index := range newSpec.WorkerGroupSpecs {
		wgs := &newSpec.WorkerGroupSpecs[index]
		wasGated, existed := oldWorkerGated[wgs.GroupName]
		if (!existed || wasGated) && !slices.Contains(wgs.Template.Spec.SchedulingGates, workloadSliceSchedulingGate) {
			allErrors = append(
				allErrors,
				field.Invalid(
					rayClusterSpecPath.Child("workerGroupSpecs").Index(index).Child("template", "spec", "schedulingGates"),
					wgs.Template.Spec.SchedulingGates,
					"an elastic job must have the ElasticJobSchedulingGate",
				),
			)
		}
	}

	if slices.Contains(oldSpec.HeadGroupSpec.Template.Spec.SchedulingGates, workloadSliceSchedulingGate) &&
		!slices.Contains(newSpec.HeadGroupSpec.Template.Spec.SchedulingGates, workloadSliceSchedulingGate) {
		allErrors = append(
			allErrors,
			field.Invalid(
				rayClusterSpecPath.Child("headGroupSpec", "template", "spec", "schedulingGates"),
				newSpec.HeadGroupSpec.Template.Spec.SchedulingGates,
				"an elastic job must have the ElasticJobSchedulingGate",
			),
		)
	}

	return allErrors
}

func ValidateCreate(object client.Object, rayClusterSpec *rayv1.RayClusterSpec, rayClusterSpecPath *field.Path) field.ErrorList {
	var allErrors field.ErrorList

	if len(rayClusterSpec.HeadGroupSpec.Template.Spec.Containers) == 0 {
		allErrors = append(allErrors, field.Required(rayClusterSpecPath.Child("headGroupSpec", "template", "spec", "containers"), "must have at least one container"))
	}

	// Should not use auto scaler. Once the resources are reserved by queue the cluster should do its best to use them.
	if ptr.Deref(rayClusterSpec.EnableInTreeAutoscaling, false) && !workloadslicing.Enabled(object) {
		allErrors = append(
			allErrors,
			field.Invalid(
				rayClusterSpecPath.Child("enableInTreeAutoscaling"),
				rayClusterSpec.EnableInTreeAutoscaling,
				fmt.Sprintf("a kueue-managed job can use autoscaling only as an elastic job: "+
					"enable the ElasticJobsViaWorkloadSlices feature gate and set the %q: %q annotation",
					workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue),
			),
		)
	}
	if ptr.Deref(rayClusterSpec.EnableInTreeAutoscaling, false) && workloadslicing.Enabled(object) &&
		isManagedByMultiKueue(object) && !features.Enabled(features.MultiKueueRayInTreeAutoscaling) {
		allErrors = append(
			allErrors,
			field.Forbidden(
				rayClusterSpecPath.Child("enableInTreeAutoscaling"),
				fmt.Sprintf("in-tree autoscaling for a MultiKueue-managed elastic job requires enabling the %s feature gate", features.MultiKueueRayInTreeAutoscaling),
			),
		)
	}

	// Should limit the generated PodSet count to the maximum supported by Workloads.
	if podSetsCount := ExpectedPodSetsCount(rayClusterSpec); podSetsCount > jobframework.MaxPodSets {
		allErrors = append(allErrors, field.TooMany(rayClusterSpecPath.Child("workerGroupSpecs"), podSetsCount, jobframework.MaxPodSets))
	}

	// None of the workerGroups should be named "head"
	for i := range rayClusterSpec.WorkerGroupSpecs {
		if rayClusterSpec.WorkerGroupSpecs[i].GroupName == headGroupPodSetName {
			allErrors = append(
				allErrors,
				field.Forbidden(rayClusterSpecPath.Child("workerGroupSpecs").Index(i).Child("groupName"), fmt.Sprintf("%q is reserved for the head group", headGroupPodSetName)),
			)
		}
	}

	allErrors = append(allErrors, validatePartialPreemption(object, rayClusterSpec, rayClusterSpecPath)...)
	return allErrors
}

// validatePartialPreemption validates the partial-preemption annotations. Only single-host worker
// groups can be shrunk; the head never is.
func validatePartialPreemption(object client.Object, rayClusterSpec *rayv1.RayClusterSpec, rayClusterSpecPath *field.Path) field.ErrorList {
	if !features.Enabled(features.PartialPreemption) {
		return nil
	}
	var allErrors field.ErrorList
	if object.GetAnnotations()[constants.PartialPreemptionAnnotation] == "true" && !workloadslicing.Enabled(object) {
		allErrors = append(allErrors, field.Invalid(field.NewPath("metadata", "annotations").Key(constants.PartialPreemptionAnnotation), "true",
			fmt.Sprintf("partial preemption requires the elastic job annotation %s", constants.ElasticJobAnnotation)))
	}
	if _, found := rayClusterSpec.HeadGroupSpec.Template.Annotations[constants.PodSetPartialPreemptionMinRetainedCountAnnotation]; found {
		allErrors = append(allErrors, field.Forbidden(
			rayClusterSpecPath.Child("headGroupSpec", "template", "metadata", "annotations").Key(constants.PodSetPartialPreemptionMinRetainedCountAnnotation),
			"partial preemption is not supported for the head group"))
	}
	for i := range rayClusterSpec.WorkerGroupSpecs {
		wgs := &rayClusterSpec.WorkerGroupSpecs[i]
		value, found := wgs.Template.Annotations[constants.PodSetPartialPreemptionMinRetainedCountAnnotation]
		if !found {
			continue
		}
		path := rayClusterSpecPath.Child("workerGroupSpecs").Index(i).Child("template", "metadata", "annotations").Key(constants.PodSetPartialPreemptionMinRetainedCountAnnotation)
		if _, err := jobframework.ParsePartialPreemptionMinRetainedCount(wgs.Template.Annotations); err != nil {
			allErrors = append(allErrors, field.Invalid(path, value, err.Error()))
		}
		if wgs.NumOfHosts > 1 {
			allErrors = append(allErrors, field.Forbidden(path, "partial preemption is not supported for worker groups with numOfHosts > 1"))
		}
	}
	return allErrors
}

// EquivalenceOptions returns the ComparePodSetsOption shared by all Ray job
// types. Unless KubeRayEvictOnInconsistentTopologyRequest is enabled, it
// ignores the TopologyRequest index and subgroup fields, so that workloads
// created before rank-based ordering was added are not evicted as out of sync.
func EquivalenceOptions() []equality.ComparePodSetsOption {
	if !features.Enabled(features.KubeRayEvictOnInconsistentTopologyRequest) {
		return []equality.ComparePodSetsOption{equality.WithIgnoreTopologyIndexLabels()}
	}
	return nil
}

// CanDefaultManagedBy reports whether the spec.managedBy of a Ray job can be
// defaulted to MultiKueue: it must be unset or set to the KubeRay controller.
func CanDefaultManagedBy(managedBy *string) bool {
	return features.Enabled(features.MultiKueue) &&
		(managedBy == nil || *managedBy == rayutils.KubeRayController)
}

func ValidateTopologyRequest(
	ctx context.Context,
	c client.Client,
	job jobframework.GenericJob,
	rayClusterSpec *rayv1.RayClusterSpec,
	headGroupMetaPath, workerGroupSpecsPath *field.Path,
) (field.ErrorList, error) {
	var allErrs field.ErrorList
	if rayClusterSpec == nil {
		return allErrs, nil
	}

	podSets, podSetsErr := jobframework.JobPodSets(ctx, job, c)

	allErrs = append(allErrs, jobframeworktas.ValidateTASPodSetRequest(headGroupMetaPath, &rayClusterSpec.HeadGroupSpec.Template.ObjectMeta)...)

	if podSetsErr == nil {
		headGroupPodSetName := utilpodset.FindPodSetByName(podSets, headGroupPodSetName)
		allErrs = append(allErrs, jobframeworktas.ValidateSliceSizeAnnotationUpperBound(headGroupMetaPath, &rayClusterSpec.HeadGroupSpec.Template.ObjectMeta, headGroupPodSetName)...)
		allErrs = append(allErrs, jobframeworktas.ValidatePodSetGroupingTopology(podSets, buildPodSetAnnotationsPathByNameMap(rayClusterSpec, headGroupMetaPath, workerGroupSpecsPath))...)
	}

	for i, wgs := range rayClusterSpec.WorkerGroupSpecs {
		workerGroupMetaPath := workerGroupSpecsPath.Index(i).Child("template", "metadata")
		allErrs = append(allErrs, jobframeworktas.ValidateTASPodSetRequest(workerGroupMetaPath, &rayClusterSpec.WorkerGroupSpecs[i].Template.ObjectMeta)...)

		if podSetsErr != nil {
			continue
		}

		workerPodSetName := utilpodset.FindPodSetByName(podSets, kueue.NewPodSetReference(wgs.GroupName))
		allErrs = append(allErrs, jobframeworktas.ValidateSliceSizeAnnotationUpperBound(workerGroupMetaPath, &rayClusterSpec.WorkerGroupSpecs[i].Template.ObjectMeta, workerPodSetName)...)
	}

	if len(allErrs) > 0 {
		return allErrs, nil
	}

	return nil, podSetsErr
}

func buildPodSetAnnotationsPathByNameMap(rayClusterSpec *rayv1.RayClusterSpec, headGroupMetaPath, workerGroupSpecsPath *field.Path) map[kueue.PodSetReference]*field.Path {
	podSetAnnotationsPathByName := make(map[kueue.PodSetReference]*field.Path)
	podSetAnnotationsPathByName[headGroupPodSetName] = headGroupMetaPath.Child("annotations")
	for i, wgs := range rayClusterSpec.WorkerGroupSpecs {
		podSetAnnotationsPathByName[kueue.NewPodSetReference(wgs.GroupName)] = workerGroupSpecsPath.Index(i).Child("template", "metadata", "annotations")
	}
	return podSetAnnotationsPathByName
}

func GetWorkloadNameExtraPart(objectMeta metav1.Object) string {
	extra := strconv.FormatInt(objectMeta.GetGeneration(), 10)
	rayClusterGeneration := objectMeta.GetAnnotations()[RayClusterGenerationAnnotation]
	if rayClusterGeneration != "" {
		extra += "_" + rayClusterGeneration
	}
	return extra
}

// isManagedByMultiKueue reports whether the job is the manager cluster's copy
// of a MultiKueue-dispatched job. Worker copies have spec.managedBy cleared.
func isManagedByMultiKueue(object client.Object) bool {
	switch job := object.(type) {
	case *rayv1.RayCluster:
		return ptr.Deref(job.Spec.ManagedBy, "") == kueue.MultiKueueControllerName
	case *rayv1.RayJob:
		return ptr.Deref(job.Spec.ManagedBy, "") == kueue.MultiKueueControllerName
	case *rayv1.RayService:
		return ptr.Deref(job.Spec.ManagedBy, "") == kueue.MultiKueueControllerName
	default:
		return false
	}
}

func getRayClusterSpec(object client.Object) *rayv1.RayClusterSpec {
	switch job := object.(type) {
	case *rayv1.RayCluster:
		return &job.Spec
	case *rayv1.RayJob:
		return job.Spec.RayClusterSpec
	case *rayv1.RayService:
		return &job.Spec.RayClusterSpec
	default:
		return nil
	}
}

// applyRuntimeCountsAnnotation overrides worker-group PodSet counts from the
// RayClusterPodsetReplicaSizesAnnotation, when present. It is the
// manager-side fallback of UpdatePodSets for jobs whose runtime child
// RayCluster lives only on the worker cluster.
func applyRuntimeCountsAnnotation(log logr.Logger, podSets []kueue.PodSet, object client.Object) []kueue.PodSet {
	if !features.Enabled(features.MultiKueueRayInTreeAutoscaling) {
		return podSets
	}
	annotation := object.GetAnnotations()[RayClusterPodsetReplicaSizesAnnotation]
	if annotation == "" {
		return podSets
	}
	counts, err := parsePodSetReplicaSizes(annotation)
	if err != nil {
		log.V(1).Info("Ignoring malformed runtime replica-sizes annotation", "error", err)
		return podSets
	}
	var numOfHostsByGroup map[kueue.PodSetReference]int32
	if spec := getRayClusterSpec(object); spec != nil {
		numOfHostsByGroup = make(map[kueue.PodSetReference]int32, len(spec.WorkerGroupSpecs))
		for i := range spec.WorkerGroupSpecs {
			wgs := &spec.WorkerGroupSpecs[i]
			numOfHostsByGroup[kueue.NewPodSetReference(wgs.GroupName)] = wgs.NumOfHosts
		}
	}
	for i := range podSets {
		if count, ok := counts[podSets[i].Name]; ok && count >= 0 && podSets[i].Count != count {
			log.V(4).Info("Updated PodSet worker count from MultiKueue runtime annotation",
				"podSet", podSets[i].Name, "previousCount", podSets[i].Count, "count", count)
			podSets[i].Count = count
			if features.Enabled(features.TopologyAwareScheduling) && podSets[i].Name != headGroupPodSetName {
				numOfHosts := numOfHostsByGroup[podSets[i].Name]
				replicas := count
				if numOfHosts > 1 {
					replicas = count / numOfHosts
				}
				if podSets[i].TopologyRequest == nil {
					podSets[i].TopologyRequest = &kueue.PodSetTopologyRequest{}
				}
				podIndexLabel, subGroupIndexLabel := workerTopologyIndexLabels(replicas, numOfHosts)
				podSets[i].TopologyRequest.PodIndexLabel = podIndexLabel
				podSets[i].TopologyRequest.SubGroupIndexLabel = subGroupIndexLabel
				podSets[i].TopologyRequest.SubGroupCount = new(replicas)
			}
		}
	}
	return podSets
}

// parsePodSetReplicaSizes parses the RayClusterPodsetReplicaSizesAnnotation value into a map.
// Returns an empty map if the annotation is absent or empty.
func parsePodSetReplicaSizes(annotation string) (map[kueue.PodSetReference]int32, error) {
	counts := make(map[kueue.PodSetReference]int32)
	if annotation == "" {
		return counts, nil
	}
	var podSets []jobframework.PodSetReplicaSize
	if err := json.Unmarshal([]byte(annotation), &podSets); err != nil {
		return nil, fmt.Errorf("%w: %w", errUnmarshalPodSetReplicaSizes, err)
	}
	for _, ps := range podSets {
		counts[ps.Name] = ps.Count
	}
	return counts, nil
}

// WorkerGroupPodCounts returns the effective per-worker-group pod count of the
// given RayClusterSpec, keyed by PodSet reference, matching BuildPodSets.
func WorkerGroupPodCounts(spec *rayv1.RayClusterSpec) map[kueue.PodSetReference]int32 {
	counts := make(map[kueue.PodSetReference]int32, len(spec.WorkerGroupSpecs))
	for i := range spec.WorkerGroupSpecs {
		wgs := &spec.WorkerGroupSpecs[i]
		counts[kueue.NewPodSetReference(wgs.GroupName)] = effectiveWorkerCount(wgs)
	}
	return counts
}

// SetRuntimeWorkerStateAnnotations records the worker-side runtime replica
// counts and a revision on the manager object as annotations:
// RayClusterPodsetReplicaSizesAnnotation feeds the manager's PodSet
// derivation and RayClusterGenerationAnnotation feeds the elastic workload-slice
// name. Equality is decided on the counts alone, so count-neutral revision bumps
// do not mint replacement slices. Returns whether any annotation changed.
func SetRuntimeWorkerStateAnnotations(obj client.Object, result ray.FetchResult) bool {
	serialized, err := serializeWorkerGroupCounts(result.Counts)
	if err != nil {
		// Counts are plain name/count pairs; serialization cannot realistically
		// fail, but never propagate a broken value.
		return false
	}
	annotations := obj.GetAnnotations()
	if annotations[RayClusterPodsetReplicaSizesAnnotation] == serialized {
		return false
	}
	if annotations == nil {
		annotations = make(map[string]string, 2)
	}
	annotations[RayClusterPodsetReplicaSizesAnnotation] = serialized
	annotations[RayClusterGenerationAnnotation] = result.Revision
	obj.SetAnnotations(annotations)
	return true
}

// ClearRuntimeWorkerStateAnnotations removes the worker runtime state reflected
// on the manager object after preemption so that a subsequent admission starts
// from the spec instead of stale runtime state.
func ClearRuntimeWorkerStateAnnotations(obj client.Object) bool {
	annotations := obj.GetAnnotations()
	changed := false
	for _, key := range []string{RayClusterPodsetReplicaSizesAnnotation, RayClusterGenerationAnnotation} {
		if _, found := annotations[key]; found {
			delete(annotations, key)
			changed = true
		}
	}
	if changed {
		obj.SetAnnotations(annotations)
	}
	return changed
}

// serializeWorkerGroupCounts serializes per-group counts into the JSON format of
// the replica-sizes annotations, sorted by name for a deterministic value.
func serializeWorkerGroupCounts(counts map[kueue.PodSetReference]int32) (string, error) {
	sizes := make([]jobframework.PodSetReplicaSize, 0, len(counts))
	for name, count := range counts {
		sizes = append(sizes, jobframework.PodSetReplicaSize{Name: name, Count: count})
	}
	slices.SortFunc(sizes, func(a, b jobframework.PodSetReplicaSize) int {
		return strings.Compare(string(a.Name), string(b.Name))
	})
	out, err := json.Marshal(sizes)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func GetWorkloadslicingRayClusterCustomAnnotations(ctx context.Context, c client.Client, jobObject client.Object, rayClusterName string) (map[string]string, error) {
	if workloadslicing.Enabled(jobObject) {
		log := ctrl.LoggerFrom(ctx)

		rayClusterGeneration := ""
		includeRayClusterGeneration := true

		var rayClusterObj rayv1.RayCluster
		err := c.Get(ctx, types.NamespacedName{
			Namespace: jobObject.GetNamespace(),
			Name:      rayClusterName,
		}, &rayClusterObj)
		if err != nil {
			if apierrors.IsNotFound(err) {
				log.V(3).Info("RayCluster not found, preserving any existing generation annotation", "rayCluster", klog.KRef(jobObject.GetNamespace(), rayClusterName))
				// On a MultiKueue manager the child RayCluster only exists on the
				// worker cluster and the generation annotation is maintained by
				// the MultiKueue workload controller from the worker's child.
				// Writing an empty value here would clobber it.
				includeRayClusterGeneration = false
			} else {
				return nil, fmt.Errorf("failed to get RayCluster %s: %w", rayClusterName, err)
			}
		} else {
			if isStandaloneRayCluster(jobObject, rayClusterName) {
				includeRayClusterGeneration = false
			} else {
				rayClusterGeneration = strconv.FormatInt(rayClusterObj.GetGeneration(), 10)
			}
		}

		if includeRayClusterGeneration {
			return map[string]string{RayClusterGenerationAnnotation: rayClusterGeneration}, nil
		}
	}
	return nil, nil
}

func isStandaloneRayCluster(jobObject client.Object, rayClusterName string) bool {
	_, isRayCluster := jobObject.(*rayv1.RayCluster)
	return isRayCluster && rayClusterName != "" && jobObject.GetName() == rayClusterName
}

// ValidateElasticJobTopologyRequest rejects required or preferred topology on the
// head and worker groups of an elastic Ray job, see
// jobframeworktas.ValidateElasticJobTopologyRequest.
func ValidateElasticJobTopologyRequest(object metav1.Object, rayClusterSpec *rayv1.RayClusterSpec, headGroupMetaPath, workerGroupSpecsPath *field.Path) field.ErrorList {
	if rayClusterSpec == nil {
		return nil
	}
	allErrs := jobframeworktas.ValidateElasticJobTopologyRequest(object, headGroupMetaPath, &rayClusterSpec.HeadGroupSpec.Template.ObjectMeta)
	for i := range rayClusterSpec.WorkerGroupSpecs {
		workerGroupMetaPath := workerGroupSpecsPath.Index(i).Child("template", "metadata")
		allErrs = append(allErrs, jobframeworktas.ValidateElasticJobTopologyRequest(object, workerGroupMetaPath, &rayClusterSpec.WorkerGroupSpecs[i].Template.ObjectMeta)...)
	}
	return allErrs
}
