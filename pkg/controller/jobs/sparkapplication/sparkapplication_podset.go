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

package sparkapplication

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	sparkv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	sparkcommon "github.com/kubeflow/spark-operator/v2/pkg/common"
	sparkutil "github.com/kubeflow/spark-operator/v2/pkg/util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
)

var (
	emptyDriverPodTemplateSpec = &corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: sparkcommon.SparkDriverContainerName,
			}},
		},
	}
	emptyExecutorPodTemplateSpec = &corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: sparkcommon.Spark3DefaultExecutorContainerName,
			}},
		},
	}
)

// numInitialExecutors returns the executor instances. As for the Pod resources
// (see sparkapplication_resources.go), spec.executor.instances wins over
// spark.executor.instances in spec.sparkConf.
func (j *SparkApplication) numInitialExecutors() int32 {
	return ptr.Deref(cmp.Or(j.Spec.Executor.Instances, j.sparkConfInt32(sparkcommon.SparkExecutorInstances)), 0)
}

// dynamicAllocation returns the dynamic allocation Spark runs the application
// with. As for the Pod resources (see sparkapplication_resources.go), a typed
// field wins when spark-operator passes it, and spec.sparkConf applies
// otherwise; spark-operator passes spec.dynamicAllocation only when it is
// enabled.
func (j *SparkApplication) dynamicAllocation() sparkv1beta2.DynamicAllocation {
	da := sparkv1beta2.DynamicAllocation{
		Enabled:          strings.EqualFold(strings.TrimSpace(j.Spec.SparkConf[sparkcommon.SparkDynamicAllocationEnabled]), "true"),
		InitialExecutors: j.sparkConfInt32(sparkcommon.SparkDynamicAllocationInitialExecutors),
		MinExecutors:     j.sparkConfInt32(sparkcommon.SparkDynamicAllocationMinExecutors),
		MaxExecutors:     j.sparkConfInt32(sparkcommon.SparkDynamicAllocationMaxExecutors),
	}
	if typed := j.Spec.DynamicAllocation; typed != nil && typed.Enabled {
		da.Enabled = true
		da.InitialExecutors = cmp.Or(typed.InitialExecutors, da.InitialExecutors)
		da.MinExecutors = cmp.Or(typed.MinExecutors, da.MinExecutors)
		da.MaxExecutors = cmp.Or(typed.MaxExecutors, da.MaxExecutors)
	}
	return da
}

// sparkConfInt32 returns a non-negative integer property of spec.sparkConf, or
// nil if it is unset or malformed. Unlike a malformed spark.executor.cores (see
// cpuRequest), a malformed count is not an error here: Spark rejects it when the
// application is submitted.
func (j *SparkApplication) sparkConfInt32(key string) *int32 {
	n, err := strconv.ParseInt(strings.TrimSpace(j.Spec.SparkConf[key]), 10, 32)
	if err != nil || n < 0 {
		return nil
	}
	return new(int32(n))
}

func (j *SparkApplication) buildDriverPodTemplateSpec() (*corev1.PodTemplateSpec, error) {
	return j.buildPodTemplateSpec(sparkcommon.SparkRoleDriver, false)
}

func (j *SparkApplication) buildExecutorPodTemplateSpec() (*corev1.PodTemplateSpec, error) {
	return j.buildPodTemplateSpec(sparkcommon.SparkRoleExecutor, false)
}

func (j *SparkApplication) buildPodTemplateSpec(role string, legacy bool) (*corev1.PodTemplateSpec, error) {
	base, template := emptyDriverPodTemplateSpec, j.Spec.Driver.Template
	if role == sparkcommon.SparkRoleExecutor {
		base, template = emptyExecutorPodTemplateSpec, j.Spec.Executor.Template
	}
	pod := corev1.Pod{
		Labels: map[string]string{
			sparkcommon.LabelSparkApplicationSelector: j.Name,
			sparkcommon.LabelSparkRole:                role,
		},
		Spec: *base.Spec.DeepCopy(),
	}
	if err := mutateSparkPod((*sparkv1beta2.SparkApplication)(j), &pod, legacy); err != nil {
		return nil, err
	}
	// RestorePodSetsInfo restores these scheduling gates when the job is stopped.
	utilpod.GateFromTemplate(&pod, template)
	return &corev1.PodTemplateSpec{ObjectMeta: pod.ObjectMeta, Spec: pod.Spec}, nil
}

