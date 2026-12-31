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

package statefulset

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingjobs "sigs.k8s.io/kueue/pkg/util/testingjobs"
)

// StatefulSetWrapper wraps a StatefulSet.
type StatefulSetWrapper struct {
	appsv1.StatefulSet
}

// MakeStatefulSet creates a wrapper for a StatefulSet with a single container.
func MakeStatefulSet(name, ns string) *StatefulSetWrapper {
	labelValue := "default-pod"
	if name != "" {
		labelValue = fmt.Sprintf("%s-pod", name)
	}
	return &StatefulSetWrapper{appsv1.StatefulSet{
		Name:        name,
		Namespace:   ns,
		Annotations: make(map[string]string, 1),
		Spec: appsv1.StatefulSetSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app": labelValue,
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app": labelValue,
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:      "c",
							Image:     utiltestingjobs.TestDefaultContainerImage,
							Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{}},
						},
					},
					NodeSelector: map[string]string{},
				},
			},
		},
	}}
}

// Clone returns a deep copy of the StatefulSetWrapper.
func (ss *StatefulSetWrapper) Clone() *StatefulSetWrapper {
	return &StatefulSetWrapper{StatefulSet: *ss.DeepCopy()}
}

// Obj returns the inner StatefulSet.
func (ss *StatefulSetWrapper) Obj() *appsv1.StatefulSet {
	return &ss.StatefulSet
}

// Annotation sets the annotation of the StatefulSet
func (ss *StatefulSetWrapper) Annotation(k, v string) *StatefulSetWrapper {
	if ss.Annotations == nil {
		ss.Annotations = make(map[string]string, 1)
	}
	ss.Annotations[k] = v
	return ss
}

// Label sets the label of the StatefulSet
func (ss *StatefulSetWrapper) Label(k, v string) *StatefulSetWrapper {
	if ss.Labels == nil {
		ss.Labels = make(map[string]string)
	}
	ss.Labels[k] = v
	return ss
}

// Queue updates the queue name of the StatefulSet
func (ss *StatefulSetWrapper) Queue(q string) *StatefulSetWrapper {
	return ss.Label(controllerconstants.QueueLabel, q)
}

// PrebuiltWorkloadLabel updates PrebuiltWorkloadLabel of the StatefulSet
func (ss *StatefulSetWrapper) PrebuiltWorkloadLabel(prebuiltWorkload string) *StatefulSetWrapper {
	return ss.Label(controllerconstants.PrebuiltWorkloadLabel, prebuiltWorkload)
}

// PrebuiltWorkloadAnnotation updates PrebuiltWorkloadAnnotation of the StatefulSet
func (ss *StatefulSetWrapper) PrebuiltWorkloadAnnotation(prebuiltWorkload string) *StatefulSetWrapper {
	return ss.Annotation(controllerconstants.PrebuiltWorkloadAnnotation, prebuiltWorkload)
}

// Name updated the name of the StatefulSet
func (ss *StatefulSetWrapper) Name(n string) *StatefulSetWrapper {
	ss.ObjectMeta.Name = n
	return ss
}

// GenerateName sets the generateName of the StatefulSet.
func (ss *StatefulSetWrapper) GenerateName(prefix string) *StatefulSetWrapper {
	ss.ObjectMeta.GenerateName = prefix
	return ss
}

// UID updates the uid of the StatefulSet
func (ss *StatefulSetWrapper) UID(uid string) *StatefulSetWrapper {
	ss.ObjectMeta.UID = types.UID(uid)
	return ss
}

// OwnerReference adds a ownerReference to the StatefulSet.
func (ss *StatefulSetWrapper) OwnerReference(ownerName string, ownerGVK schema.GroupVersionKind) *StatefulSetWrapper {
	utiltesting.AppendOwnerReference(&ss.StatefulSet, ownerGVK, ownerName, ownerName, new(true), new(true))
	return ss
}

// OwnerReferenceWithUID adds a controller ownerReference with a custom UID.
func (ss *StatefulSetWrapper) OwnerReferenceWithUID(ownerName string, ownerGVK schema.GroupVersionKind, uid string) *StatefulSetWrapper {
	utiltesting.AppendOwnerReference(&ss.StatefulSet, ownerGVK, ownerName, uid, new(true), new(true))
	return ss
}

// OrdinalsStart sets the first ordinal of the StatefulSet Pods.
func (ss *StatefulSetWrapper) OrdinalsStart(start int32) *StatefulSetWrapper {
	ss.Spec.Ordinals = &appsv1.StatefulSetOrdinals{Start: start}
	return ss
}

// Template sets the template of the StatefulSet.
func (ss *StatefulSetWrapper) Template(template corev1.PodTemplateSpec) *StatefulSetWrapper {
	ss.Spec.Template = template
	return ss
}

