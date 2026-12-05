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

package pod

import (
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	kfmpi "github.com/kubeflow/mpi-operator/pkg/apis/kubeflow/v2beta1"
	kftraining "github.com/kubeflow/training-operator/pkg/apis/kubeflow.org/v1"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	kubeflowjobs "sigs.k8s.io/kueue/pkg/controller/jobs/kubeflow/jobs"
	"sigs.k8s.io/kueue/pkg/controller/jobs/mpijob"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobs/raycluster"
	"sigs.k8s.io/kueue/pkg/features"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingmpijob "sigs.k8s.io/kueue/pkg/util/testingjobs/mpijob"
	"sigs.k8s.io/kueue/pkg/util/testingjobs/paddlejob"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	testingpytorchjob "sigs.k8s.io/kueue/pkg/util/testingjobs/pytorchjob"
	testingtfjob "sigs.k8s.io/kueue/pkg/util/testingjobs/tfjob"
	testingxgboostjob "sigs.k8s.io/kueue/pkg/util/testingjobs/xgboostjob"
)

func TestDefault(t *testing.T) {
	defaultNamespace := utiltesting.MakeNamespaceWrapper("test-ns").Label(corev1.LabelMetadataName, "test-ns").Obj()
	defaultNamespaceSelector := utiltestingapi.MakeManagedJobsNamespaceSelector().MatchExpressions(
		utiltestingapi.MakeMatchExpression().
			Key(corev1.LabelMetadataName).
			Operator(metav1.LabelSelectorOpNotIn).
			Values("kube-system").
			Obj(),
	).Obj()
	defaultPodSelector := &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      corev1.LabelMetadataName,
				Operator: metav1.LabelSelectorOpNotIn,
				Values:   []string{"kube-system"},
			},
		},
	}
	defaultManagedJobsNamespaceSelector, err := metav1.LabelSelectorAsSelector(defaultNamespaceSelector)
	if err != nil {
		t.Fatalf("failed to parse namespace selector")
	}

	testCases := map[string]struct {
		featureGates                 map[featuregate.Feature]bool
		initObjects                  []client.Object
		pod                          *corev1.Pod
		defaultLqExist               bool
		manageJobsWithoutQueueName   bool
		managedJobsNamespaceSelector labels.Selector
		namespaceSelector            *metav1.LabelSelector
		podSelector                  *metav1.LabelSelector
		enableIntegrations           []string
		want                         *corev1.Pod
		wantErr                      error
	}{
		"pod with suspend by parent annotation should skip finalizer": {
			initObjects: []client.Object{defaultNamespace},
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				SuspendedByParent("test").
				Queue("test-queue").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				SuspendedByParent("test").
				Queue("test-queue").
				KueueSchedulingGate().
				TopologySchedulingGate().
				RoleHash("a9f06f3a").
				Obj(),
		},
		"pod with queue nil ns selector": {
			initObjects: []client.Object{defaultNamespace},
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				ManagedByKueueLabel().
				KueueSchedulingGate().
				TopologySchedulingGate().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				Obj(),
		},
		"pod with queue matching ns selector": {
			initObjects: []client.Object{defaultNamespace},
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				Obj(),
			namespaceSelector: defaultNamespaceSelector,
			podSelector:       &metav1.LabelSelector{},
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				ManagedByKueueLabel().
				KueueSchedulingGate().
				TopologySchedulingGate().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				Obj(),
		},
		"pod without queue matching ns selector manage jobs without queue name": {
			initObjects: []client.Object{defaultNamespace},
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Obj(),
			manageJobsWithoutQueueName: true,
			namespaceSelector:          defaultNamespaceSelector,
			podSelector:                &metav1.LabelSelector{},
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				ManagedByKueueLabel().
				KueueSchedulingGate().
				TopologySchedulingGate().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				Obj(),
		},
		"pod with owner managed by kueue (Job) while not enabled": {
			initObjects: []client.Object{
				defaultNamespace,
				testingjob.MakeJob("parent-job", defaultNamespace.Name).UID("parent-job").Queue("test-queue").Obj(),
			},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference("parent-job", batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				ManagedByKueueLabel().
				KueueSchedulingGate().
				TopologySchedulingGate().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				OwnerReference("parent-job", batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
		},
		"pod with owner managed by kueue (Job)": {
			initObjects: []client.Object{
				defaultNamespace,
				testingjob.MakeJob("parent-job", defaultNamespace.Name).UID("parent-job").Queue("test-queue").Obj(),
			},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference("parent-job", batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
			enableIntegrations: []string{"batch/job"},
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference("parent-job", batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
		},
		"pod with ownerReference to a missing parent while not terminating (cache lag, should error)": {
			initObjects:       []client.Object{defaultNamespace},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference("deleted-parent-job", batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
			enableIntegrations: []string{"batch/job"},
			wantErr:            jobframework.ErrWorkloadOwnerNotFound,
		},
		"pod with owner managed by kueue (RayCluster)": {
			initObjects: []client.Object{
				defaultNamespace,
				&rayv1.RayCluster{
					UID:       types.UID("parent-ray-cluster"),
					Name:      "parent-ray-cluster",
					Namespace: defaultNamespace.Name,
					Labels: map[string]string{
						constants.QueueLabel: "test-queue",
					},
				},
			},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference("parent-ray-cluster", rayv1.GroupVersion.WithKind("RayCluster")).
				Obj(),
			enableIntegrations: []string{"ray.io/raycluster"},
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference("parent-ray-cluster", rayv1.GroupVersion.WithKind("RayCluster")).
				Obj(),
		},
		"pod with owner managed by kueue (MPIJob)": {
			initObjects: []client.Object{
				defaultNamespace,
				testingmpijob.MakeMPIJob("parent-mpi-job", defaultNamespace.Name).UID("parent-mpi-job").Queue("test-queue").Obj(),
			},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference(
					"parent-mpi-job",
					schema.GroupVersionKind{Group: "kubeflow.org", Version: "v2beta1", Kind: "MPIJob"},
				).
				Obj(),
			enableIntegrations: []string{"kubeflow.org/mpijob"},
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference(
					"parent-mpi-job",
					schema.GroupVersionKind{Group: "kubeflow.org", Version: "v2beta1", Kind: "MPIJob"},
				).
				Obj(),
		},
		"pod with owner managed by kueue (PyTorchJob)": {
			initObjects: []client.Object{
				defaultNamespace,
				testingpytorchjob.MakePyTorchJob("parent-pytorch-job", defaultNamespace.Name).UID("parent-pytorch-job").Queue("test-queue").Obj(),
			},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference(
					"parent-pytorch-job",
					schema.GroupVersionKind{Group: "kubeflow.org", Version: "v1", Kind: "PyTorchJob"},
				).
				Obj(),
			enableIntegrations: []string{"kubeflow.org/pytorchjob"},
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference(
					"parent-pytorch-job",
					schema.GroupVersionKind{Group: "kubeflow.org", Version: "v1", Kind: "PyTorchJob"},
				).
				Obj(),
		},
		"pod with owner managed by kueue (TFJob)": {
			initObjects: []client.Object{
				defaultNamespace,
				testingtfjob.MakeTFJob("parent-tf-job", defaultNamespace.Name).UID("parent-tf-job").Queue("test-queue").Obj(),
			},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference(
					"parent-tf-job",
					schema.GroupVersionKind{Group: "kubeflow.org", Version: "v1", Kind: "TFJob"},
				).
				Obj(),
			enableIntegrations: []string{"kubeflow.org/tfjob"},
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference(
					"parent-tf-job",
					schema.GroupVersionKind{Group: "kubeflow.org", Version: "v1", Kind: "TFJob"},
				).
				Obj(),
		},
		"pod with owner managed by kueue (XGBoostJob)": {
			initObjects: []client.Object{
				defaultNamespace,
				testingxgboostjob.MakeXGBoostJob("parent-xgboost-job", defaultNamespace.Name).UID("parent-xgboost-job").Queue("test-queue").Obj(),
			},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference(
					"parent-xgboost-job",
					schema.GroupVersionKind{Group: "kubeflow.org", Version: "v1", Kind: "XGBoostJob"},
				).
				Obj(),
			enableIntegrations: []string{"kubeflow.org/xgboostjob"},
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference(
					"parent-xgboost-job",
					schema.GroupVersionKind{Group: "kubeflow.org", Version: "v1", Kind: "XGBoostJob"},
				).
				Obj(),
		},
		"pod with owner managed by kueue (PaddleJob)": {
			initObjects: []client.Object{
				defaultNamespace,
				paddlejob.MakePaddleJob("parent-paddle-job", defaultNamespace.Name).UID("parent-paddle-job").Queue("test-queue").Obj(),
			},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference(
					"parent-paddle-job",
					schema.GroupVersionKind{Group: "kubeflow.org", Version: "v1", Kind: "PaddleJob"},
				).
				Obj(),
			enableIntegrations: []string{"kubeflow.org/paddlejob"},
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				OwnerReference(
					"parent-paddle-job",
					schema.GroupVersionKind{Group: "kubeflow.org", Version: "v1", Kind: "PaddleJob"},
				).
				Obj(),
		},
		"pod with a group name label, but without group total count label": {
			initObjects:       []client.Object{defaultNamespace},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				GroupNameLabel("test-group").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				GroupNameLabel("test-group").
				RoleHash("a9f06f3a").
				ManagedByKueueLabel().
				KueueSchedulingGate().
				TopologySchedulingGate().
				KueueFinalizer().
				Obj(),
		},
		"pod with a group name label": {
			initObjects:       []client.Object{defaultNamespace},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				GroupNameLabel("test-group").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				GroupNameLabel("test-group").
				RoleHash("a9f06f3a").
				ManagedByKueueLabel().
				KueueSchedulingGate().
				TopologySchedulingGate().
				KueueFinalizer().
				Obj(),
		},
		"pod with TAS": {
			initObjects:       []client.Object{defaultNamespace},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				ManagedByKueueLabel().
				KueueFinalizer().
				RoleHash("a9f06f3a").
				KueueSchedulingGate().
				TopologySchedulingGate().
				Obj(),
		},
		"pod with TAS and PodGroupPodIndexLabelAnnotation": {
			initObjects:       []client.Object{defaultNamespace},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				Label("test-label", "1").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Label("test-label", "1").
				Label(kueue.PodGroupPodIndexLabel, "1").
				ManagedByKueueLabel().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				KueueSchedulingGate().
				TopologySchedulingGate().
				Obj(),
		},
		"pod with PodGroupPodIndexLabelAnnotation when TAS disabled": {
			featureGates:      map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
			initObjects:       []client.Object{defaultNamespace},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				Label("test-label", "1").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Label("test-label", "1").
				ManagedByKueueLabel().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				KueueSchedulingGate().
				Obj(),
		},
		"pod group with TAS and PodGroupPodIndexLabelAnnotation naming an index within the group": {
			initObjects:       []client.Object{defaultNamespace},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Label("test-label", "1").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Label("test-label", "1").
				Label(kueue.PodGroupPodIndexLabel, "1").
				ManagedByKueueLabel().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				KueueSchedulingGate().
				TopologySchedulingGate().
				Obj(),
		},
		"pod group with TAS and PodGroupPodIndexLabelAnnotation naming an index outside the group": {
			initObjects:       []client.Object{defaultNamespace},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Label("test-label", "2").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Label("test-label", "2").
				ManagedByKueueLabel().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				KueueSchedulingGate().
				TopologySchedulingGate().
				Obj(),
		},
		"pod with TAS and PodGroupPodIndexLabelAnnotation naming a label that holds no index": {
			initObjects:       []client.Object{defaultNamespace},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				Label("test-label", "test-value").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Label("test-label", "test-value").
				ManagedByKueueLabel().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				KueueSchedulingGate().
				TopologySchedulingGate().
				Obj(),
		},
		"pod with TAS and PodGroupPodIndexLabelAnnotation naming an absent label": {
			initObjects:       []client.Object{defaultNamespace},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				ManagedByKueueLabel().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				KueueSchedulingGate().
				TopologySchedulingGate().
				Obj(),
		},
		"pod with TAS and PodGroupPodIndexLabelAnnotation naming a label with an empty value": {
			initObjects:       []client.Object{defaultNamespace},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				Label("test-label", "").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("test-queue").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Label("test-label", "").
				ManagedByKueueLabel().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				KueueSchedulingGate().
				TopologySchedulingGate().
				Obj(),
		},
		"pod with TAS and PodGroupPodIndexLabelAnnotation carrying no labels at all": {
			initObjects: []client.Object{defaultNamespace},
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				SuspendedByParent("test").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				SuspendedByParent("test").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "block").
				RoleHash("a9f06f3a").
				KueueSchedulingGate().
				TopologySchedulingGate().
				Obj(),
		},
		"default queue is created, pod has no queue label": {
			initObjects:       []client.Object{defaultNamespace},
			defaultLqExist:    true,
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("default").
				ManagedByKueueLabel().
				KueueSchedulingGate().
				TopologySchedulingGate().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				Obj(),
		},
		"default queue isn't created, pod has no queue label": {
			initObjects:       []client.Object{defaultNamespace},
			defaultLqExist:    false,
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Obj(),
		},
		"default queue is created, pod has queue label": {
			initObjects:       []client.Object{defaultNamespace},
			defaultLqExist:    true,
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("queue").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("queue").
				ManagedByKueueLabel().
				KueueSchedulingGate().
				TopologySchedulingGate().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				Obj(),
		},
		"the namespace matches the selector": {
			initObjects:                  []client.Object{defaultNamespace},
			managedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("queue").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("queue").
				ManagedByKueueLabel().
				KueueSchedulingGate().
				TopologySchedulingGate().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				Obj(),
		},
		"doesn’t match the managedJobsNamespaceSelector": {
			initObjects: []client.Object{
				utiltesting.MakeNamespaceWrapper("kube-system").Label(corev1.LabelMetadataName, "kube-system").Obj(),
			},
			managedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
			pod: testingpod.MakePod("test-pod", "kube-system").
				Queue("queue").
				Obj(),
			want: testingpod.MakePod("test-pod", "kube-system").
				Queue("queue").
				Obj(),
		},
		"the namespace matches the namespace selector": {
			initObjects:       []client.Object{defaultNamespace},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("queue").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("queue").
				ManagedByKueueLabel().
				RoleHash("a9f06f3a").
				KueueSchedulingGate().
				TopologySchedulingGate().
				KueueFinalizer().
				Obj(),
		},
		"the namespace doesn't match the namespace selector": {
			initObjects: []client.Object{
				utiltesting.MakeNamespaceWrapper("kube-system").Label(corev1.LabelMetadataName, "kube-system").Obj(),
			},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", "kube-system").
				Queue("queue").
				Obj(),
			want: testingpod.MakePod("test-pod", "kube-system").
				Queue("queue").
				Obj(),
		},
		"the pod matches the pod selector": {
			initObjects: []client.Object{defaultNamespace},
			podSelector: defaultPodSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Label(corev1.LabelMetadataName, "test-pod").
				Queue("queue").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Label(corev1.LabelMetadataName, "test-pod").
				Queue("queue").
				ManagedByKueueLabel().
				RoleHash("a9f06f3a").
				KueueSchedulingGate().
				TopologySchedulingGate().
				KueueFinalizer().
				Obj(),
		},
		"the pod doesn't match the pod selector": {
			initObjects: []client.Object{defaultNamespace},
			podSelector: defaultPodSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Label(corev1.LabelMetadataName, "kube-system").
				Queue("queue").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Label(corev1.LabelMetadataName, "kube-system").
				Queue("queue").
				Obj(),
		},
		"default WorkloadPriorityClass is applied when feature gate is enabled and pod has no priority class label": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadPriorityClassDefaulting: true,
			},
			initObjects: []client.Object{
				defaultNamespace,
				utiltestingapi.MakeWorkloadPriorityClass(constants.DefaultWorkloadPriorityClassName).PriorityValue(100).Obj(),
			},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("queue").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("queue").
				Label(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName).
				ManagedByKueueLabel().
				KueueSchedulingGate().
				TopologySchedulingGate().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				Obj(),
		},
		"default WorkloadPriorityClass is not applied when feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadPriorityClassDefaulting: false,
			},
			initObjects: []client.Object{
				defaultNamespace,
				utiltestingapi.MakeWorkloadPriorityClass(constants.DefaultWorkloadPriorityClassName).PriorityValue(100).Obj(),
			},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("queue").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("queue").
				ManagedByKueueLabel().
				KueueSchedulingGate().
				TopologySchedulingGate().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				Obj(),
		},
		"default WorkloadPriorityClass is not applied when pod already has a priority class label": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadPriorityClassDefaulting: true,
			},
			initObjects: []client.Object{
				defaultNamespace,
				utiltestingapi.MakeWorkloadPriorityClass(constants.DefaultWorkloadPriorityClassName).PriorityValue(100).Obj(),
			},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("queue").
				Label(constants.WorkloadPriorityClassLabel, "high").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("queue").
				Label(constants.WorkloadPriorityClassLabel, "high").
				ManagedByKueueLabel().
				KueueSchedulingGate().
				TopologySchedulingGate().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				Obj(),
		},
		"default WorkloadPriorityClass is not applied when default WorkloadPriorityClass does not exist": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadPriorityClassDefaulting: true,
			},
			initObjects:       []client.Object{defaultNamespace},
			podSelector:       &metav1.LabelSelector{},
			namespaceSelector: defaultNamespaceSelector,
			pod: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("queue").
				Obj(),
			want: testingpod.MakePod("test-pod", defaultNamespace.Name).
				Queue("queue").
				ManagedByKueueLabel().
				KueueSchedulingGate().
				TopologySchedulingGate().
				RoleHash("a9f06f3a").
				KueueFinalizer().
				Obj(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			integrationManager := newTestIntegrationManager(t)
			t.Cleanup(integrationManager.EnableIntegrationsForTest(t, tc.enableIntegrations...))
			builder := utiltesting.NewClientBuilder(rayv1.AddToScheme, kfmpi.AddToScheme, kftraining.AddToScheme, appsv1.AddToScheme)
			builder = builder.WithObjects(tc.initObjects...)
			cli := builder.Build()

			cqCache := schdcache.New(cli)
			queueManager := qcache.NewManagerForUnitTests(cli, cqCache)

			ctx, _ := utiltesting.ContextWithLog(t)

			if tc.defaultLqExist {
				if err := queueManager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("default", defaultNamespace.Name).
					ClusterQueue("cluster-queue").Obj()); err != nil {
					t.Fatalf("failed to create default local queue: %s", err)
				}
			}

			w := &PodWebhook{
				integrationManager:           integrationManager,
				client:                       cli,
				queues:                       queueManager,
				manageJobsWithoutQueueName:   tc.manageJobsWithoutQueueName,
				managedJobsNamespaceSelector: tc.managedJobsNamespaceSelector,
				namespaceSelector:            tc.namespaceSelector,
				podSelector:                  tc.podSelector,
			}

			gotErr := w.Default(ctx, tc.pod)
			if !errors.Is(gotErr, tc.wantErr) {
				t.Errorf("Default() error = %v, wantErr %v", gotErr, tc.wantErr)
			}
			if gotErr != nil {
				return
			}

			if diff := cmp.Diff(tc.want, tc.pod); len(diff) != 0 {
				t.Errorf("Pod mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestGetRoleHash(t *testing.T) {
	testCases := map[string]struct {
		pods []*Pod
		// If true, hash for all the pods in test should be equal
		wantEqualHash bool
		wantErr       error
	}{
		"kueue.x-k8s.io/* labels shouldn't affect the role": {
			pods: []*Pod{
				{pod: *testingpod.MakePod("pod1", "test-ns").
					ManagedByKueueLabel().
					Obj()},
				{pod: *testingpod.MakePod("pod2", "test-ns").
					Obj()},
			},
			wantEqualHash: true,
		},
		"volume name shouldn't affect the role": {
			pods: []*Pod{
				{pod: *testingpod.MakePod("pod1", "test-ns").
					Volume(corev1.Volume{
						Name: "volume1",
					}).
					Obj()},
				{pod: *testingpod.MakePod("pod1", "test-ns").
					Volume(corev1.Volume{
						Name: "volume2",
					}).
					Obj()},
			},
			wantEqualHash: true,
		},
		// NOTE: volumes used to be included in the role hash.
		// https://github.com/kubernetes-sigs/kueue/issues/1697
		"volumes with different claims shouldn't affect the role": {
			pods: []*Pod{
				{pod: *testingpod.MakePod("pod1", "test-ns").
					Volume(corev1.Volume{
						Name: "volume",
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: "claim1",
						},
					}).
					Obj()},
				{pod: *testingpod.MakePod("pod1", "test-ns").
					Volume(corev1.Volume{
						Name: "volume",
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: "claim2",
						},
					}).
					Obj()},
			},
			wantEqualHash: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			var previousHash string
			for i := range tc.pods {
				hash, err := getRoleHash(tc.pods[i].pod)

				if diff := cmp.Diff(tc.wantErr, err); diff != "" {
					t.Errorf("Unexpected error (-want,+got):\n%s", diff)
				}

				if previousHash != "" {
					if tc.wantEqualHash {
						if previousHash != hash {
							t.Errorf("Hash of pod shapes shouldn't be different %s!=%s", previousHash, hash)
						}
					} else {
						if previousHash == hash {
							t.Errorf("Hash of pod shapes shouldn't be equal %s==%s", previousHash, hash)
						}
					}
				}

				previousHash = hash
			}
		})
	}
}

