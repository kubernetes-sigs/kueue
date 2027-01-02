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
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	podcontroller "sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjobspod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	statefulsettesting "sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
	"sigs.k8s.io/kueue/pkg/workload"
)

var (
	baseCmpOpts = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
		cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
	}
)

func TestEmptyPodGroupEvictionWithLiveStatefulSet(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	manager := jobframework.NewIntegrationManager()
	for _, register := range []func(*jobframework.IntegrationManager) error{
		podcontroller.RegisterIntegration,
		RegisterIntegration,
	} {
		if err := register(manager); err != nil {
			t.Fatalf("RegisterIntegration() error = %v", err)
		}
	}
	t.Cleanup(manager.EnableIntegrationsForTest(t, podcontroller.FrameworkName, FrameworkName))

	sts := statefulsettesting.MakeStatefulSet("sts", "ns").UID("sts-uid").Obj()
	wl := utiltestingapi.MakeWorkload("test-group", "ns").Group().
		Finalizers(kueue.ResourceInUseFinalizerName).
		OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), sts.Name, string(sts.UID)).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), time.Now()).
		AdmittedAt(true, time.Now()).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadEvicted,
			Status:  metav1.ConditionTrue,
			Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
			Message: "Exceeded the PodsReady timeout",
		}).
		Obj()
	clientBuilder := utiltesting.NewClientBuilder().
		WithObjects(sts, wl).
		WithStatusSubresource(wl)
	indexer := utiltesting.AsIndexer(clientBuilder)
	if err := indexer.IndexField(ctx, &corev1.Pod{}, podcontroller.PodGroupNameCacheKey, podcontroller.IndexPodGroupName); err != nil {
		t.Fatalf("Could not add index for %s field name", podcontroller.PodGroupNameCacheKey)
	}
	cl := clientBuilder.Build()
	reconciler, err := podcontroller.NewReconciler(ctx, cl, indexer, &utiltesting.EventRecorder{}, jobframework.WithIntegrationManager(manager))
	if err != nil {
		t.Fatalf("NewReconciler() error: %v", err)
	}
	_, err = reconciler.Reconcile(ctx, reconcile.Request{Namespace: "group/ns", Name: wl.Name})
	if err != nil {
		t.Fatalf("Reconcile() error: %v", err)
	}

	got := &kueue.Workload{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), got); err != nil {
		t.Fatalf("Get Workload: %v", err)
	}
	if !controllerutil.ContainsFinalizer(got, kueue.ResourceInUseFinalizerName) {
		t.Error("Workload finalizer was removed while its StatefulSet owner is live")
	}
	if workload.HasQuotaReservation(got) {
		t.Error("Workload quota reservation was not cleared after eviction")
	}
}