// PodTemplateSpecLabel sets the label of the pod template spec of the StatefulSet
func (ss *StatefulSetWrapper) PodTemplateSpecLabel(k, v string) *StatefulSetWrapper {
	if ss.Spec.Template.Labels == nil {
		ss.Spec.Template.Labels = make(map[string]string, 1)
	}
	ss.Spec.Template.Labels[k] = v
	return ss
}

// PodTemplateAnnotation sets the annotation of the pod template
func (ss *StatefulSetWrapper) PodTemplateAnnotation(k, v string) *StatefulSetWrapper {
	if ss.Spec.Template.Annotations == nil {
		ss.Spec.Template.Annotations = make(map[string]string, 1)
	}
	ss.Spec.Template.Annotations[k] = v
	return ss
}

// PodTemplateSpecAnnotation sets the annotation of the pod template spec of the StatefulSet
func (ss *StatefulSetWrapper) PodTemplateSpecAnnotation(k, v string) *StatefulSetWrapper {
	if ss.Spec.Template.Annotations == nil {
		ss.Spec.Template.Annotations = make(map[string]string, 1)
	}
	ss.Spec.Template.Annotations[k] = v
	return ss
}

// PodTemplateSpecQueue updates the queue name of the pod template spec of the StatefulSet
func (ss *StatefulSetWrapper) PodTemplateSpecQueue(q string) *StatefulSetWrapper {
	return ss.PodTemplateSpecLabel(controllerconstants.QueueLabel, q)
}

func (ss *StatefulSetWrapper) PodTemplateManagedByKueue() *StatefulSetWrapper {
	return ss.PodTemplateSpecLabel(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue)
}

func (ss *StatefulSetWrapper) Replicas(r int32) *StatefulSetWrapper {
	ss.Spec.Replicas = &r
	return ss
}

func (ss *StatefulSetWrapper) StatusReplicas(r int32) *StatefulSetWrapper {
	ss.Status.Replicas = r
	return ss
}

func (ss *StatefulSetWrapper) ReadyReplicas(r int32) *StatefulSetWrapper {
	ss.Status.ReadyReplicas = r
	return ss
}

// Partition sets the rolling update partition of the StatefulSet.
func (ss *StatefulSetWrapper) Partition(partition int32) *StatefulSetWrapper {
	ss.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition}
	return ss
}

// Generation sets the generation of the StatefulSet.
func (ss *StatefulSetWrapper) Generation(generation int64) *StatefulSetWrapper {
	ss.ObjectMeta.Generation = generation
	return ss
}

func (ss *StatefulSetWrapper) CurrentRevision(currentRevision string) *StatefulSetWrapper {
	ss.Status.CurrentRevision = currentRevision
	return ss
}

func (ss *StatefulSetWrapper) UpdateRevision(updateRevision string) *StatefulSetWrapper {
	ss.Status.UpdateRevision = updateRevision
	return ss
}

func (ss *StatefulSetWrapper) PodTemplateSpecPodGroupNameLabel(
	ownerName string, ownerUID types.UID, ownerGVK schema.GroupVersionKind,
) *StatefulSetWrapper {
	gvk := jobframework.GetWorkloadNameForOwnerWithGVK(ownerName, ownerUID, ownerGVK)
	return ss.PodTemplateSpecLabel(podconstants.GroupNameLabel, gvk)
}

func (ss *StatefulSetWrapper) PodTemplateSpecPodGroupTotalCountAnnotation(replicas int32) *StatefulSetWrapper {
	return ss.PodTemplateSpecAnnotation(podconstants.GroupTotalCountAnnotation, fmt.Sprint(replicas))
}

func (ss *StatefulSetWrapper) PodTemplateSpecPodGroupFastAdmissionAnnotation() *StatefulSetWrapper {
	return ss.PodTemplateSpecAnnotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue)
}

func (ss *StatefulSetWrapper) PodTemplateSpecPodGroupServingAnnotation() *StatefulSetWrapper {
	return ss.PodTemplateSpecAnnotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue)
}

func (ss *StatefulSetWrapper) PodTemplateSpecPodGroupPodIndexLabelAnnotation(labelName string) *StatefulSetWrapper {
	return ss.PodTemplateSpecAnnotation(kueue.PodGroupPodIndexLabelAnnotation, labelName)
}

func (ss *StatefulSetWrapper) Image(image string, args []string) *StatefulSetWrapper {
	ss.Spec.Template.Spec.Containers[0].Image = image
	ss.Spec.Template.Spec.Containers[0].Args = args
	return ss
}

