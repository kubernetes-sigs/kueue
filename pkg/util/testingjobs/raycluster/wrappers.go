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
	"fmt"
	"time"

	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/kueue/pkg/controller/constants"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
)

// MakeWorkerGroups returns count worker groups with distinct group names.
// It is a helper for tests that need to exceed the per-Workload podSet limit.
func MakeWorkerGroups(count int) []rayv1.WorkerGroupSpec {
	groups := make([]rayv1.WorkerGroupSpec, count)
	for i := range groups {
		groups[i] = rayv1.WorkerGroupSpec{GroupName: fmt.Sprintf("workers-%d", i)}
	}
	return groups
}

// WorkerGroupWrapper wraps a RayCluster worker group spec, for tests that need more than
// the single default group the ClusterWrapper and ServiceWrapper setters address.
type WorkerGroupWrapper struct{ rayv1.WorkerGroupSpec }

// MakeWorkerGroup creates a wrapper for a worker group with the given name and replicas.
func MakeWorkerGroup(name string, replicas int32) *WorkerGroupWrapper {
	return &WorkerGroupWrapper{rayv1.WorkerGroupSpec{
		GroupName:      name,
		Replicas:       new(replicas),
		MinReplicas:    new(int32(0)),
		MaxReplicas:    new(int32(10)),
		RayStartParams: map[string]string{},
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				NodeSelector: map[string]string{},
				Containers: []corev1.Container{
					{
						Name:    "worker-container",
						Command: []string{},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{},
							Limits:   corev1.ResourceList{},
						},
					},
				},
			},
		},
	}}
}

// Obj returns the inner WorkerGroupSpec.
func (w *WorkerGroupWrapper) Obj() *rayv1.WorkerGroupSpec {
	return &w.WorkerGroupSpec
}

// MinReplicas sets the group's minReplicas.
func (w *WorkerGroupWrapper) MinReplicas(replicas int32) *WorkerGroupWrapper {
	w.WorkerGroupSpec.MinReplicas = new(replicas)
	return w
}

// MaxReplicas sets the group's maxReplicas.
func (w *WorkerGroupWrapper) MaxReplicas(replicas int32) *WorkerGroupWrapper {
	w.WorkerGroupSpec.MaxReplicas = new(replicas)
	return w
}

// Request adds a resource request to the group's default container.
func (w *WorkerGroupWrapper) Request(r corev1.ResourceName, v string) *WorkerGroupWrapper {
	w.Template.Spec.Containers[0].Resources.Requests[r] = resource.MustParse(v)
	return w
}

// NodeSelector adds a node selector to the group's pod template.
func (w *WorkerGroupWrapper) NodeSelector(key, value string) *WorkerGroupWrapper {
	w.Template.Spec.NodeSelector[key] = value
	return w
}

// NumOfHosts sets the group's numOfHosts.
func (w *WorkerGroupWrapper) NumOfHosts(numOfHosts int32) *WorkerGroupWrapper {
	w.WorkerGroupSpec.NumOfHosts = numOfHosts
	return w
}

// PodAnnotation sets an annotation on the group's pod template.
func (w *WorkerGroupWrapper) PodAnnotation(key, value string) *WorkerGroupWrapper {
	if w.Template.Annotations == nil {
		w.Template.Annotations = make(map[string]string)
	}
	w.Template.Annotations[key] = value
	return w
}

// SchedulingGate adds a scheduling gate to the group's pod template.
func (w *WorkerGroupWrapper) SchedulingGate(name string) *WorkerGroupWrapper {
	w.Template.Spec.SchedulingGates = append(w.Template.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: name})
	return w
}

// ClusterWrapper wraps a RayCluster.
type ClusterWrapper struct{ rayv1.RayCluster }

// MakeCluster creates a wrapper for rayCluster
func MakeCluster(name, ns string) *ClusterWrapper {
	return &ClusterWrapper{rayv1.RayCluster{
		Name:        name,
		Namespace:   ns,
		Annotations: make(map[string]string, 1),
		Spec: rayv1.RayClusterSpec{
			RayVersion: utiltesting.TestRayVersion(),
			HeadGroupSpec: rayv1.HeadGroupSpec{
				RayStartParams: map[string]string{},
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						NodeSelector: map[string]string{},
						Containers: []corev1.Container{
							{
								Name:    "head-container",
								Command: []string{},
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{},
									Limits:   corev1.ResourceList{},
								},
							},
						},
					},
				},
			},
			WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
				{
					GroupName:      "workers-group-0",
					Replicas:       new(int32(1)),
					MinReplicas:    new(int32(0)),
					MaxReplicas:    new(int32(10)),
					RayStartParams: map[string]string{},
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							NodeSelector: map[string]string{},
							Containers: []corev1.Container{
								{
									Name:    "worker-container",
									Command: []string{},
									Resources: corev1.ResourceRequirements{
										Requests: corev1.ResourceList{},
										Limits:   corev1.ResourceList{},
									},
								},
							},
						},
					},
				},
			},
			Suspend: new(true),
		},
	}}
}