// NOTE: Most of the below code is adapted from kubeflow/spark-operator internal code
// ref: https://github.com/kubeflow/spark-operator/blob/v2.4.0/internal/webhook/sparkpod_defaulter.go
// TODO: replace them with exported functions once the below PR is merged and released.
// PR: https://github.com/kubeflow/spark-operator/pull/2857

func hasContainer(pod *corev1.Pod, container *corev1.Container) bool {
	return slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool {
		return container.Name == c.Name && container.Image == c.Image
	})
}

func findContainer(pod *corev1.Pod) int {
	switch {
	case sparkutil.IsDriverPod(pod):
		// if no containers match the driver container name, assume the first container is the one
		return max(slices.IndexFunc(pod.Spec.Containers, func(c corev1.Container) bool {
			return c.Name == sparkcommon.SparkDriverContainerName
		}), 0)
	case sparkutil.IsExecutorPod(pod):
		// if no containers match the executor container name, assume the first container is the one
		return max(slices.IndexFunc(pod.Spec.Containers, func(c corev1.Container) bool {
			return c.Name == sparkcommon.SparkExecutorContainerName
		}), 0)
	default:
		return -1
	}
}

func mutateSparkPod(app *sparkv1beta2.SparkApplication, pod *corev1.Pod, legacy bool) error {
	// this focuses on resource related fields only
	options := []mutateSparkPodOption{
		addVolumes,
		addInitContainers,
		addRoleSidecars(legacy),
		addPriorityClassName,
		addNodeSelectors,
		addAffinity,
		addTolerations,
		addCPURequests,
		addCPULimit,
		addMemoryRequests,
		addMemoryLimit,
		addGPU,
	}

	role := &app.Spec.Driver.SparkPodSpec
	if sparkutil.IsExecutorPod(pod) {
		role = &app.Spec.Executor.SparkPodSpec
	}
	for _, option := range options {
		if err := option(pod, app); err != nil {
			return err
		}
	}

	if !legacy {
		// Set resources on the Spark container before appending template sidecars.
		template := role.Template
		if sparkutil.CompareSemanticVersion(app.Spec.SparkVersion, minSparkVersionForPodTemplates) < 0 {
			template = nil
		}
		addTemplateResourcesAndSidecars(pod, template, role.Sidecars)
	}
	return addObjectMeta(pod, app)
}

type mutateSparkPodOption func(pod *corev1.Pod, app *sparkv1beta2.SparkApplication) error

// addRoleSidecars preserves the previous mutation order when reconstructing
// legacy PodSets: role volume mounts are added before sidecars and Spark
// resources are set afterward.
func addRoleSidecars(legacy bool) mutateSparkPodOption {
	return func(pod *corev1.Pod, app *sparkv1beta2.SparkApplication) error {
		if legacy {
			role := &app.Spec.Driver.SparkPodSpec
			if sparkutil.IsExecutorPod(pod) {
				role = &app.Spec.Executor.SparkPodSpec
			}
			appendRoleSidecars(pod, role.Sidecars)
		}
		return nil
	}
}

func addObjectMeta(pod *corev1.Pod, app *sparkv1beta2.SparkApplication) error {
	mergeMetadata := func(base *corev1.PodTemplateSpec, labels, annotations map[string]string) metav1.ObjectMeta {
		if base == nil {
			return metav1.ObjectMeta{
				Labels:      labels,
				Annotations: annotations,
			}
		}

		meta := base.ObjectMeta.DeepCopy()
		if base.Labels == nil {
			meta.Labels = map[string]string{}
		}
		maps.Copy(meta.Labels, labels)

		if meta.Annotations == nil {
			meta.Annotations = map[string]string{}
		}
		maps.Copy(meta.Annotations, annotations)

		return *meta
	}

	if sparkutil.IsDriverPod(pod) {
		pod.ObjectMeta = mergeMetadata(app.Spec.Driver.Template, app.Spec.Driver.Labels, app.Spec.Driver.Annotations)
	} else if sparkutil.IsExecutorPod(pod) {
		pod.ObjectMeta = mergeMetadata(app.Spec.Executor.Template, app.Spec.Executor.Labels, app.Spec.Executor.Annotations)
	}

	return nil
}

func addVolume(pod *corev1.Pod, volume corev1.Volume) error {
	pod.Spec.Volumes = append(pod.Spec.Volumes, volume)
	return nil
}

func addVolumeMount(pod *corev1.Pod, mount corev1.VolumeMount) error {
	i := findContainer(pod)
	if i < 0 {
		return errors.New("failed to add volumeMounts as Spark container not found")
	}

	pod.Spec.Containers[i].VolumeMounts = append(pod.Spec.Containers[i].VolumeMounts, mount)
	return nil
}