// Request adds a resource request to the default container.
func (ss *StatefulSetWrapper) Request(r corev1.ResourceName, v string) *StatefulSetWrapper {
	if ss.Spec.Template.Spec.Containers[0].Resources.Requests == nil {
		ss.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{}
	}
	ss.Spec.Template.Spec.Containers[0].Resources.Requests[r] = resource.MustParse(v)
	return ss
}

// Limit adds a resource limit to the default container.
func (ss *StatefulSetWrapper) Limit(r corev1.ResourceName, v string) *StatefulSetWrapper {
	if ss.Spec.Template.Spec.Containers[0].Resources.Limits == nil {
		ss.Spec.Template.Spec.Containers[0].Resources.Limits = corev1.ResourceList{}
	}
	ss.Spec.Template.Spec.Containers[0].Resources.Limits[r] = resource.MustParse(v)
	return ss
}

// PodLevelRequest adds a pod-level resource request to the pod template spec.
func (ss *StatefulSetWrapper) PodLevelRequest(r corev1.ResourceName, v string) *StatefulSetWrapper {
	podSpec := &ss.Spec.Template.Spec
	if podSpec.Resources == nil {
		podSpec.Resources = &corev1.ResourceRequirements{}
	}
	if podSpec.Resources.Requests == nil {
		podSpec.Resources.Requests = corev1.ResourceList{}
	}
	podSpec.Resources.Requests[r] = resource.MustParse(v)
	return ss
}

// PodLevelLimit adds a pod-level resource limit to the pod template spec.
func (ss *StatefulSetWrapper) PodLevelLimit(r corev1.ResourceName, v string) *StatefulSetWrapper {
	podSpec := &ss.Spec.Template.Spec
	if podSpec.Resources == nil {
		podSpec.Resources = &corev1.ResourceRequirements{}
	}
	if podSpec.Resources.Limits == nil {
		podSpec.Resources.Limits = corev1.ResourceList{}
	}
	podSpec.Resources.Limits[r] = resource.MustParse(v)
	return ss
}

// RequestAndLimit adds a resource request and limit to the default container.
func (ss *StatefulSetWrapper) RequestAndLimit(r corev1.ResourceName, v string) *StatefulSetWrapper {
	return ss.Request(r, v).Limit(r, v)
}

// Volume adds a volume to the pod template.
func (ss *StatefulSetWrapper) Volume(v corev1.Volume) *StatefulSetWrapper {
	ss.Spec.Template.Spec.Volumes = append(ss.Spec.Template.Spec.Volumes, v)
	return ss
}

// VolumeMount adds a volume mount to the default container.
func (ss *StatefulSetWrapper) VolumeMount(m corev1.VolumeMount) *StatefulSetWrapper {
	ss.Spec.Template.Spec.Containers[0].VolumeMounts = append(ss.Spec.Template.Spec.Containers[0].VolumeMounts, m)
	return ss
}

// VolumeDevice adds a volume device to the default container.
func (ss *StatefulSetWrapper) VolumeDevice(d corev1.VolumeDevice) *StatefulSetWrapper {
	ss.Spec.Template.Spec.Containers[0].VolumeDevices = append(ss.Spec.Template.Spec.Containers[0].VolumeDevices, d)
	return ss
}

// VolumeClaimTemplate adds a volume claim template.
func (ss *StatefulSetWrapper) VolumeClaimTemplate(pvc corev1.PersistentVolumeClaim) *StatefulSetWrapper {
	ss.Spec.VolumeClaimTemplates = append(ss.Spec.VolumeClaimTemplates, pvc)
	return ss
}

// InitContainer adds an init container to the pod template spec.
func (ss *StatefulSetWrapper) InitContainer(c corev1.Container) *StatefulSetWrapper {
	ss.Spec.Template.Spec.InitContainers = append(ss.Spec.Template.Spec.InitContainers, *c.DeepCopy())
	return ss
}

// TerminationGracePeriod sets terminationGracePeriodSeconds for the pod object
func (ss *StatefulSetWrapper) TerminationGracePeriod(seconds int64) *StatefulSetWrapper {
	ss.Spec.Template.Spec.TerminationGracePeriodSeconds = &seconds
	return ss
}

// ReadinessProbe sets the readiness probe of the default container.
func (ss *StatefulSetWrapper) ReadinessProbe(probe *corev1.Probe) *StatefulSetWrapper {
	ss.Spec.Template.Spec.Containers[0].ReadinessProbe = probe
	return ss
}

// WorkloadPriorityClass sets workloadpriorityclass.
func (ss *StatefulSetWrapper) WorkloadPriorityClass(wpc string) *StatefulSetWrapper {
	return ss.Label(controllerconstants.WorkloadPriorityClassLabel, wpc)
}