// NodeSelectorHeadGroup adds a node selector to the job's head.
func (j *ClusterWrapper) NodeSelectorHeadGroup(k, v string) *ClusterWrapper {
	j.Spec.HeadGroupSpec.Template.Spec.NodeSelector[k] = v
	return j
}

// Obj returns the inner Job.
func (j *ClusterWrapper) Obj() *rayv1.RayCluster {
	return &j.RayCluster
}

// Suspend updates the suspend status of the job
func (j *ClusterWrapper) Suspend(s bool) *ClusterWrapper {
	j.Spec.Suspend = &s
	return j
}

func (j *ClusterWrapper) RequestWorkerGroup(name corev1.ResourceName, quantity string) *ClusterWrapper {
	c := &j.Spec.WorkerGroupSpecs[0].Template.Spec.Containers[0]
	if c.Resources.Requests == nil {
		c.Resources.Requests = corev1.ResourceList{name: resource.MustParse(quantity)}
	} else {
		c.Resources.Requests[name] = resource.MustParse(quantity)
	}
	return j
}

func (j *ClusterWrapper) RequestHead(name corev1.ResourceName, quantity string) *ClusterWrapper {
	c := &j.Spec.HeadGroupSpec.Template.Spec.Containers[0]
	if c.Resources.Requests == nil {
		c.Resources.Requests = corev1.ResourceList{name: resource.MustParse(quantity)}
	} else {
		c.Resources.Requests[name] = resource.MustParse(quantity)
	}
	return j
}

// Queue updates the queue name of the job
func (j *ClusterWrapper) Queue(queue string) *ClusterWrapper {
	if j.Labels == nil {
		j.Labels = make(map[string]string)
	}
	j.Labels[constants.QueueLabel] = queue
	return j
}

// PrebuiltWorkloadLabel updates PrebuiltWorkloadLabel of the job
func (j *ClusterWrapper) PrebuiltWorkloadLabel(prebuiltWorkload string) *ClusterWrapper {
	return j.Label(constants.PrebuiltWorkloadLabel, prebuiltWorkload)
}

// PrebuiltWorkloadAnnotation updates PrebuiltWorkloadAnnotation of the job
func (j *ClusterWrapper) PrebuiltWorkloadAnnotation(prebuiltWorkload string) *ClusterWrapper {
	return j.SetAnnotation(constants.PrebuiltWorkloadAnnotation, prebuiltWorkload)
}

func (j *ClusterWrapper) SetAnnotation(key, content string) *ClusterWrapper {
	if j.Annotations == nil {
		j.Annotations = make(map[string]string, 1)
	}
	j.Annotations[key] = content
	return j
}

// UID updates the uid of the RayCluster.
func (j *ClusterWrapper) UID(uid string) *ClusterWrapper {
	j.ObjectMeta.UID = types.UID(uid)
	return j
}

// OwnerReferenceWithUID adds a controller ownerReference with a custom UID.
func (j *ClusterWrapper) OwnerReferenceWithUID(ownerName string, ownerGVK schema.GroupVersionKind, uid string) *ClusterWrapper {
	utiltesting.AppendOwnerReference(&j.RayCluster, ownerGVK, ownerName, uid, new(true), new(true))
	return j
}

// DeletionTimestamp sets the deletionTimestamp of the RayCluster.
func (j *ClusterWrapper) DeletionTimestamp(t time.Time) *ClusterWrapper {
	j.ObjectMeta.DeletionTimestamp = &metav1.Time{Time: t}
	return j
}

// Finalizers sets the finalizers of the RayCluster.
func (j *ClusterWrapper) Finalizers(finalizers ...string) *ClusterWrapper {
	j.ObjectMeta.Finalizers = finalizers
	return j
}

// Generation updates the generation of the RayCluster.
func (j *ClusterWrapper) Generation(generation int64) *ClusterWrapper {
	j.ObjectMeta.Generation = generation
	return j
}

// Clone returns deep copy of the Job.
func (j *ClusterWrapper) Clone() *ClusterWrapper {
	return &ClusterWrapper{RayCluster: *j.DeepCopy()}
}