func TestReconciler(t *testing.T) {
	now := time.Now()
	createdWorkloadEvents := []utiltesting.EventRecord{
		{
			Key:       client.ObjectKey{Name: "sts", Namespace: "ns"},
			EventType: corev1.EventTypeNormal,
			Reason:    jobframework.ReasonCreatedWorkload,
			Message:   fmt.Sprintf("Created Workload: ns/%s", GetWorkloadName("sts-uid", "sts")),
		},
	}
	indexedSinglePodSet := utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).PodIndexLabel(new(appsv1.PodIndexLabel))
	indexedPodSet := utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).PodIndexLabel(new(appsv1.PodIndexLabel))
	baseWl := utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").UID("workload-uid").
		Queue("lq").OwnerReference(gvk, "sts", "sts-uid")
	onHold := metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: kueue.WorkloadOnHold}
	deactivated := metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: kueue.WorkloadDeactivated}
	pendingEvaluation := metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse,
		Reason: kueue.WorkloadQuotaReservedReasonPendingEvaluation, Message: "Workload no longer on hold; waiting for quota reservation"}
	noReservation := metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionFalse,
		Reason: kueue.WorkloadAdmittedReasonNoReservation, Message: "The workload has no reservation"}
	topologyUpdateError := errors.New("workload update failed")
	podListError := errors.New("pod list failed")
	workloadConflict := apierrors.NewConflict(kueue.Resource("workloads"), GetWorkloadName("sts-uid", "sts"), errors.New("conflict"))
	failWorkloadUpdate := interceptor.Funcs{Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		if _, isWorkload := obj.(*kueue.Workload); isWorkload {
			return workloadConflict
		}
		return cl.Update(ctx, obj, opts...)
	}}
	cases := map[string]struct {
		featureGates               map[featuregate.Feature]bool
		manageJobsWithoutQueueName bool
		labelKeysToCopy            sets.Set[string]
		annotationsToCopy          sets.Set[string]
		stsKey                     client.ObjectKey
		statefulSet                *appsv1.StatefulSet
		pods                       []corev1.Pod
		workloads                  []kueue.Workload
		priorityClasses            []kueue.WorkloadPriorityClass
		wantStatefulSet            *appsv1.StatefulSet
		wantPods                   []corev1.Pod
		wantWorkloads              []kueue.Workload
		wantEvents                 []utiltesting.EventRecord
		wantErr                    error
		interceptors               interceptor.Funcs
	}{
		"resume refreshes topology and replica count": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(5).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(5).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).
				Obj(),
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).Obj()).
				Condition(onHold).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).PodIndexLabel(new(appsv1.PodIndexLabel)).RequiredTopologyRequest(corev1.LabelHostname).Obj()).
				Conditions(pendingEvaluation, noReservation).Obj()},
		},
		"resume refreshes the replica count of a deactivated workload and keeps it deactivated": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(5).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(5).
				Obj(),
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().Obj()).
				Active(false).
				Condition(deactivated).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Active(false).
				Condition(deactivated).Obj()},
		},
		"resume adds the pods to the group after raising the replica count": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(5).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(5).
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Gate(podconstants.SchedulingGateName).
					Queue("lq").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("5").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(kueue.PodGroupPodIndexLabelAnnotation, appsv1.PodIndexLabel).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					Obj(),
			},
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().Obj()).
				Active(false).
				Condition(deactivated).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Active(false).
				Condition(deactivated).Obj()},
		},
		"resume keeps the pods out of the group when raising the replica count of a deactivated workload fails": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(5).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(5).
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().Obj()).
				Active(false).
				Condition(deactivated).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().Obj()).
				Active(false).
				Condition(deactivated).Obj()},
			wantErr:      workloadConflict,
			interceptors: failWorkloadUpdate,
		},
		"resume keeps the pods out of the group when raising the replica count of a workload on hold fails": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(5).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(5).
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().Obj()).
				Condition(onHold).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().Obj()).
				Condition(onHold).Obj()},
			wantErr:      workloadConflict,
			interceptors: failWorkloadUpdate,
		},
		"resume raises the replica count of a workload activated again before the reconcile": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(5).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(5).
				Obj(),
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().Obj()).
				Condition(deactivated).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Condition(deactivated).Obj()},
		},
		"resume lowers the replica count of a workload activated again before the reconcile": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(2).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(2).
				Obj(),
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().Obj()).
				Condition(deactivated).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Condition(deactivated).Obj()},
		},
		"scale down keeps the replica count of a pending workload while a pod has a larger group total count": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Gate(podconstants.SchedulingGateName).
					Queue("lq").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("5").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Gate(podconstants.SchedulingGateName).
					Queue("lq").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("5").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					Obj(),
			},
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Condition(pendingEvaluation).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Condition(pendingEvaluation).Obj()},
		},
		"scale down keeps the replica count of a pending workload while a terminating pod has a larger group total count": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Queue("lq").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("5").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					DeletionTimestamp(now).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Queue("lq").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("5").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					DeletionTimestamp(now).
					Obj(),
			},
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Condition(pendingEvaluation).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Condition(pendingEvaluation).Obj()},
		},
		"scale down lowers the replica count of a pending workload when the pods have the new group total count": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Gate(podconstants.SchedulingGateName).
					Queue("lq").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("3").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					Obj(),
				*testingjobspod.MakePod("pod2", "ns").
					OwnerReferenceWithUID("other-sts", gvk, "other-sts-uid").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("other-sts-uid", "other-sts")).
					GroupTotalCount("5").
					Obj(),
				*testingjobspod.MakePod("pod3", "ns").
					OwnerReferenceWithUID("sts", gvk, "previous-sts-uid").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("previous-sts-uid", "sts")).
					GroupTotalCount("5").
					Obj(),
				*testingjobspod.MakePod("pod1", "other-ns").
					OwnerReferenceWithUID("sts", gvk, "other-ns-sts-uid").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("other-ns-sts-uid", "sts")).
					GroupTotalCount("5").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Gate(podconstants.SchedulingGateName).
					Queue("lq").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("3").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					Obj(),
				*testingjobspod.MakePod("pod2", "ns").
					OwnerReferenceWithUID("other-sts", gvk, "other-sts-uid").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("other-sts-uid", "other-sts")).
					GroupTotalCount("5").
					Obj(),
				*testingjobspod.MakePod("pod3", "ns").
					OwnerReferenceWithUID("sts", gvk, "previous-sts-uid").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("previous-sts-uid", "sts")).
					GroupTotalCount("5").
					Obj(),
				*testingjobspod.MakePod("pod1", "other-ns").
					OwnerReferenceWithUID("sts", gvk, "other-ns-sts-uid").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("other-ns-sts-uid", "sts")).
					GroupTotalCount("5").
					Obj(),
			},
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Condition(pendingEvaluation).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().Obj()).
				Condition(pendingEvaluation).Obj()},
		},
		"scale down keeps the replica count of a legacy workload while a pod of a previous StatefulSet in its group has a larger group total count": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableStatefulSetWorkloadNameFallback: false,
			},
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "previous-sts-uid").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("", "sts")).
					GroupTotalCount("5").
					PrebuiltWorkloadAnnotation(GetWorkloadName("", "sts")).
					KueueFinalizer().
					DeletionTimestamp(now).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "previous-sts-uid").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("", "sts")).
					GroupTotalCount("5").
					PrebuiltWorkloadAnnotation(GetWorkloadName("", "sts")).
					KueueFinalizer().
					DeletionTimestamp(now).
					Obj(),
			},
			workloads: []kueue.Workload{*utiltestingapi.MakeWorkload(GetWorkloadName("", "sts"), "ns").UID("workload-uid").
				Queue("lq").OwnerReference(gvk, "sts", "sts-uid").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Condition(pendingEvaluation).Obj()},
			wantWorkloads: []kueue.Workload{*utiltestingapi.MakeWorkload(GetWorkloadName("", "sts"), "ns").UID("workload-uid").
				Queue("lq").OwnerReference(gvk, "sts", "sts-uid").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Condition(pendingEvaluation).Obj()},
		},
		"scale up raises the replica count of a pending workload while a terminating pod has a larger group total count": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Queue("lq").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("5").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					DeletionTimestamp(now).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Queue("lq").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("5").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					DeletionTimestamp(now).
					Obj(),
			},
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Condition(pendingEvaluation).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().Obj()).
				Condition(pendingEvaluation).Obj()},
		},
		"scale down keeps the replica count of a pending workload when listing the pods fails": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				Obj(),
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Condition(pendingEvaluation).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Condition(pendingEvaluation).Obj()},
			wantErr: podListError,
			interceptors: interceptor.Funcs{List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				// The test itself lists all Pods without options.
				if _, isPodList := list.(*corev1.PodList); isPodList && len(opts) > 0 {
					return podListError
				}
				return cl.List(ctx, list, opts...)
			}},
		},
		"resume lowers the replica count of a workload on hold while an old pod is terminating": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Gate(podconstants.SchedulingGateName).
					Queue("lq").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("5").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					DeletionTimestamp(now).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Gate(podconstants.SchedulingGateName).
					Queue("lq").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("5").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					DeletionTimestamp(now).
					Obj(),
			},
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).PodIndexLabel(new(appsv1.PodIndexLabel)).Obj()).
				Condition(onHold).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().Obj()).
				Conditions(pendingEvaluation, noReservation).Obj()},
		},
		"resume keeps the replica count of a deactivated workload that still holds quota": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(5).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(5).
				Obj(),
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().Obj()).
				Active(false).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(3).Obj()).Obj(), now).
				AdmittedAt(true, now).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().Obj()).
				Active(false).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(3).Obj()).Obj(), now).
				AdmittedAt(true, now).Obj()},
		},
		"resume preserves topology when TAS is disabled": {
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
			stsKey:       client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).
				Obj(),
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).Obj()).
				Condition(onHold).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).Obj()).
				Conditions(pendingEvaluation, noReservation).Obj()},
		},
		"pending workload refreshes required topology without scaling": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).
				Obj(),
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).Obj()).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().RequiredTopologyRequest(corev1.LabelHostname).Obj()).Obj()},
		},
		"quota reservation prevents topology refresh before admission": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").Queue("lq").Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").Queue("lq").Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).Obj(),
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(3).Obj()).Obj(), now).
				AdmittedAt(false, now).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(3).Obj()).Obj(), now).
				AdmittedAt(false, now).Obj()},
		},
		"resume keeps OnHold when the topology update fails": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).
				Obj(),
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).Obj()).
				Condition(onHold).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).Obj()).
				Condition(onHold).Obj()},
			wantErr: topologyUpdateError,
			interceptors: interceptor.Funcs{Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, isWorkload := obj.(*kueue.Workload); isWorkload {
					return topologyUpdateError
				}
				return cl.Update(ctx, obj, opts...)
			}},
		},
		"resume keeps OnHold when topology cannot be built": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, corev1.LabelHostname).
				PodTemplateAnnotation(kueue.PodSetSliceSizeAnnotation, "invalid").
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, corev1.LabelHostname).
				PodTemplateAnnotation(kueue.PodSetSliceSizeAnnotation, "invalid").
				Obj(),
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).Obj()).
				Condition(onHold).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).Obj()).
				Condition(onHold).Obj()},
			wantErr: strconv.ErrSyntax,
		},
		"resume completes after topology was persisted before the hold cleared": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).
				Obj(),
			workloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().RequiredTopologyRequest(corev1.LabelHostname).Obj()).
				Condition(onHold).Obj()},
			wantWorkloads: []kueue.Workload{*baseWl.Clone().
				PodSets(*indexedPodSet.Clone().RequiredTopologyRequest(corev1.LabelHostname).Obj()).
				Conditions(pendingEvaluation, noReservation).Obj()},
		},
		"statefulset not found": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
		},
		"statefulset managed by another framework does not look up its Workload": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, "test-framework").
				DeepCopy(),
			interceptors: interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, isWorkload := obj.(*kueue.Workload); isWorkload {
						return errors.New("unexpected Workload lookup")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, "test-framework").
				DeepCopy(),
		},
		"statefulset does not remove finalizers from finished pods": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(0).
				Queue("lq").
				DeepCopy(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(0).
				Queue("lq").
				DeepCopy(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*testingjobspod.MakePod("pod2", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					StatusPhase(corev1.PodFailed).
					Obj(),
				*testingjobspod.MakePod("pod3", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*testingjobspod.MakePod("pod2", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					StatusPhase(corev1.PodFailed).
					Obj(),
				*testingjobspod.MakePod("pod3", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					Obj(),
			},
		},
		"statefulset with update revision keeps gates on pods of both revisions": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				CurrentRevision("1").
				UpdateRevision("2").
				DeepCopy(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				CurrentRevision("1").
				UpdateRevision("2").
				DeepCopy(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					Label(appsv1.ControllerRevisionHashLabelKey, "1").
					Gate(podconstants.SchedulingGateName).
					KueueFinalizer().
					Obj(),
				*testingjobspod.MakePod("pod2", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					Label(appsv1.ControllerRevisionHashLabelKey, "1").
					KueueFinalizer().
					Obj(),
				*testingjobspod.MakePod("pod3", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					Label(appsv1.ControllerRevisionHashLabelKey, "2").
					Gate(podconstants.SchedulingGateName).
					KueueFinalizer().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					Label(appsv1.ControllerRevisionHashLabelKey, "1").
					Gate(podconstants.SchedulingGateName).
					KueueFinalizer().
					Obj(),
				*testingjobspod.MakePod("pod2", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					Label(appsv1.ControllerRevisionHashLabelKey, "1").
					KueueFinalizer().
					Obj(),
				*testingjobspod.MakePod("pod3", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					Label(appsv1.ControllerRevisionHashLabelKey, "2").
					Gate(podconstants.SchedulingGateName).
					KueueFinalizer().
					Obj(),
			},
		},
		"should add StatefulSet to Workload owner references if replicas > 0": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
		},
		"should restore StatefulSet owner and hold Workload if replicas = 0": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(0).
				Queue("lq").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(0).
				Queue("lq").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Condition(metav1.Condition{
						Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadOnHold, Message: "StatefulSet scaled to zero; workload on hold",
					}).
					Condition(metav1.Condition{
						Type: kueue.WorkloadAdmitted, Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadAdmittedReasonNoReservation, Message: "The workload has no reservation",
					}).
					Obj(),
			},
		},
		"should keep StatefulSet in Workload owner references if replicas = 0": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(0).
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					OwnerReference(gvk, "sts", "sts-uid").
					Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Replicas(0).
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					OwnerReference(gvk, "sts", "sts-uid").
					Condition(metav1.Condition{
						Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadOnHold, Message: "StatefulSet scaled to zero; workload on hold",
					}).
					Condition(metav1.Condition{
						Type: kueue.WorkloadAdmitted, Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadAdmittedReasonNoReservation, Message: "The workload has no reservation",
					}).
					Obj(),
			},
		},
		"should update WorkloadPriorityClass on an existing Workload": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(0).
				Queue("lq").
				WorkloadPriorityClass("high").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					OwnerReference(gvk, "sts", "sts-uid").
					WorkloadPriorityClassRef("low").
					Priority(10).
					Obj(),
			},
			priorityClasses: []kueue.WorkloadPriorityClass{
				*utiltestingapi.MakeWorkloadPriorityClass("high").PriorityValue(100).Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(0).
				Queue("lq").
				WorkloadPriorityClass("high").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					OwnerReference(gvk, "sts", "sts-uid").
					WorkloadPriorityClassRef("high").
					Priority(100).
					Condition(metav1.Condition{
						Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadOnHold, Message: "StatefulSet scaled to zero; workload on hold",
					}).
					Condition(metav1.Condition{
						Type: kueue.WorkloadAdmitted, Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadAdmittedReasonNoReservation, Message: "The workload has no reservation",
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKey{Name: "sts", Namespace: "ns"},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonUpdatedWorkload,
					Message:   fmt.Sprintf("Updated workload priority class: ns/%s", GetWorkloadName("sts-uid", "sts")),
				},
			},
		},
		"should update WorkloadPriorityClass on an existing Workload without a hold change": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(1).
				Queue("lq").
				WorkloadPriorityClass("high").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					Queue("lq").
					PodSets(*indexedSinglePodSet.Obj()).
					OwnerReference(gvk, "sts", "sts-uid").
					WorkloadPriorityClassRef("low").
					Priority(10).
					Obj(),
			},
			priorityClasses: []kueue.WorkloadPriorityClass{
				*utiltestingapi.MakeWorkloadPriorityClass("high").PriorityValue(100).Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(1).
				Queue("lq").
				WorkloadPriorityClass("high").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					Queue("lq").
					PodSets(*indexedSinglePodSet.Obj()).
					OwnerReference(gvk, "sts", "sts-uid").
					WorkloadPriorityClassRef("high").
					Priority(100).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKey{Name: "sts", Namespace: "ns"},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonUpdatedWorkload,
					Message:   fmt.Sprintf("Updated workload priority class: ns/%s", GetWorkloadName("sts-uid", "sts")),
				},
			},
		},
		"should not update manager-owned priority for a MultiKueue remote StatefulSet": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				WorkloadPriorityClass("low").
				Label(kueue.MultiKueueOriginLabel, "manager").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					Queue("lq").
					PodSets(*indexedSinglePodSet.Obj()).
					WorkloadPriorityClassRef("high").
					Priority(100).
					Obj(),
			},
			priorityClasses: []kueue.WorkloadPriorityClass{
				*utiltestingapi.MakeWorkloadPriorityClass("low").PriorityValue(10).Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				WorkloadPriorityClass("low").
				Label(kueue.MultiKueueOriginLabel, "manager").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					Queue("lq").
					PodSets(*indexedSinglePodSet.Obj()).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					WorkloadPriorityClassRef("high").
					Priority(100).
					Obj(),
			},
		},
		"should put workload on hold and release the reservation when the new priority class is missing": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(0).
				Queue("lq").
				WorkloadPriorityClass("missing").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					WorkloadPriorityClassRef("low").
					Priority(10).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
					Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(0).
				Queue("lq").
				WorkloadPriorityClass("missing").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					WorkloadPriorityClassRef("low").
					Priority(10).
					Condition(metav1.Condition{
						Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadOnHold, Message: "StatefulSet scaled to zero; workload on hold",
					}).
					Condition(noReservation).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKey{Name: "sts", Namespace: "ns"},
					EventType: corev1.EventTypeWarning,
					Reason:    "WorkloadPriorityClassNotFound",
					Message:   `WorkloadPriorityClass "missing" not found`,
				},
			},
			wantErr: cmpopts.AnyError,
		},
		"should keep workload on hold at its old priority on scale-up when the new priority class is missing": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(1).
				Queue("lq").
				WorkloadPriorityClass("missing").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					Queue("lq").
					PodSets(*indexedSinglePodSet.Obj()).
					OwnerReference(gvk, "sts", "sts-uid").
					WorkloadPriorityClassRef("low").
					Priority(10).
					Condition(onHold).
					Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(1).
				Queue("lq").
				WorkloadPriorityClass("missing").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					Queue("lq").
					PodSets(*indexedSinglePodSet.Obj()).
					OwnerReference(gvk, "sts", "sts-uid").
					WorkloadPriorityClassRef("low").
					Priority(10).
					Condition(onHold).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKey{Name: "sts", Namespace: "ns"},
					EventType: corev1.EventTypeWarning,
					Reason:    "WorkloadPriorityClassNotFound",
					Message:   `WorkloadPriorityClass "missing" not found`,
				},
			},
			wantErr: cmpopts.AnyError,
		},
		"should clear on hold and apply the new priority on scale-up when the priority class exists": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(1).
				Queue("lq").
				WorkloadPriorityClass("high").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					Queue("lq").
					PodSets(*indexedSinglePodSet.Obj()).
					OwnerReference(gvk, "sts", "sts-uid").
					WorkloadPriorityClassRef("low").
					Priority(10).
					Condition(onHold).
					Obj(),
			},
			priorityClasses: []kueue.WorkloadPriorityClass{
				*utiltestingapi.MakeWorkloadPriorityClass("high").PriorityValue(100).Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(1).
				Queue("lq").
				WorkloadPriorityClass("high").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					Queue("lq").
					PodSets(*indexedSinglePodSet.Obj()).
					OwnerReference(gvk, "sts", "sts-uid").
					WorkloadPriorityClassRef("high").
					Priority(100).
					Condition(pendingEvaluation).
					Condition(noReservation).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKey{Name: "sts", Namespace: "ns"},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonUpdatedWorkload,
					Message:   fmt.Sprintf("Updated workload priority class: ns/%s", GetWorkloadName("sts-uid", "sts")),
				},
			},
		},
		"should create workload when replicas > 0 and workload doesn't exist": {
			wantEvents: createdWorkloadEvents,
			stsKey:     client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("lq").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 1,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
		},
		"should copy configured labels and annotations into the created workload when CustomMetricLabels is enabled": {
			wantEvents:        createdWorkloadEvents,
			labelKeysToCopy:   sets.New("toCopyKey"),
			annotationsToCopy: sets.New("toCopyAnnotation"),
			stsKey:            client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Label("toCopyKey", "toCopyValue").
				Label("doNotCopyKey", "doNotCopyValue").
				Annotation("toCopyAnnotation", "toCopyValue").
				Annotation("doNotCopyAnnotation", "doNotCopyValue").
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Label("toCopyKey", "toCopyValue").
				Label("doNotCopyKey", "doNotCopyValue").
				Annotation("toCopyAnnotation", "toCopyValue").
				Annotation("doNotCopyAnnotation", "doNotCopyValue").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("lq").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 1,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Label("toCopyKey", "toCopyValue").
					Annotation("toCopyAnnotation", "toCopyValue").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
		},
		"should copy configured labels and annotations into the created workload when CustomMetricLabels is disabled": {
			wantEvents: createdWorkloadEvents,
			featureGates: map[featuregate.Feature]bool{
				features.CustomMetricLabels: false,
			},
			labelKeysToCopy:   sets.New("toCopyKey"),
			annotationsToCopy: sets.New("toCopyAnnotation"),
			stsKey:            client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Label("toCopyKey", "toCopyValue").
				Label("doNotCopyKey", "doNotCopyValue").
				Annotation("toCopyAnnotation", "toCopyValue").
				Annotation("doNotCopyAnnotation", "doNotCopyValue").
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Label("toCopyKey", "toCopyValue").
				Label("doNotCopyKey", "doNotCopyValue").
				Annotation("toCopyAnnotation", "toCopyValue").
				Annotation("doNotCopyAnnotation", "doNotCopyValue").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("lq").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 1,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Label("toCopyKey", "toCopyValue").
					Annotation("toCopyAnnotation", "toCopyValue").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
		},
		"should report a missing workload priority class and create no workload": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				WorkloadPriorityClass("missing-wpc").
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				WorkloadPriorityClass("missing-wpc").
				DeepCopy(),
			// missing-wpc is deliberately never created.
			wantErr: cmpopts.AnyError,
			wantEvents: []utiltesting.EventRecord{{
				Key:       types.NamespacedName{Name: "sts", Namespace: "ns"},
				EventType: corev1.EventTypeWarning,
				Reason:    jobframework.ReasonWorkloadPriorityClassNotFound,
				Message:   `WorkloadPriorityClass "missing-wpc" not found`,
			}},
		},
		"should create workload with TAS topology request when TAS enabled": {
			wantEvents: createdWorkloadEvents,
			stsKey:     client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("lq").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 1,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							Required:      new("cloud.com/block"),
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
		},
		"should create workload without topology request when TAS disabled": {
			wantEvents:   createdWorkloadEvents,
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
			stsKey:       client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("lq").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 1,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
		},
		"should not create workload when replicas == 0": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(0).
				Queue("lq").
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(0).
				Queue("lq").
				DeepCopy(),
		},
		"should not create workload when queue name is empty": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				DeepCopy(),
		},
		"should adopt legacy workload instead of creating duplicate when fallback enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableStatefulSetWorkloadNameFallback: false,
			},
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("", "sts")).
					Label(controllerconstants.QueueLabel, "lq").
					Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				DeepCopy(),
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("", "sts")).
					Label(controllerconstants.QueueLabel, "lq").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
		},
		"should create new UID-named workload and leave legacy workload unadopted when fallback disabled": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("", "sts"), "ns").
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("", "sts")).
					Label(controllerconstants.QueueLabel, "lq").
					Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				DeepCopy(),
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("", "sts")).
					Label(controllerconstants.QueueLabel, "lq").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("1").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(kueue.PodGroupPodIndexLabelAnnotation, appsv1.PodIndexLabel).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("", "sts"), "ns").
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("lq").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 1,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKey{Name: "sts", Namespace: "ns"},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message:   fmt.Sprintf("Created Workload: ns/%s", GetWorkloadName("sts-uid", "sts")),
				},
			},
		},
		"should list pods by legacy workload name when fallback enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableStatefulSetWorkloadNameFallback: false,
			},
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(0).
				Queue("lq").
				DeepCopy(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("", "sts"), "ns").
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("", "sts")).
					KueueFinalizer().
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(0).
				Queue("lq").
				DeepCopy(),
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("", "sts")).
					KueueFinalizer().
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("", "sts"), "ns").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Condition(metav1.Condition{
						Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadOnHold, Message: "StatefulSet scaled to zero; workload on hold",
					}).
					Condition(metav1.Condition{
						Type: kueue.WorkloadAdmitted, Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadAdmittedReasonNoReservation, Message: "The workload has no reservation",
					}).
					Obj(),
			},
		},
		"should ignore deleted pod": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(0).
				Queue("lq").
				DeepCopy(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(0).
				Queue("lq").
				DeepCopy(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					DeletionTimestamp(now).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					DeletionTimestamp(now).
					Obj(),
			},
		},
		"statefulset is deleted, pods should be ungated": {
			stsKey:      client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: nil,
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					Gate(podconstants.SchedulingGateName).
					KueueFinalizer().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					KueueFinalizer().
					Obj(),
			},
		},
		"statefulset with single AdmissionGatedBy gate should propagate to workload": {
			wantEvents: createdWorkloadEvents,
			stsKey:     client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("lq").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 1,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
		},
		"statefulset with multiple AdmissionGatedBy gates should propagate to workload": {
			wantEvents: createdWorkloadEvents,
			stsKey:     client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("lq").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 1,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
					Obj(),
			},
		},
		"should emit an event when the AdmissionGatedBy annotation is propagated to an existing workload": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKey{Name: "sts", Namespace: "ns"},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonUpdatedWorkload,
					Message:   `Updated workload AdmissionGatedBy to "example.com/controller1"`,
				},
			},
		},
		"should propagate the AdmissionGatedBy annotation and emit an event alongside an owner reference update": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKey{Name: "sts", Namespace: "ns"},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonUpdatedWorkload,
					Message:   `Updated workload AdmissionGatedBy to "example.com/controller1"`,
				},
			},
		},
		"should emit an event when the AdmissionGatedBy annotation changes value": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller2").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller2").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller2").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKey{Name: "sts", Namespace: "ns"},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonUpdatedWorkload,
					Message:   `Updated workload AdmissionGatedBy to "example.com/controller2"`,
				},
			},
		},
		"should not propagate the AdmissionGatedBy annotation to an existing workload nor emit an event when the feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.AdmissionGatedBy: false},
			stsKey:       client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
		},
		"statefulset with AdmissionGatedBy annotation but feature gate disabled should not propagate": {
			wantEvents:   createdWorkloadEvents,
			featureGates: map[featuregate.Feature]bool{features.AdmissionGatedBy: false},
			stsKey:       client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("lq").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 1,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
		},
		"should not propagate WaitForPodsReadyAnnotation annotation to an existing workload nor emit an event when feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: false},
			stsKey:       client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":100}`).
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":100}`).
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
		},
		"should warn about an invalid WaitForPodsReadyAnnotation when nothing else changes on an existing workload": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			stsKey:       client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":0}`).
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":0}`).
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					PodSets(*indexedSinglePodSet.Obj()).
					Queue("lq").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{{
				Key:       types.NamespacedName{Name: "sts", Namespace: "ns"},
				EventType: corev1.EventTypeWarning,
				Reason:    jobframework.ReasonInvalidWaitForPodsReady,
				Message:   "Ignored invalid WaitForPodsReady annotation: timeoutSeconds must be greater than 0",
			}},
		},
		"statefulset with WaitForPodsReadyAnnotation annotation but feature gate disabled should not propagate annotation": {
			wantEvents:   createdWorkloadEvents,
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: false},
			stsKey:       client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":100}`).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("lq").
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":100}`).
				DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("lq").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 1,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
		},
		"should set default values on pods": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("queue").
				Replicas(3).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("queue").
				Replicas(3).
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Queue("queue").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("3").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(kueue.PodGroupPodIndexLabelAnnotation, appsv1.PodIndexLabel).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 3,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKey{Name: "sts", Namespace: "ns"},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message:   fmt.Sprintf("Created Workload: ns/%s", GetWorkloadName("sts-uid", "sts")),
				},
			},
		},
		"should set default values with priority class on pods": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("queue").
				Replicas(3).
				WorkloadPriorityClass("high-priority").
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("queue").
				Replicas(3).
				WorkloadPriorityClass("high-priority").
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Obj(),
			},
			priorityClasses: []kueue.WorkloadPriorityClass{
				*utiltestingapi.MakeWorkloadPriorityClass("high-priority").PriorityValue(100).Obj(),
			},
			workloads: []kueue.Workload{},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Queue("queue").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("3").
					Label(controllerconstants.WorkloadPriorityClassLabel, "high-priority").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(kueue.PodGroupPodIndexLabelAnnotation, appsv1.PodIndexLabel).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("queue").
					WorkloadPriorityClassRef("high-priority").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(100).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 3,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKey{Name: "sts", Namespace: "ns"},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message:   fmt.Sprintf("Created Workload: ns/%s", GetWorkloadName("sts-uid", "sts")),
				},
			},
		},
		"should set default values without queue name when manageJobsWithoutQueueName": {
			manageJobsWithoutQueueName: true,
			stsKey:                     client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(3).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(3).
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("3").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(kueue.PodGroupPodIndexLabelAnnotation, appsv1.PodIndexLabel).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 3,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKey{Name: "sts", Namespace: "ns"},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message:   fmt.Sprintf("Created Workload: ns/%s", GetWorkloadName("sts-uid", "sts")),
				},
			},
		},
		"should label new pod with legacy name when legacy workload exists and fallback enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableStatefulSetWorkloadNameFallback: false,
			},
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("queue").
				Replicas(3).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("queue").
				Replicas(3).
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("", "sts"), "ns").
					PodSets(*indexedPodSet.Obj()).
					Queue("queue").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("", "sts"), "ns").
					PodSets(*indexedPodSet.Obj()).
					Queue("queue").
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Queue("queue").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("", "sts")).
					GroupTotalCount("3").
					PrebuiltWorkloadAnnotation(GetWorkloadName("", "sts")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(kueue.PodGroupPodIndexLabelAnnotation, appsv1.PodIndexLabel).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					Obj(),
			},
		},
		"should label new pod with GroupNameLabel when WorkloadIdentifierAnnotations disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadIdentifierAnnotations: false,
			},
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("queue").
				Replicas(3).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("queue").
				Replicas(3).
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Queue("queue").
					ManagedByKueueLabel().
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("3").
					PrebuiltWorkloadLabel(GetWorkloadName("sts-uid", "sts")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(kueue.PodGroupPodIndexLabelAnnotation, appsv1.PodIndexLabel).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 3,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKey{Name: "sts", Namespace: "ns"},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message:   fmt.Sprintf("Created Workload: ns/%s", GetWorkloadName("sts-uid", "sts")),
				},
			},
		},
		"should not update already defaulted suspended pod": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("queue").
				Replicas(3).
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("queue").
				Replicas(3).
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Queue("queue").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("3").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(kueue.PodGroupPodIndexLabelAnnotation, appsv1.PodIndexLabel).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Queue("queue").
					ManagedByKueueLabel().
					GroupNameAnnotation(GetWorkloadName("sts-uid", "sts")).
					GroupTotalCount("3").
					PrebuiltWorkloadAnnotation(GetWorkloadName("sts-uid", "sts")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(kueue.PodGroupPodIndexLabelAnnotation, appsv1.PodIndexLabel).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 3,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
			wantEvents: createdWorkloadEvents,
		},
		"should sync queue label only on pods that remain gated": {
			stsKey: client.ObjectKey{Name: "sts", Namespace: "ns"},
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("new-queue").
				Replicas(3).
				CurrentRevision("1").
				UpdateRevision("2").
				Obj(),
			wantStatefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Queue("new-queue").
				Replicas(3).
				CurrentRevision("1").
				UpdateRevision("2").
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Queue("old-queue").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					Label(appsv1.ControllerRevisionHashLabelKey, "2").
					Gate(podconstants.SchedulingGateName).
					Obj(),
				*testingjobspod.MakePod("pod2", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Queue("old-queue").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					Label(appsv1.ControllerRevisionHashLabelKey, "2").
					Obj(),
				*testingjobspod.MakePod("pod3", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Queue("old-queue").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					Label(appsv1.ControllerRevisionHashLabelKey, "1").
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Queue("new-queue").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					Label(appsv1.ControllerRevisionHashLabelKey, "2").
					Gate(podconstants.SchedulingGateName).
					Obj(),
				*testingjobspod.MakePod("pod2", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Queue("old-queue").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					Label(appsv1.ControllerRevisionHashLabelKey, "2").
					Obj(),
				*testingjobspod.MakePod("pod3", "ns").
					OwnerReferenceWithUID("sts", gvk, "sts-uid").
					Queue("new-queue").
					GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
					Label(appsv1.ControllerRevisionHashLabelKey, "1").
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
					JobUID("sts-uid").
					Queue("new-queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Priority(0).
					PodSets(kueue.PodSet{
						Name:  kueue.DefaultPodSetName,
						Count: 3,
						Template: corev1.PodTemplateSpec{
							Spec: *statefulsettesting.MakeStatefulSet("sts", "ns").Obj().Spec.Template.Spec.DeepCopy(),
						},
						TopologyRequest: &kueue.PodSetTopologyRequest{
							PodIndexLabel: new(appsv1.PodIndexLabel),
						},
					}).
					OwnerReference(gvk, "sts", "sts-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(controllerconstants.JobOwnerNameAnnotation, "sts").
					Obj(),
			},
			wantEvents: createdWorkloadEvents,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			clientBuilder := utiltesting.NewClientBuilder().
				WithStatusSubresource(&kueue.Workload{}).
				WithInterceptorFuncs(tc.interceptors)
			indexer := utiltesting.AsIndexer(clientBuilder)
			err := SetupIndexes(ctx, indexer)
			if err != nil {
				t.Fatalf("Could not setup indexes: %v", err)
			}

			objs := make([]client.Object, 0, len(tc.pods)+len(tc.workloads)+len(tc.priorityClasses)+1)
			if tc.statefulSet != nil {
				objs = append(objs, tc.statefulSet)
			}

			for _, p := range tc.pods {
				objs = append(objs, p.DeepCopy())
			}

			for _, wl := range tc.workloads {
				objs = append(objs, wl.DeepCopy())
			}

			for _, pc := range tc.priorityClasses {
				objs = append(objs, pc.DeepCopy())
			}

			kClient := clientBuilder.WithObjects(objs...).Build()

			recorder := &utiltesting.EventRecorder{}
			var opts []jobframework.Option
			if tc.manageJobsWithoutQueueName {
				opts = append(opts, jobframework.WithManageJobsWithoutQueueName(true))
			}
			if tc.labelKeysToCopy != nil {
				opts = append(opts, jobframework.WithLabelKeysToCopy(tc.labelKeysToCopy))
			}
			if tc.annotationsToCopy != nil {
				opts = append(opts, jobframework.WithAnnotationsToCopy(tc.annotationsToCopy))
			}
			reconciler, err := NewReconciler(ctx, kClient, indexer, recorder, opts...)
			if err != nil {
				t.Errorf("Error creating the reconciler: %v", err)
			}

			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: tc.stsKey})
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Reconcile returned error (-want,+got):\n%s", diff)
			}

			gotStatefulSet := &appsv1.StatefulSet{}
			err = kClient.Get(ctx, tc.stsKey, gotStatefulSet)
			if client.IgnoreNotFound(err) != nil {
				t.Fatalf("Could not get StatefuleSet after reconcile: %v", err)
			}
			if err != nil {
				gotStatefulSet = nil
			}

			if diff := cmp.Diff(tc.wantStatefulSet, gotStatefulSet, baseCmpOpts...); diff != "" {
				t.Errorf("StatefuleSet after reconcile (-want,+got):\n%s", diff)
			}

			gotPodList := &corev1.PodList{}
			if err := kClient.List(ctx, gotPodList); err != nil {
				t.Fatalf("Could not get PodList after reconcile: %v", err)
			}

			if diff := cmp.Diff(tc.wantPods, gotPodList.Items, baseCmpOpts...); diff != "" {
				t.Errorf("Pods after reconcile (-want,+got):\n%s", diff)
			}

			gotWorkloadList := &kueue.WorkloadList{}
			if err := kClient.List(ctx, gotWorkloadList); err != nil {
				t.Fatalf("Could not get WorkloadList after reconcile: %v", err)
			}

			if diff := cmp.Diff(tc.wantWorkloads, gotWorkloadList.Items, baseCmpOpts...); diff != "" {
				t.Errorf("Workloads after reconcile (-want,+got):\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents, cmpopts.EquateEmpty(), cmpopts.SortSlices(utiltesting.SortEvents)); diff != "" {
				t.Errorf("Events after reconcile (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestGetWorkloadName(t *testing.T) {
	testCases := map[string]struct {
		uid1      types.UID
		name1     string
		uid2      types.UID
		name2     string
		wantEqual bool
	}{
		"same name, different UIDs should produce different workload names": {
			uid1: "uid-aaa", name1: "prefix-abc12",
			uid2: "uid-bbb", name2: "prefix-abc12",
			wantEqual: false,
		},
		"different names, different UIDs should produce different workload names": {
			uid1: "uid-aaa", name1: "sts-one",
			uid2: "uid-bbb", name2: "sts-two",
			wantEqual: false,
		},
		"same name, same UID should produce same workload name": {
			uid1: "uid-aaa", name1: "sts",
			uid2: "uid-aaa", name2: "sts",
			wantEqual: true,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			got := GetWorkloadName(tc.uid1, tc.name1) == GetWorkloadName(tc.uid2, tc.name2)
			if got != tc.wantEqual {
				t.Errorf("GetWorkloadName(%q, %q) == GetWorkloadName(%q, %q) = %v, want %v",
					tc.uid1, tc.name1, tc.uid2, tc.name2, got, tc.wantEqual)
			}
		})
	}
}

func TestHandle(t *testing.T) {
	testCases := map[string]struct {
		obj  client.Object
		want bool
	}{
		"not a statefulset": {
			obj:  &corev1.Pod{},
			want: true,
		},
		"statefulset": {
			obj:  statefulsettesting.MakeStatefulSet("sts", metav1.NamespaceDefault),
			want: true,
		},
		"statefulset managed by another framework": {
			obj: statefulsettesting.MakeStatefulSet("sts", metav1.NamespaceDefault).
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, "test-framework").
				Obj(),
			want: false,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			r := Reconciler{}
			got := r.handle(tc.obj)
			if got != tc.want {
				t.Errorf("handle(%T) = %v, want %v", tc.obj, got, tc.want)
			}
		})
	}
}

func TestReconciler_ClearOnHoldSetsReason(t *testing.T) {
	scenarios := []map[featuregate.Feature]bool{
		{
			features.UnadmittedWorkloadsObservability: false,
		},
		{
			features.UnadmittedWorkloadsObservability: true,
		},
	}

	for _, scenario := range scenarios {
		t.Run(fmt.Sprintf("UnadmittedWorkloadsObservability enabled: %t", scenario[features.UnadmittedWorkloadsObservability]), func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, scenario)
			ctx, _ := utiltesting.ContextWithLog(t)

			sts := statefulsettesting.MakeStatefulSet("sts", "ns").
				UID("sts-uid").
				Replicas(1).
				Queue("lq").
				Obj()

			wl := utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadQuotaReserved,
					Status: metav1.ConditionFalse,
					Reason: kueue.WorkloadOnHold,
				}).
				Obj()

			clientBuilder := utiltesting.NewClientBuilder().
				WithObjects(sts, wl).
				WithStatusSubresource(sts, wl)
			indexer := utiltesting.AsIndexer(clientBuilder)
			err := SetupIndexes(ctx, indexer)
			if err != nil {
				t.Fatalf("Could not setup indexes: %v", err)
			}
			cl := clientBuilder.Build()

			reconciler, err := NewReconciler(ctx, cl, indexer, &utiltesting.EventRecorder{})
			if err != nil {
				t.Fatalf("NewReconciler() error: %v", err)
			}

			req := reconcile.Request{Namespace: "ns", Name: "sts"}
			_, err = reconciler.Reconcile(ctx, req)
			if err != nil {
				t.Fatalf("Reconcile() error: %v", err)
			}

			var gotWl kueue.Workload
			if err := cl.Get(ctx, types.NamespacedName{Namespace: "ns", Name: wl.Name}, &gotWl); err != nil {
				t.Fatalf("failed to get workload: %v", err)
			}

			//nolint:staticcheck // SA1019: fallback for the disabled feature gate.
			wantReason := kueue.WorkloadPending
			if scenario[features.UnadmittedWorkloadsObservability] {
				wantReason = kueue.WorkloadQuotaReservedReasonPendingEvaluation
			}

			cond := apimeta.FindStatusCondition(gotWl.Status.Conditions, kueue.WorkloadQuotaReserved)
			if cond == nil {
				t.Fatalf("QuotaReserved condition not found")
			}
			if cond.Status != metav1.ConditionFalse || cond.Reason != wantReason {
				t.Errorf("Unexpected QuotaReserved condition status/reason: got %s/%s, want False/%s", cond.Status, cond.Reason, wantReason)
			}
		})
	}
}