func TestReadPodIndex(t *testing.T) {
	cases := map[string]struct {
		pod     *corev1.Pod
		wantErr error
	}{
		"outside a group, label absent": {
			pod:     testingpod.MakePod("test-pod", "test-ns").Obj(),
			wantErr: utilpod.ErrLabelNotFound,
		},
		"outside a group, label holds no index": {
			pod:     testingpod.MakePod("test-pod", "test-ns").Label("test-label", "test-value").Obj(),
			wantErr: utilpod.ErrInvalidUInt,
		},
		"outside a group, the index is not bounded by a group count": {
			pod: testingpod.MakePod("test-pod", "test-ns").Label("test-label", "1000000").Obj(),
		},
		"in a group, index outside the group": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Label("test-label", "2").
				Obj(),
			wantErr: utilpod.ErrValidation,
		},
		"in a group, index within the group": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Label("test-label", "1").
				Obj(),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := FromObject(tc.pod).readPodIndex("test-label"); !errors.Is(err, tc.wantErr) {
				t.Errorf("Unexpected error: got %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestValidateCreate(t *testing.T) {
	integrationManager := newTestIntegrationManager(t)
	t.Cleanup(integrationManager.EnableIntegrationsForTest(t, "batch/job"))
	testCases := map[string]struct {
		pod          *corev1.Pod
		wantErr      error
		wantWarns    admission.Warnings
		featureGates map[featuregate.Feature]bool
	}{
		"pod owner is managed by kueue": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			pod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				OwnerReference("parent-job", batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
			wantWarns: admission.Warnings{
				"pod owner is managed by kueue, label 'kueue.x-k8s.io/managed=true' might lead to unexpected behaviour",
			},
		},
		"pod with group name and no group total count": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			pod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				GroupNameLabel("test-group").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeRequired,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-total-count]",
				},
			}.ToAggregate(),
		},
		"pod with group total count and no group name": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			pod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				GroupTotalCount("3").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeRequired,
					Field: "metadata.labels[kueue.x-k8s.io/pod-group-name]",
				},
			}.ToAggregate(),
		},
		"pod with 0 group total count": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			pod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				GroupNameLabel("test-group").
				GroupTotalCount("0").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-total-count]",
				},
			}.ToAggregate(),
		},
		"pod with empty group total count": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			pod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				GroupNameLabel("test-group").
				GroupTotalCount("").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-total-count]",
				},
			}.ToAggregate(),
		},
		"pod with group total count equal to the int32 maximum": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				GroupNameLabel("test-group").
				GroupTotalCount("2147483647").
				Obj(),
		},
		"pod with group total count above the int32 maximum": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				GroupNameLabel("test-group").
				GroupTotalCount("2147483648").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-total-count]",
				},
			}.ToAggregate(),
		},
		"pod with group total count that wraps around in int32": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				GroupNameLabel("test-group").
				GroupTotalCount("4294967297").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-total-count]",
				},
			}.ToAggregate(),
		},
		"pod with group total count that wraps around in int32, PodGroupValidateTotalCountAnnotation disabled": {
			featureGates: map[featuregate.Feature]bool{features.PodGroupValidateTotalCountAnnotation: false},
			pod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				GroupNameLabel("test-group").
				GroupTotalCount("4294967297").
				Obj(),
		},
		"pod with malformed group total count": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				GroupNameLabel("test-group").
				GroupTotalCount("abc").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-total-count]",
				},
			}.ToAggregate(),
		},
		"pod with incorrect group name": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			pod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				GroupNameLabel("notAdns1123Subdomain*").
				GroupTotalCount("2").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/pod-group-name]",
				},
			}.ToAggregate(),
		},
		"valid topology request": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			pod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
		},
		"invalid topology request": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			pod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Annotation(kueue.PodSetPreferredTopologyAnnotation, "cloud.com/block").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations",
				},
			}.ToAggregate(),
		},
		"prebuilt workload for pod": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			pod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadLabel("workload-name").
				Obj(),
		},
		"prebuilt workload for pod group valid": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			pod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadLabel("group-name").
				GroupNameLabel("group-name").
				GroupTotalCount("3").
				Obj(),
		},
		"prebuilt workload for pod group invalid": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			pod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadLabel("workload-name").
				GroupNameLabel("group-name").
				GroupTotalCount("3").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/prebuilt-workload-name]",
				},
			}.ToAggregate(),
		},
		"prebuilt workload annotation for pod, WorkloadIdentifierAnnotations enabled": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadAnnotation("workload-name").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"prebuilt workload label fallback for pod, WorkloadIdentifierAnnotations enabled": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadLabel("workload-name").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"prebuilt workload different label and annotation, label ignored, WorkloadIdentifierAnnotations enabled": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadLabel("workload-a").
				PrebuiltWorkloadAnnotation("workload-b").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"prebuilt workload annotation matches group name annotation, WorkloadIdentifierAnnotations enabled": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadAnnotation("group-name").
				GroupNameAnnotation("group-name").
				GroupTotalCount("3").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"prebuilt workload annotation mismatches group name annotation, WorkloadIdentifierAnnotations enabled": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadAnnotation("workload-name").
				GroupNameAnnotation("group-name").
				GroupTotalCount("3").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/prebuilt-workload-name]",
				},
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"prebuilt workload label mismatches group name annotation, WorkloadIdentifierAnnotations enabled": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadLabel("workload-name").
				GroupNameAnnotation("group-name").
				GroupTotalCount("3").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/prebuilt-workload-name]",
				},
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"prebuilt workload annotation mismatches group name label, WorkloadIdentifierAnnotations enabled": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadAnnotation("workload-name").
				GroupNameLabel("group-name").
				GroupTotalCount("3").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/prebuilt-workload-name]",
				},
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"invalid group name": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			pod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("group name").
				GroupTotalCount("3").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/pod-group-name]",
				},
			}.ToAggregate(),
		},
		"invalid group name label, WorkloadIdentifierAnnotations enabled": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("group name").
				GroupTotalCount("3").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/pod-group-name]",
				},
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"invalid group name annotation, WorkloadIdentifierAnnotations enabled": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameAnnotation("group name").
				GroupTotalCount("3").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-name]",
				},
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"different group name label and annotation, label ignored, WorkloadIdentifierAnnotations enabled": {
			pod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("group-name-a").
				GroupNameAnnotation("group-name-b").
				GroupTotalCount("3").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"index-label annotation naming an absent label": {
			featureGates: map[featuregate.Feature]bool{
				features.TASRejectInvalidPodIndexLabel: true,
			},
			pod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-pod-index-label]",
				},
			}.ToAggregate(),
		},
		"index-label annotation naming a label that holds no index": {
			featureGates: map[featuregate.Feature]bool{
				features.TASRejectInvalidPodIndexLabel: true,
			},
			pod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Label("test-label", "test-value").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-pod-index-label]",
				},
			}.ToAggregate(),
		},
		"index-label annotation naming an index outside the group": {
			featureGates: map[featuregate.Feature]bool{
				features.TASRejectInvalidPodIndexLabel: true,
			},
			pod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Label("test-label", "2").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-pod-index-label]",
				},
			}.ToAggregate(),
		},
		"index-label annotation naming a label that holds the index": {
			featureGates: map[featuregate.Feature]bool{
				features.TASRejectInvalidPodIndexLabel: true,
			},
			pod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Label("test-label", "1").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Obj(),
		},
		"index-label annotation naming an absent label, TAS disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.TopologyAwareScheduling:       false,
				features.TASRejectInvalidPodIndexLabel: true,
			},
			pod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Obj(),
		},
		"index-label annotation naming an absent label, rejection disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.TASRejectInvalidPodIndexLabel: false,
			},
			pod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Annotation(kueue.PodGroupPodIndexLabelAnnotation, "test-label").
				Obj(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			builder := utiltesting.NewClientBuilder()
			cli := builder.Build()

			w := &PodWebhook{
				integrationManager: integrationManager,
				client:             cli,
			}

			ctx, _ := utiltesting.ContextWithLog(t)

			warns, err := w.ValidateCreate(ctx, tc.pod)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(warns, tc.wantWarns); diff != "" {
				t.Errorf("Expected different list of warnings (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateUpdate(t *testing.T) {
	integrationManager := newTestIntegrationManager(t)
	t.Cleanup(integrationManager.EnableIntegrationsForTest(t, "batch/job"))
	testCases := map[string]struct {
		oldPod       *corev1.Pod
		newPod       *corev1.Pod
		wantErr      error
		wantWarns    admission.Warnings
		featureGates map[featuregate.Feature]bool
	}{
		"pods owner is managed by kueue, managed label is set for both pods": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				OwnerReference("parent-job", batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				OwnerReference("parent-job", batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
			wantWarns: admission.Warnings{
				"pod owner is managed by kueue, label 'kueue.x-k8s.io/managed=true' might lead to unexpected behaviour",
			},
		},
		"pod owner is managed by kueue, managed label is set for new pod": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				OwnerReference("parent-job", batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				OwnerReference("parent-job", batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
			wantWarns: admission.Warnings{
				"pod owner is managed by kueue, label 'kueue.x-k8s.io/managed=true' might lead to unexpected behaviour",
			},
		},
		"pod owner is managed by kueue, managed label is set for new pod with suspend by parent annotation": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				OwnerReference("parent-job", batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				OwnerReference("parent-job", batchv1.SchemeGroupVersion.WithKind("Job")).
				Annotation(podconstants.SuspendedByParentAnnotation, "job").
				Obj(),
		},
		"pod with group name and no group total count": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldPod:       testingpod.MakePod("test-pod", "test-ns").GroupNameLabel("test-group").Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				GroupNameLabel("test-group").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeRequired,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-total-count]",
				},
			}.ToAggregate(),
		},
		"pod with 0 group total count": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldPod:       testingpod.MakePod("test-pod", "test-ns").GroupNameLabel("test-group").Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				GroupNameLabel("test-group").
				GroupTotalCount("0").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-total-count]",
				},
			}.ToAggregate(),
		},
		"pod with empty group total count": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldPod:       testingpod.MakePod("test-pod", "test-ns").GroupNameLabel("test-group").Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				ManagedByKueueLabel().
				GroupNameLabel("test-group").
				GroupTotalCount("").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-total-count]",
				},
			}.ToAggregate(),
		},
		"pod group name is changed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group-new").
				GroupTotalCount("2").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/pod-group-name]",
				},
			}.ToAggregate(),
		},
		"pod group name is changed, labels, WorkloadIdentifierAnnotations enabled": {
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group-new").
				GroupTotalCount("2").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/pod-group-name]",
				},
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"pod group name is changed, annotations, WorkloadIdentifierAnnotations enabled": {
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameAnnotation("test-group").
				GroupTotalCount("2").
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameAnnotation("test-group-new").
				GroupTotalCount("2").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-name]",
				},
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"pod group name is changed, label to annotation, WorkloadIdentifierAnnotations enabled": {
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameAnnotation("test-group-new").
				GroupTotalCount("2").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/pod-group-name]",
				},
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"pod group name is changed, annotation to label, WorkloadIdentifierAnnotations enabled": {
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameAnnotation("test-group").
				GroupTotalCount("2").
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group-new").
				GroupTotalCount("2").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/pod-group-name]",
				},
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"pod group name label replaced with annotation, WorkloadIdentifierAnnotations enabled": {
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameAnnotation("test-group").
				GroupTotalCount("2").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"assign pod group name": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group-new").
				GroupTotalCount("2").
				Obj(),
		},
		"retriable in group annotation is removed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Annotation(podconstants.RetriableInGroupAnnotationKey, podconstants.RetriableInGroupAnnotationValue).
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: "metadata.annotations[kueue.x-k8s.io/retriable-in-group]",
				},
			}.ToAggregate(),
		},
		"retriable in group annotation is changed from false to true": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Annotation(podconstants.RetriableInGroupAnnotationKey, podconstants.RetriableInGroupAnnotationValue).
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Annotation(podconstants.RetriableInGroupAnnotationKey, "true").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: "metadata.annotations[kueue.x-k8s.io/retriable-in-group]",
				},
			}.ToAggregate(),
		},
		"prebuilt workload for pod group invalid": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadLabel("group-name").
				GroupNameLabel("group-name").
				GroupTotalCount("3").
				KueueSchedulingGate().
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadLabel("group-name-new").
				GroupNameLabel("group-name").
				GroupTotalCount("3").
				KueueSchedulingGate().
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/prebuilt-workload-name]",
				},
			}.ToAggregate(),
		},
		"prebuilt workload annotation unchanged on update, WorkloadIdentifierAnnotations enabled": {
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadAnnotation("group-name").
				GroupNameAnnotation("group-name").
				GroupTotalCount("3").
				KueueSchedulingGate().
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadAnnotation("group-name").
				GroupNameAnnotation("group-name").
				GroupTotalCount("3").
				KueueSchedulingGate().
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"prebuilt workload annotation mismatches group name on update, WorkloadIdentifierAnnotations enabled": {
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadAnnotation("group-name").
				GroupNameAnnotation("group-name").
				GroupTotalCount("3").
				KueueSchedulingGate().
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				PrebuiltWorkloadAnnotation("workload-name").
				GroupNameAnnotation("group-name").
				GroupTotalCount("3").
				KueueSchedulingGate().
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/prebuilt-workload-name]",
				},
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
		},
		"queue name changed to an invalid value on a gated pod": {
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				Queue("lq1").
				KueueSchedulingGate().
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				Queue("Bad_Queue").
				KueueSchedulingGate().
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/queue-name]",
				},
			}.ToAggregate(),
		},
		"max exec time changed to an invalid value on a gated pod": {
			oldPod: testingpod.MakePod("test-pod", "test-ns").
				Queue("lq1").
				Label(constants.MaxExecTimeSecondsLabel, "10").
				KueueSchedulingGate().
				Obj(),
			newPod: testingpod.MakePod("test-pod", "test-ns").
				Queue("lq1").
				Label(constants.MaxExecTimeSecondsLabel, "0").
				KueueSchedulingGate().
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[" + constants.MaxExecTimeSecondsLabel + "]",
				},
			}.ToAggregate(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			builder := utiltesting.NewClientBuilder()
			cli := builder.Build()

			w := &PodWebhook{
				integrationManager: integrationManager,
				client:             cli,
			}

			ctx, _ := utiltesting.ContextWithLog(t)

			warns, err := w.ValidateUpdate(ctx, tc.oldPod, tc.newPod)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(warns, tc.wantWarns); diff != "" {
				t.Errorf("Expected different list of warnings (-want,+got):\n%s", diff)
			}
		})
	}
}

func newTestIntegrationManager(t *testing.T) *jobframework.IntegrationManager {
	t.Helper()
	manager := jobframework.NewIntegrationManager()
	for _, registerIntegration := range []func(*jobframework.IntegrationManager) error{
		RegisterIntegration,
		workloadjob.RegisterIntegration,
		kubeflowjobs.RegisterIntegrations,
		mpijob.RegisterIntegration,
		raycluster.RegisterIntegration,
	} {
		if err := registerIntegration(manager); err != nil {
			t.Fatalf("RegisterIntegration() error = %v", err)
		}
	}
	return manager
}