func (j *ClusterWrapper) WithEnableAutoscaling(value *bool) *ClusterWrapper {
	j.Spec.EnableInTreeAutoscaling = value
	return j
}

// SchedulingGate adds a scheduling gate to the head group and every worker group template.
func (j *ClusterWrapper) SchedulingGate(name string) *ClusterWrapper {
	gate := corev1.PodSchedulingGate{Name: name}
	j.Spec.HeadGroupSpec.Template.Spec.SchedulingGates = append(j.Spec.HeadGroupSpec.Template.Spec.SchedulingGates, gate)
	for i := range j.Spec.WorkerGroupSpecs {
		wgs := &j.Spec.WorkerGroupSpecs[i]
		wgs.Template.Spec.SchedulingGates = append(wgs.Template.Spec.SchedulingGates, gate)
	}
	return j
}

// OwnerReferenceWithUID adds a controller ownerReference with the given UID to the RayCluster.
func (j *ClusterWrapper) OwnerReferenceWithUID(ownerName string, ownerGVK schema.GroupVersionKind, uid string) *ClusterWrapper {
	utiltesting.AppendOwnerReference(&j.RayCluster, ownerGVK, ownerName, uid, new(true), new(true))
	return j
}

func (j *ClusterWrapper) WithAutoscalerOptions(value *rayv1.AutoscalerOptions) *ClusterWrapper {
	j.Spec.AutoscalerOptions = value
	return j
}

func (j *ClusterWrapper) WithHistoryServerOptions(value *rayv1.HistoryServerOptions) *ClusterWrapper {
	j.Spec.HistoryServerOptions = value
	return j
}

func (j *ClusterWrapper) ScaleFirstWorkerGroup(replicas int32) *ClusterWrapper {
	j.Spec.WorkerGroupSpecs[0].Replicas = &replicas
	return j
}

// FirstWorkerGroupReplicas pins replicas, minReplicas and maxReplicas of the first worker group.
func (j *ClusterWrapper) FirstWorkerGroupReplicas(replicas, minReplicas, maxReplicas int32) *ClusterWrapper {
	wgs := &j.Spec.WorkerGroupSpecs[0]
	wgs.Replicas = new(replicas)
	wgs.MinReplicas = new(minReplicas)
	wgs.MaxReplicas = new(maxReplicas)
	return j
}

func (j *ClusterWrapper) WithWorkerGroups(workers ...rayv1.WorkerGroupSpec) *ClusterWrapper {
	j.Spec.WorkerGroupSpecs = workers
	return j
}

func (j *ClusterWrapper) WithHeadGroupSpec(value rayv1.HeadGroupSpec) *ClusterWrapper {
	j.Spec.HeadGroupSpec = value
	return j
}

func (j *ClusterWrapper) WithPriorityClassName(value string) *ClusterWrapper {
	j.Spec.HeadGroupSpec.Template.Spec.PriorityClassName = value
	return j
}

func (j *ClusterWrapper) WithWorkerPriorityClassName(value string) *ClusterWrapper {
	j.Spec.WorkerGroupSpecs[0].Template.Spec.PriorityClassName = value
	return j
}

func (j *ClusterWrapper) WithNumOfHosts(groupName string, value int32) *ClusterWrapper {
	for index, group := range j.Spec.WorkerGroupSpecs {
		if group.GroupName == groupName {
			j.Spec.WorkerGroupSpecs[index].NumOfHosts = value
		}
	}
	return j
}

// WorkloadPriorityClass updates job workloadpriorityclass.
func (j *ClusterWrapper) WorkloadPriorityClass(wpc string) *ClusterWrapper {
	if j.Labels == nil {
		j.Labels = make(map[string]string)
	}
	j.Labels[constants.WorkloadPriorityClassLabel] = wpc
	return j
}

// Label sets the label key and value
func (j *ClusterWrapper) Label(key, value string) *ClusterWrapper {
	if j.Labels == nil {
		j.Labels = make(map[string]string)
	}
	j.Labels[key] = value
	return j
}

// NodeLabel sets the label key and value for specific RayNodeType
func (j *ClusterWrapper) NodeLabel(rayType rayv1.RayNodeType, key, value string) *ClusterWrapper {
	switch rayType {
	case rayv1.HeadNode:
		if j.Spec.HeadGroupSpec.Template.Labels == nil {
			j.Spec.HeadGroupSpec.Template.Labels = make(map[string]string)
		}
		j.Spec.HeadGroupSpec.Template.Labels[key] = value
	case rayv1.WorkerNode:
		if j.Spec.WorkerGroupSpecs[0].Template.Labels == nil {
			j.Spec.WorkerGroupSpecs[0].Template.Labels = make(map[string]string)
		}
		j.Spec.WorkerGroupSpecs[0].Template.Labels[key] = value
	}
	return j
}