func addVolumes(pod *corev1.Pod, app *sparkv1beta2.SparkApplication) error {
	volumes := app.Spec.Volumes

	volumeMap := make(map[string]corev1.Volume)
	for _, v := range volumes {
		volumeMap[v.Name] = v
	}

	var volumeMounts []corev1.VolumeMount
	if sparkutil.IsDriverPod(pod) {
		volumeMounts = app.Spec.Driver.VolumeMounts
	} else if sparkutil.IsExecutorPod(pod) {
		volumeMounts = app.Spec.Executor.VolumeMounts
	}

	addedVolumeMap := make(map[string]corev1.Volume)
	for _, m := range volumeMounts {
		// Skip adding localDirVolumes
		if strings.HasPrefix(m.Name, sparkcommon.SparkLocalDirVolumePrefix) {
			continue
		}

		if v, ok := volumeMap[m.Name]; ok {
			if _, ok := addedVolumeMap[m.Name]; !ok {
				if err := addVolume(pod, v); err != nil {
					return err
				}
				addedVolumeMap[m.Name] = v
			}
			if err := addVolumeMount(pod, m); err != nil {
				return err
			}
		}
	}
	return nil
}

// addInitContainers models spark-submit loading the pod template before the
// Spark Operator webhook adds role-level init containers.
func addInitContainers(pod *corev1.Pod, app *sparkv1beta2.SparkApplication) error {
	var spec *sparkv1beta2.SparkPodSpec
	switch {
	case sparkutil.IsDriverPod(pod):
		spec = &app.Spec.Driver.SparkPodSpec
	case sparkutil.IsExecutorPod(pod):
		spec = &app.Spec.Executor.SparkPodSpec
	default:
		return nil
	}

	// Check the version even though the operator validates templates, so Kueue
	// also models older applications that may already exist.
	includeTemplate := sparkutil.CompareSemanticVersion(app.Spec.SparkVersion, minSparkVersionForPodTemplates) >= 0
	pod.Spec.InitContainers = appendInitContainers(pod.Spec.InitContainers, sparkInitContainers(spec, includeTemplate))
	return nil
}

// sparkInitContainers returns the containers in Spark's template-then-role order.
// The caller decides which accounting mode to use.
func sparkInitContainers(spec *sparkv1beta2.SparkPodSpec, includeTemplate bool) []corev1.Container {
	if includeTemplate && spec.Template != nil {
		return slices.Concat(spec.Template.Spec.InitContainers, spec.InitContainers)
	}
	return spec.InitContainers
}

func appendInitContainers(existing, additional []corev1.Container) []corev1.Container {
	if existing == nil {
		existing = []corev1.Container{}
	}
	for _, container := range additional {
		if !slices.ContainsFunc(existing, func(c corev1.Container) bool {
			return container.Name == c.Name && container.Image == c.Image
		}) {
			existing = append(existing, *container.DeepCopy())
		}
	}
	return existing
}

func addTemplateResourcesAndSidecars(pod *corev1.Pod, template *corev1.PodTemplateSpec, sidecars []corev1.Container) {
	if template != nil {
		// spark-submit selects the named Spark container, falling back to the first.
		main := max(0, slices.IndexFunc(template.Spec.Containers, func(c corev1.Container) bool {
			return c.Name == pod.Spec.Containers[0].Name
		}))
		for i := range template.Spec.Containers {
			container := template.Spec.Containers[i].DeepCopy()
			if i == main {
				spark := &pod.Spec.Containers[0]
				spark.Resources.Claims = container.Resources.Claims
				spark.VolumeDevices = container.VolumeDevices
				spark.VolumeMounts = append(container.VolumeMounts, spark.VolumeMounts...)
				continue
			}
			pod.Spec.Containers = append(pod.Spec.Containers, *container)
		}
		for i := range template.Spec.ResourceClaims {
			pod.Spec.ResourceClaims = append(pod.Spec.ResourceClaims, *template.Spec.ResourceClaims[i].DeepCopy())
		}
	}
	appendRoleSidecars(pod, sidecars)
	if template != nil && len(template.Spec.Volumes) != 0 {
		addReferencedTemplateVolumes(&pod.Spec, template.Spec.Volumes)
	}
}

func appendRoleSidecars(pod *corev1.Pod, sidecars []corev1.Container) {
	for _, sidecar := range sidecars {
		if !hasContainer(pod, &sidecar) {
			pod.Spec.Containers = append(pod.Spec.Containers, *sidecar.DeepCopy())
		}
	}
}