// TestReconcileDoesNotCancelTheWorkloadBranch pins that a failure while
// finalizing pods leaves the Workload branch's context alone. The two branches
// touch different objects, and under a derived context the second one's lookups
// fail as cancelled rather than for whatever they were about to find.
func TestReconcileDoesNotCancelTheWorkloadBranch(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)

	sts := statefulsettesting.MakeStatefulSet("sts", "ns").
		UID("sts-uid").
		Queue("lq").
		WorkloadPriorityClass("wpc").
		Obj()
	pod := testingjobspod.MakePod("pod1", "ns").
		OwnerReferenceWithUID("sts", gvk, "sts-uid").
		GroupNameLabel(GetWorkloadName("sts-uid", "sts")).
		Queue("old-lq").
		Gate(podconstants.SchedulingGateName).
		KueueFinalizer().
		Obj()
	wpc := utiltestingapi.MakeWorkloadPriorityClass("wpc").PriorityValue(100).Obj()

	var (
		finalizeFailed = make(chan struct{})
		once           sync.Once
		cancelledHere  atomic.Bool
		errNotOrdered  = errors.New("the finalizing branch never failed")
		errPodConflict = apierrors.NewConflict(corev1.Resource("pods"), "pod1", errors.New("conflict"))
	)

	clientBuilder := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, isPod := obj.(*corev1.Pod); isPod {
				once.Do(func() { close(finalizeFailed) })
				return errPodConflict
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		// The class lookup stands in for the whole Workload branch: it waits
		// for the other branch to fail, so a cancellation would have landed by
		// the time it looks.
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isClass := obj.(*kueue.WorkloadPriorityClass); isClass {
				if !utiltesting.AwaitBranch(finalizeFailed) {
					return errNotOrdered
				}
				if utiltesting.ObserveCancellation(ctx) {
					cancelledHere.Store(true)
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	indexer := utiltesting.AsIndexer(clientBuilder)
	if err := SetupIndexes(ctx, indexer); err != nil {
		t.Fatalf("Setting up indexes: %v", err)
	}
	kClient := clientBuilder.WithObjects(sts, pod, wpc).Build()

	reconciler, err := NewReconciler(ctx, kClient, indexer, &utiltesting.EventRecorder{})
	if err != nil {
		t.Fatalf("Creating the reconciler: %v", err)
	}
	_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(sts)})
	if errors.Is(err, errNotOrdered) {
		t.Fatalf("Reconcile() error = %v, so the branches never interleaved and the ordering below was not exercised", err)
	}
	if !errors.Is(err, errPodConflict) {
		t.Fatalf("Reconcile() error = %v, want %v", err, errPodConflict)
	}
	if cancelledHere.Load() {
		t.Error("the Workload branch ran under a context the finalization failure had cancelled")
	}
	// An uncancelled context is only half of it: the branch also has to have finished its work.
	created := &kueue.Workload{}
	if err := kClient.Get(ctx, client.ObjectKey{Name: GetWorkloadName("sts-uid", "sts"), Namespace: "ns"}, created); err != nil {
		t.Fatalf("Getting the Workload the branch was to make: %v", err)
	}
	if created.Spec.Priority == nil || *created.Spec.Priority != 100 {
		t.Errorf("created Workload priority = %v, want the class value 100", created.Spec.Priority)
	}
}