// NodeAnnotation sets the annotation key and value for specific RayNodeType
func (j *ClusterWrapper) NodeAnnotation(rayType rayv1.RayNodeType, key, value string) *ClusterWrapper {
	switch rayType {
	case rayv1.HeadNode:
		if j.Spec.HeadGroupSpec.Template.Annotations == nil {
			j.Spec.HeadGroupSpec.Template.Annotations = make(map[string]string)
		}
		j.Spec.HeadGroupSpec.Template.Annotations[key] = value
	case rayv1.WorkerNode:
		if j.Spec.WorkerGroupSpecs[0].Template.Annotations == nil {
			j.Spec.WorkerGroupSpecs[0].Template.Annotations = make(map[string]string)
		}
		j.Spec.WorkerGroupSpecs[0].Template.Annotations[key] = value
	}
	return j
}

// StatusConditions adds a condition
func (j *ClusterWrapper) StatusConditions(c metav1.Condition) *ClusterWrapper {
	j.Status.Conditions = append(j.Status.Conditions, c)
	return j
}

// ManagedBy adds a managedby.
func (j *ClusterWrapper) ManagedBy(c string) *ClusterWrapper {
	j.Spec.ManagedBy = &c
	return j
}

// Request adds a resource request to the default container.
func (j *ClusterWrapper) Request(rayType rayv1.RayNodeType, r corev1.ResourceName, v string) *ClusterWrapper {
	switch rayType {
	case rayv1.HeadNode:
		j.Spec.HeadGroupSpec.Template.Spec.Containers[0].Resources.Requests[r] = resource.MustParse(v)
	case rayv1.WorkerNode:
		j.Spec.WorkerGroupSpecs[0].Template.Spec.Containers[0].Resources.Requests[r] = resource.MustParse(v)
	}
	return j
}

// Limit adds a resource limit to the default container.
func (j *ClusterWrapper) Limit(rayType rayv1.RayNodeType, r corev1.ResourceName, v string) *ClusterWrapper {
	switch rayType {
	case rayv1.HeadNode:
		j.Spec.HeadGroupSpec.Template.Spec.Containers[0].Resources.Limits[r] = resource.MustParse(v)
	case rayv1.WorkerNode:
		j.Spec.WorkerGroupSpecs[0].Template.Spec.Containers[0].Resources.Limits[r] = resource.MustParse(v)
	}
	return j
}

// RequestAndLimit adds a resource request and limit to the default container.
func (j *ClusterWrapper) RequestAndLimit(rayType rayv1.RayNodeType, r corev1.ResourceName, v string) *ClusterWrapper {
	return j.Request(rayType, r, v).Limit(rayType, r, v)
}

func (j *ClusterWrapper) Image(rayType rayv1.RayNodeType, image string, args []string) *ClusterWrapper {
	switch rayType {
	case rayv1.HeadNode:
		j.Spec.HeadGroupSpec.Template.Spec.Containers[0].Image = image
		j.Spec.HeadGroupSpec.Template.Spec.Containers[0].Args = args
	case rayv1.WorkerNode:
		j.Spec.WorkerGroupSpecs[0].Template.Spec.Containers[0].Image = image
		j.Spec.WorkerGroupSpecs[0].Template.Spec.Containers[0].Args = args
	}
	return j
}

func (j *ClusterWrapper) RayVersion(rv string) *ClusterWrapper {
	j.Spec.RayVersion = rv
	return j
}

// RayStartParam sets a Ray start param for the specified ray node type.
func (j *ClusterWrapper) RayStartParam(rayType rayv1.RayNodeType, key, value string) *ClusterWrapper {
	switch rayType {
	case rayv1.HeadNode:
		j.Spec.HeadGroupSpec.RayStartParams[key] = value
	case rayv1.WorkerNode:
		j.Spec.WorkerGroupSpecs[0].RayStartParams[key] = value
	default:
		panic(fmt.Sprintf("unsupported RayNodeType: %v", rayType))
	}
	return j
}

func (j *ClusterWrapper) TerminationGracePeriod(seconds int64) *ClusterWrapper {
	j.Spec.HeadGroupSpec.Template.Spec.TerminationGracePeriodSeconds = new(seconds)
	for i := range j.Spec.WorkerGroupSpecs {
		j.Spec.WorkerGroupSpecs[i].Template.Spec.TerminationGracePeriodSeconds = new(seconds)
	}
	return j
}