func addReferencedTemplateVolumes(spec *corev1.PodSpec, volumes []corev1.Volume) {
	referenced := sets.New[string]()
	for _, containers := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for _, container := range containers {
			for _, mount := range container.VolumeMounts {
				referenced.Insert(mount.Name)
			}
			for _, device := range container.VolumeDevices {
				referenced.Insert(device.Name)
			}
		}
	}
	for _, volume := range spec.Volumes {
		referenced.Delete(volume.Name)
	}
	for i := range volumes {
		if referenced.Has(volumes[i].Name) {
			spec.Volumes = append(spec.Volumes, *volumes[i].DeepCopy())
		}
	}
}

func addPriorityClassName(pod *corev1.Pod, app *sparkv1beta2.SparkApplication) error {
	var priorityClassName *string

	if sparkutil.IsDriverPod(pod) {
		priorityClassName = app.Spec.Driver.PriorityClassName
	} else if sparkutil.IsExecutorPod(pod) {
		priorityClassName = app.Spec.Executor.PriorityClassName
	}

	if priorityClassName != nil && *priorityClassName != "" {
		pod.Spec.PriorityClassName = *priorityClassName
		pod.Spec.Priority = nil
		pod.Spec.PreemptionPolicy = nil
	}

	return nil
}

func addNodeSelectors(pod *corev1.Pod, app *sparkv1beta2.SparkApplication) error {
	var nodeSelector map[string]string

	if sparkutil.IsDriverPod(pod) {
		nodeSelector = app.Spec.Driver.NodeSelector
	} else if sparkutil.IsExecutorPod(pod) {
		nodeSelector = app.Spec.Executor.NodeSelector
	}

	if pod.Spec.NodeSelector == nil {
		pod.Spec.NodeSelector = make(map[string]string)
	}

	// The SparkApplication-level node selector applies to both the driver and the
	// executor pods, and is mutually exclusive with the podSpec-level one. It has to
	// be recorded in the PodSet template because RunWithPodSetsInfo flattens it into
	// the podSpec-level selectors and clears spec.nodeSelector, leaving the Workload
	// as the only place RestorePodSetsInfo can read the original selector back from.
	maps.Copy(pod.Spec.NodeSelector, app.Spec.NodeSelector)
	maps.Copy(pod.Spec.NodeSelector, nodeSelector)

	return nil
}

func addAffinity(pod *corev1.Pod, app *sparkv1beta2.SparkApplication) error {
	var affinity *corev1.Affinity
	if sparkutil.IsDriverPod(pod) {
		affinity = app.Spec.Driver.Affinity
	} else if sparkutil.IsExecutorPod(pod) {
		affinity = app.Spec.Executor.Affinity
	}
	if affinity == nil {
		return nil
	}
	pod.Spec.Affinity = affinity.DeepCopy()
	return nil
}

func addTolerations(pod *corev1.Pod, app *sparkv1beta2.SparkApplication) error {
	var tolerations []corev1.Toleration
	if sparkutil.IsDriverPod(pod) {
		tolerations = app.Spec.Driver.Tolerations
	} else if sparkutil.IsExecutorPod(pod) {
		tolerations = app.Spec.Executor.Tolerations
	}

	if pod.Spec.Tolerations == nil {
		pod.Spec.Tolerations = []corev1.Toleration{}
	}

	pod.Spec.Tolerations = append(pod.Spec.Tolerations, tolerations...)
	return nil
}

func addCPURequests(pod *corev1.Pod, app *sparkv1beta2.SparkApplication) error {
	i := findContainer(pod)
	if i < 0 {
		return fmt.Errorf("failed to add CPU requests as Spark container was not found in pod %s", pod.Name)
	}

	role, err := newSparkRoleConf(pod, app)
	if err != nil {
		return err
	}
	requestsQuantity, err := role.cpuRequest()
	if err != nil {
		return err
	}

	if pod.Spec.Containers[i].Resources.Requests == nil {
		pod.Spec.Containers[i].Resources.Requests = corev1.ResourceList{}
	}

	pod.Spec.Containers[i].Resources.Requests[corev1.ResourceCPU] = requestsQuantity
	return nil
}

func addCPULimit(pod *corev1.Pod, app *sparkv1beta2.SparkApplication) error {
	i := findContainer(pod)
	if i < 0 {
		return fmt.Errorf("failed to add CPU limit as Spark container was not found in pod %s", pod.Name)
	}

	var cpuLimit *string
	if sparkutil.IsDriverPod(pod) {
		cpuLimit = app.Spec.Driver.CoreLimit
	} else if sparkutil.IsExecutorPod(pod) {
		cpuLimit = app.Spec.Executor.CoreLimit
	}

	if cpuLimit == nil {
		return nil
	}

	// Convert CPU limit to a Kubernetes-style unit
	limitQuantity, err := resource.ParseQuantity(*cpuLimit)
	if err != nil {
		return fmt.Errorf("failed to parse CPU limit %s: %w", *cpuLimit, err)
	}

	if pod.Spec.Containers[i].Resources.Limits == nil {
		pod.Spec.Containers[i].Resources.Limits = corev1.ResourceList{}
	}

	// Apply the CPU limit to the container's resources
	pod.Spec.Containers[i].Resources.Limits[corev1.ResourceCPU] = limitQuantity
	return nil
}

// addMemoryRequests sets the memory that Spark will request for the Pod, which
// includes the memory overhead on top of spec.<role>.memory. Spark sets the
// memory limit to the same value; addMemoryLimit overrides it if
// spec.<role>.memoryLimit is set.
func addMemoryRequests(pod *corev1.Pod, app *sparkv1beta2.SparkApplication) error {
	i := findContainer(pod)
	if i < 0 {
		return fmt.Errorf("failed to add memory requests as Spark container was not found in pod %s", pod.Name)
	}

	role, err := newSparkRoleConf(pod, app)
	if err != nil {
		return err
	}
	requestsQuantity, err := role.memoryRequest()
	if err != nil {
		return err
	}

	if pod.Spec.Containers[i].Resources.Requests == nil {
		pod.Spec.Containers[i].Resources.Requests = corev1.ResourceList{}
	}
	if pod.Spec.Containers[i].Resources.Limits == nil {
		pod.Spec.Containers[i].Resources.Limits = corev1.ResourceList{}
	}

	pod.Spec.Containers[i].Resources.Requests[corev1.ResourceMemory] = requestsQuantity
	pod.Spec.Containers[i].Resources.Limits[corev1.ResourceMemory] = requestsQuantity
	return nil
}

func addMemoryLimit(pod *corev1.Pod, app *sparkv1beta2.SparkApplication) error {
	i := findContainer(pod)
	if i < 0 {
		return fmt.Errorf("failed to add memory limit as Spark container was not found in pod %s", pod.Name)
	}

	var memoryLimit *string
	if sparkutil.IsDriverPod(pod) {
		memoryLimit = app.Spec.Driver.MemoryLimit
	} else if sparkutil.IsExecutorPod(pod) {
		memoryLimit = app.Spec.Executor.MemoryLimit
	}

	if memoryLimit == nil {
		return nil
	}

	// Convert memory limit to a Kubernetes-style unit
	limitQuantity, err := resource.ParseQuantity(sparkutil.ConvertJavaMemoryStringToK8sMemoryString(*memoryLimit))
	if err != nil {
		return fmt.Errorf("failed to parse memory limit %s: %w", *memoryLimit, err)
	}

	if pod.Spec.Containers[i].Resources.Limits == nil {
		pod.Spec.Containers[i].Resources.Limits = corev1.ResourceList{}
	}

	// Apply the memory limit to the container's resources
	pod.Spec.Containers[i].Resources.Limits[corev1.ResourceMemory] = limitQuantity
	return nil
}

func addGPU(pod *corev1.Pod, app *sparkv1beta2.SparkApplication) error {
	var gpu *sparkv1beta2.GPUSpec
	if sparkutil.IsDriverPod(pod) {
		gpu = app.Spec.Driver.GPU
	}
	if sparkutil.IsExecutorPod(pod) {
		gpu = app.Spec.Executor.GPU
	}
	if gpu == nil {
		return nil
	}
	if gpu.Name == "" {
		return nil
	}
	if gpu.Quantity <= 0 {
		return nil
	}

	i := findContainer(pod)
	if i < 0 {
		return fmt.Errorf("failed to add GPU as Spark container was not found in pod %s", pod.Name)
	}
	if pod.Spec.Containers[i].Resources.Limits == nil {
		pod.Spec.Containers[i].Resources.Limits = make(corev1.ResourceList)
	}
	pod.Spec.Containers[i].Resources.Limits[corev1.ResourceName(gpu.Name)] = *resource.NewQuantity(gpu.Quantity, resource.DecimalSI)
	return nil
}
