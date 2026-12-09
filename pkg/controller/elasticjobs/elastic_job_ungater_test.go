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

package elasticjobs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	gocmp "github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	"k8s.io/component-base/metrics/testutil"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	coreindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/expectations"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var podCmpOpts = []gocmp.Option{
	cmpopts.EquateEmpty(),
	cmpopts.IgnoreFields(corev1.Pod{}, "TypeMeta", "ObjectMeta.ResourceVersion",
		"ObjectMeta.DeletionTimestamp"),
}

var rayClusterGVK = schema.GroupVersionKind{Group: "ray.io", Version: "v1", Kind: "RayCluster"}
var batchJobGVK = batchv1.SchemeGroupVersion.WithKind("Job")

const (
	headPodSet    kueue.PodSetReference = "head"
	workersPodSet kueue.PodSetReference = "workers"
)

func makeAdmittedTwoPodSetWorkload(now time.Time) *kueue.Workload {
	return utiltestingapi.MakeWorkload("wl", "ns").
		Finalizers(kueue.ResourceInUseFinalizerName).
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		ControllerReference(rayClusterGVK, "ray", "ray-uid").
		PodSets(
			*utiltestingapi.MakePodSet(headPodSet, 1).Request(corev1.ResourceCPU, "1").Obj(),
			*utiltestingapi.MakePodSet(workersPodSet, 2).Request(corev1.ResourceCPU, "1").Obj(),
		).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("cq").
				PodSets(
					utiltestingapi.MakePodSetAssignment(headPodSet).
						Assignment(corev1.ResourceCPU, "flavor", "1").
						Obj(),
					utiltestingapi.MakePodSetAssignment(workersPodSet).
						Assignment(corev1.ResourceCPU, "flavor", "2").
						Count(2).
						Obj(),
				).
				Obj(), now,
		).
		AdmittedAt(true, now).
		Obj()
}

func makeElasticPodForPodSet(name string, podSet kueue.PodSetReference) *testingpod.PodWrapper {
	return testingpod.MakePod(name, "ns").
		Annotation(kueue.WorkloadAnnotation, "wl").
		Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
		Label(constants.PodSetLabel, string(podSet))
}

func TestReconcile(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesForProvisioningRequests, true)
	now := time.Now().Truncate(time.Second)
	errPatchPod0 := errors.New("pod-0 patch error")
	errPatchPod2 := errors.New("pod-2 patch error")
	errGetWorkload := errors.New("workload get error")

	testCases := map[string]struct {
		workloads []kueue.Workload
		pods      []corev1.Pod
		// skipDefaultPodSetLabels prevents default PodSet labeling so tests can verify that unlabeled Pods remain gated.
		skipDefaultPodSetLabels bool
		expectUIDs              []types.UID
		reconcileKey            client.ObjectKey
		// patchErrs maps a Pod name to the error returned when patching it.
		patchErrs map[string]error
		// getErrs maps a Workload name to the error returned when the ungater gets it.
		getErrs map[string]error
		// beforeGet maps a Workload name to a write that lands right before the ungater gets that Workload.
		beforeGet map[string]func(ctx context.Context, c client.WithWatch) error
		// secondGetErrs maps a Workload name to the error returned when the ungater gets it for the second time.
		secondGetErrs map[string]error
		wantPods      []corev1.Pod
		wantErr       error
		// wantErrs lists errors that the returned error must all match.
		wantErrs []error
	}{
		"ungate single pod": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
			},
		},
		"keep pod gated while admission check is pending": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now,
					).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:  "provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		// The newer slice is on its way out: eviction sets its condition before
		// the reservation is released, so it still reports one. The older slice
		// is the one still holding capacity, and it grants a single pod.
		"an evicted slice does not set the ungating cap": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now.Add(-time.Minute),
					).
					AdmittedAt(true, now.Add(-time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-2", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "3").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					EvictedAt(now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-1", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
				*testingpod.MakePod("pod-1", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		// A deactivated workload keeps its admission until its eviction is recorded.
		// Its Pods must not start in the meantime.
		"keep pods gated while the admitted workload is deactivated": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Active(false).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		// The slice was deactivated after the scheduler picked its replacement, and the replacement was admitted.
		// The job reconciler deactivates the replacement, and its Pods must not start before that.
		"keep pods gated on a replacement admitted after the slice it replaces was deactivated": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now.Add(-time.Minute),
					).
					AdmittedAt(true, now.Add(-time.Minute)).
					Active(false).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-2", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "ns/wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		// The replacement is deleted between the two reads of the ungater, so the Pods stay gated.
		"keep pods gated when the replacement is gone before it is read again": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now.Add(-time.Minute),
					).
					AdmittedAt(true, now.Add(-time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-2", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "ns/wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			beforeGet: map[string]func(ctx context.Context, c client.WithWatch) error{
				"wl": func(ctx context.Context, c client.WithWatch) error {
					replacement := &kueue.Workload{}
					if err := c.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "wl-2"}, replacement); err != nil {
						return err
					}
					replacement.Finalizers = nil
					if err := c.Update(ctx, replacement); err != nil {
						return err
					}
					return c.Delete(ctx, replacement)
				},
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		// The replacement is evicted between the two reads of the ungater, so the Pods stay gated.
		"keep pods gated when the replacement is evicted before it is read again": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now.Add(-time.Minute),
					).
					AdmittedAt(true, now.Add(-time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-2", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "ns/wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			beforeGet: map[string]func(ctx context.Context, c client.WithWatch) error{
				"wl": func(ctx context.Context, c client.WithWatch) error {
					replacement := &kueue.Workload{}
					if err := c.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "wl-2"}, replacement); err != nil {
						return err
					}
					replacement.Status.Conditions = append(replacement.Status.Conditions, metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						LastTransitionTime: metav1.NewTime(now),
					})
					return c.Status().Update(ctx, replacement)
				},
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		// The replacement is finished between the two reads of the ungater, so the Pods stay gated.
		"keep pods gated when the replacement is finished before it is read again": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now.Add(-time.Minute),
					).
					AdmittedAt(true, now.Add(-time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-2", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "ns/wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			beforeGet: map[string]func(ctx context.Context, c client.WithWatch) error{
				"wl": func(ctx context.Context, c client.WithWatch) error {
					replacement := &kueue.Workload{}
					if err := c.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "wl-2"}, replacement); err != nil {
						return err
					}
					replacement.Status.Conditions = append(replacement.Status.Conditions, metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             "OutOfSync",
						LastTransitionTime: metav1.NewTime(now),
					})
					return c.Status().Update(ctx, replacement)
				},
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		// The replacement loses its admission between the two reads of the ungater, so the Pods stay gated.
		"keep pods gated when the replacement loses its admission before it is read again": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now.Add(-time.Minute),
					).
					AdmittedAt(true, now.Add(-time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-2", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "ns/wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			beforeGet: map[string]func(ctx context.Context, c client.WithWatch) error{
				"wl": func(ctx context.Context, c client.WithWatch) error {
					replacement := &kueue.Workload{}
					if err := c.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "wl-2"}, replacement); err != nil {
						return err
					}
					apimeta.SetStatusCondition(&replacement.Status.Conditions, metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             "NoReservation",
						LastTransitionTime: metav1.NewTime(now),
					})
					return c.Status().Update(ctx, replacement)
				},
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		// The replacement cannot be read the second time, so the Pods stay gated and the reconcile is retried.
		"keep pods gated when the replacement cannot be read again": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now.Add(-time.Minute),
					).
					AdmittedAt(true, now.Add(-time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-2", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "ns/wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			secondGetErrs: map[string]error{"wl-2": errGetWorkload},
			wantErr:       errGetWorkload,
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		// The slice is deactivated, and the job reconciler deactivates the replacement and finishes the slice, between the two reads of the ungater.
		// The ungater reads the finished slice, so it reads the replacement again and keeps the Pods gated.
		"keep pods gated when the replacement is deactivated before the finish of the slice it replaces is read": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now.Add(-time.Minute),
					).
					AdmittedAt(true, now.Add(-time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-2", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "ns/wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			beforeGet: map[string]func(ctx context.Context, c client.WithWatch) error{
				"wl": func(ctx context.Context, c client.WithWatch) error {
					replacement := &kueue.Workload{}
					if err := c.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "wl-2"}, replacement); err != nil {
						return err
					}
					replacement.Spec.Active = new(false)
					if err := c.Update(ctx, replacement); err != nil {
						return err
					}
					replaced := &kueue.Workload{}
					if err := c.Get(ctx, client.ObjectKey{Namespace: "ns", Name: "wl"}, replaced); err != nil {
						return err
					}
					replaced.Spec.Active = new(false)
					if err := c.Update(ctx, replaced); err != nil {
						return err
					}
					replaced.Status.Conditions = append(replaced.Status.Conditions, metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						LastTransitionTime: metav1.NewTime(now),
					})
					return c.Status().Update(ctx, replaced)
				},
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		// The slice was finished as replaced before it was deactivated, so its deactivation does not hold back the replacement.
		"ungate pods on a replacement whose slice was finished before its deactivation": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now.Add(-time.Minute),
					).
					AdmittedAt(true, now.Add(-time.Minute)).
					Active(false).
					FinishedAt(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-2", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "ns/wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl-2").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
			},
		},
		// The job reconciler marked the replacement for a handover and failed to deactivate it, and then the user reactivated the slice.
		// The next reconcile of the job keeps the slice and cancels the replacement, so the Pods must not start on the replacement before that.
		"keep pods gated on a marked replacement whose slice was reactivated before it was finished": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now.Add(-time.Minute),
					).
					AdmittedAt(true, now.Add(-time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-2", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "ns/wl").
					Annotation(workloadslicing.WorkloadSliceDeactivatedForHandover, "ns/wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		// The handover finished the slice and deactivated the replacement, and then the user reactivated the replacement.
		// The replacement is the job's workload, so its mark no longer holds back its Pods.
		"ungate pods on a marked replacement whose slice was finished": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now.Add(-time.Minute),
					).
					AdmittedAt(true, now.Add(-time.Minute)).
					Active(false).
					FinishedAt(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-2", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "ns/wl").
					Annotation(workloadslicing.WorkloadSliceDeactivatedForHandover, "ns/wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl-2").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
			},
		},
		// The slice that the replacement replaces cannot be read, so the Pods stay gated and the reconcile is retried.
		"keep pods gated when the slice that the replacement replaces cannot be read": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now.Add(-time.Minute),
					).
					AdmittedAt(true, now.Add(-time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-2", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "ns/wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			getErrs: map[string]error{"wl": errGetWorkload},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantErr: errGetWorkload,
		},
		"ungate multiple pods": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "3").
								Count(3).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-1", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-2", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
				*testingpod.MakePod("pod-1", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
				*testingpod.MakePod("pod-2", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
			},
		},
		"ungates lowest completion-index pods first when the job-completion-index label is present": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(batchJobGVK, "job", "job-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			// Pod names sort alphabetically in the opposite order of their completion
			// index, so a name-only sort would ungate the wrong (higher-index) pods first.
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-a", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Label(batchv1.JobCompletionIndexAnnotation, "3").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-b", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Label(batchv1.JobCompletionIndexAnnotation, "2").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-c", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Label(batchv1.JobCompletionIndexAnnotation, "1").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-d", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Label(batchv1.JobCompletionIndexAnnotation, "0").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-a", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Label(batchv1.JobCompletionIndexAnnotation, "3").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-b", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Label(batchv1.JobCompletionIndexAnnotation, "2").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-c", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Label(batchv1.JobCompletionIndexAnnotation, "1").
					Obj(),
				*testingpod.MakePod("pod-d", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Label(batchv1.JobCompletionIndexAnnotation, "0").
					Obj(),
			},
		},
		"falls back to name order when any pod is missing the completion index": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(batchJobGVK, "job", "job-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Count(1).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			// pod-a has no completion-index label, so the whole PodSet is ordered by
			// name and pod-a is ungated even though pod-z carries an index.
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-a", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-z", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Label(batchv1.JobCompletionIndexAnnotation, "2").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-a", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
				*testingpod.MakePod("pod-z", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Label(batchv1.JobCompletionIndexAnnotation, "2").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		"ranks: respect PodIndexOffsetAnnotation for grouped PodSets": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(
						*utiltestingapi.MakePodSet(headPodSet, 1).Request(corev1.ResourceCPU, "1").
							UnconstrainedTopologyRequest().PodSetGroup("group").Obj(),
						*utiltestingapi.MakePodSet(workersPodSet, 2).Request(corev1.ResourceCPU, "1").
							UnconstrainedTopologyRequest().PodSetGroup("group").
							PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).Obj(),
					).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(
								utiltestingapi.MakePodSetAssignment(headPodSet).
									Assignment(corev1.ResourceCPU, "flavor", "1").
									Obj(),
								utiltestingapi.MakePodSetAssignment(workersPodSet).
									Assignment(corev1.ResourceCPU, "flavor", "2").
									Count(1).
									Obj(),
							).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			// Both PodSets belong to "group", so PodSetRankOffsets computes offset 1 for workers (after head).
			// Worker pods carry PodIndexOffsetAnnotation "0", overriding that group offset.
			// Without the override, completion index 0 would produce rank 0 - 1 = -1 (out-of-bounds error),
			// falling back to name order and ungating worker-a (index 1) instead of worker-b (index 0).
			pods: []corev1.Pod{
				*makeElasticPodForPodSet("worker-a", workersPodSet).
					Annotation(kueue.PodIndexOffsetAnnotation, "0").
					Label(batchv1.JobCompletionIndexAnnotation, "1").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*makeElasticPodForPodSet("worker-b", workersPodSet).
					Annotation(kueue.PodIndexOffsetAnnotation, "0").
					Label(batchv1.JobCompletionIndexAnnotation, "0").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*makeElasticPodForPodSet("worker-a", workersPodSet).
					Annotation(kueue.PodIndexOffsetAnnotation, "0").
					Label(batchv1.JobCompletionIndexAnnotation, "1").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*makeElasticPodForPodSet("worker-b", workersPodSet).
					Annotation(kueue.PodIndexOffsetAnnotation, "0").
					Label(batchv1.JobCompletionIndexAnnotation, "0").
					Obj(),
			},
		},
		"ranks: fall back to name ordering when PodIndexOffsetAnnotation is invalid": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(
						*utiltestingapi.MakePodSet(workersPodSet, 2).Request(corev1.ResourceCPU, "1").
							UnconstrainedTopologyRequest().
							PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).Obj(),
					).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(
								utiltestingapi.MakePodSetAssignment(workersPodSet).
									Assignment(corev1.ResourceCPU, "flavor", "2").
									Count(1).
									Obj(),
							).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*makeElasticPodForPodSet("worker-a", workersPodSet).
					Annotation(kueue.PodIndexOffsetAnnotation, "invalid").
					Label(batchv1.JobCompletionIndexAnnotation, "1").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*makeElasticPodForPodSet("worker-b", workersPodSet).
					Annotation(kueue.PodIndexOffsetAnnotation, "invalid").
					Label(batchv1.JobCompletionIndexAnnotation, "0").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*makeElasticPodForPodSet("worker-a", workersPodSet).
					Annotation(kueue.PodIndexOffsetAnnotation, "invalid").
					Label(batchv1.JobCompletionIndexAnnotation, "1").
					Obj(),
				*makeElasticPodForPodSet("worker-b", workersPodSet).
					Annotation(kueue.PodIndexOffsetAnnotation, "invalid").
					Label(batchv1.JobCompletionIndexAnnotation, "0").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		"ungate pods independently per podset": {
			workloads: []kueue.Workload{
				*makeAdmittedTwoPodSetWorkload(now),
			},
			pods: []corev1.Pod{
				*makeElasticPodForPodSet("head-0", headPodSet).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*makeElasticPodForPodSet("head-1", headPodSet).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*makeElasticPodForPodSet("worker-0", workersPodSet).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*makeElasticPodForPodSet("worker-1", workersPodSet).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*makeElasticPodForPodSet("worker-2", workersPodSet).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*makeElasticPodForPodSet("head-0", headPodSet).Obj(),
				*makeElasticPodForPodSet("head-1", headPodSet).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*makeElasticPodForPodSet("worker-0", workersPodSet).Obj(),
				*makeElasticPodForPodSet("worker-1", workersPodSet).Obj(),
				*makeElasticPodForPodSet("worker-2", workersPodSet).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		"do not share spare capacity between podsets": {
			workloads: []kueue.Workload{
				*makeAdmittedTwoPodSetWorkload(now),
			},
			pods: []corev1.Pod{
				*makeElasticPodForPodSet("head-running", headPodSet).Obj(),
				*makeElasticPodForPodSet("head-waiting", headPodSet).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*makeElasticPodForPodSet("worker-waiting", workersPodSet).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*makeElasticPodForPodSet("head-running", headPodSet).Obj(),
				*makeElasticPodForPodSet("head-waiting", headPodSet).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*makeElasticPodForPodSet("worker-waiting", workersPodSet).Obj(),
			},
		},
		"terminal pod frees capacity only in its podset": {
			workloads: []kueue.Workload{
				*makeAdmittedTwoPodSetWorkload(now),
			},
			pods: []corev1.Pod{
				*makeElasticPodForPodSet("head-succeeded", headPodSet).
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*makeElasticPodForPodSet("head-waiting", headPodSet).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*makeElasticPodForPodSet("worker-running-0", workersPodSet).
					StatusPhase(corev1.PodRunning).
					Obj(),
				*makeElasticPodForPodSet("worker-running-1", workersPodSet).
					StatusPhase(corev1.PodRunning).
					Obj(),
				*makeElasticPodForPodSet("worker-waiting", workersPodSet).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*makeElasticPodForPodSet("head-succeeded", headPodSet).
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*makeElasticPodForPodSet("head-waiting", headPodSet).Obj(),
				*makeElasticPodForPodSet("worker-running-0", workersPodSet).
					StatusPhase(corev1.PodRunning).
					Obj(),
				*makeElasticPodForPodSet("worker-running-1", workersPodSet).
					StatusPhase(corev1.PodRunning).
					Obj(),
				*makeElasticPodForPodSet("worker-waiting", workersPodSet).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		"do not ungate pod without podset label": {
			skipDefaultPodSetLabels: true,
			workloads: []kueue.Workload{
				*makeAdmittedTwoPodSetWorkload(now),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		"skip already ungated pods": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-gated", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-ungated", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-gated", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
				*testingpod.MakePod("pod-ungated", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
			},
		},
		"succeeded pod does not consume granted count": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-succeeded", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*testingpod.MakePod("pod-replacement", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-replacement", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
				*testingpod.MakePod("pod-succeeded", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
		},
		"failed pod does not consume granted count": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-failed", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*testingpod.MakePod("pod-replacement", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-failed", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*testingpod.MakePod("pod-replacement", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
			},
		},
		"running pod consumes granted count": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-running", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					StatusPhase(corev1.PodRunning).
					Obj(),
				*testingpod.MakePod("pod-gated", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-gated", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-running", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					StatusPhase(corev1.PodRunning).
					Obj(),
			},
		},
		"no-op for non-admitted workload": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		"no-op for non-elastic workload": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		"workload not found": {
			workloads: []kueue.Workload{},
			wantErr:   nil,
		},
		"pending expectations blocks reconcile": {
			expectUIDs: []types.UID{"pending-uid"},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantErr: errPendingUngateOps,
		},
		"reconciling latest admitted slice ungates pods minted by the previous slice": {
			// Surplus scale-up pods stay annotated with the chain-root workload
			// name (the template was stamped at the root slice's admission), but
			// they all share the same WorkloadSliceNameAnnotation. The reconcile
			// of the latest admitted slice ("wl-slice-1") therefore sees both pods
			// via the WorkloadSliceNameKey index and ungates them up to its own
			// granted count, regardless of which past slice they were minted by.
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-slice-1", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:  "provisioning",
						State: kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{{
							Name: kueue.DefaultPodSetName,
							Annotations: map[string]string{
								autoscaling.ProvisioningRequestPodAnnotationKey: "wl-slice-1-provisioning-1",
								autoscaling.ProvisioningClassPodAnnotationKey:   "atomic",
							},
							NodeSelector: map[string]string{
								"cloud.example.com/provisioning-request": "current-booking",
							},
						}},
					}).
					Obj(),
				// Root slice, now Finished by the replacement. It is the chain key
				// (reconcile target) and persists for the life of the job, so the
				// ungater can load it to find the owning job and resolve the chain.
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					FinishedAt(now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-from-parent", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(autoscaling.ProvisioningRequestPodAnnotationKey, "wl-provisioning-1").
					Annotation(autoscaling.ProvisioningClassPodAnnotationKey, "atomic").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-from-scale-up", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl-slice-1").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				// A stale immutable consume value must keep the pod gated; it
				// cannot consume capacity from the replacement PRQ.
				*testingpod.MakePod("pod-from-parent", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(autoscaling.ProvisioningRequestPodAnnotationKey, "wl-provisioning-1").
					Annotation(autoscaling.ProvisioningClassPodAnnotationKey, "atomic").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				// A compatible gated pod receives the current request identity,
				// its provisioning class and selector before its elastic gate is
				// removed. The class is stamped too because this pod was created
				// before the template carried it.
				*testingpod.MakePod("pod-from-scale-up", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl-slice-1").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(autoscaling.ProvisioningRequestPodAnnotationKey, "wl-slice-1-provisioning-1").
					Annotation(autoscaling.ProvisioningClassPodAnnotationKey, "atomic").
					NodeSelector("cloud.example.com/provisioning-request", "current-booking").
					Obj(),
			},
		},
		"ungates when active slice has no provisioning admission check": {
			// Leftover consume annotations must not permanently gate pods when
			// the active slice has no ProvisioningRequest PodSetUpdates.
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(autoscaling.ProvisioningRequestPodAnnotationKey, "stale-request").
					Annotation(autoscaling.ProvisioningClassPodAnnotationKey, "atomic").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Annotation(autoscaling.ProvisioningRequestPodAnnotationKey, "stale-request").
					Annotation(autoscaling.ProvisioningClassPodAnnotationKey, "atomic").
					Obj(),
			},
		},
		"preserve topology gate when ungating elastic gate": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					TopologySchedulingGate().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					TopologySchedulingGate().
					Obj(),
			},
		},
		"skip surplus pods over quota during scale-up": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
				// Replacement slice for the scale-up to 3 replicas; still Pending
				// because it does not fit the ClusterQueue quota.
				*utiltestingapi.MakeWorkload("wl-slice-1", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			// All pods carry the chain-root workload name, as they are minted from
			// the RayCluster template stamped at the root slice's admission.
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-1", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-2", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			// Only the single granted replica is ungated; the surplus stays gated.
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
				*testingpod.MakePod("pod-1", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-2", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		"skip surplus pods over quota during scale-down": {
			// Workload was admitted with count 2, then the job scaled down to
			// count 1. The ungater uses the minimum of requested and admitted
			// counts, ungating only up to the scaled-down requested count.
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-1", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
				*testingpod.MakePod("pod-1", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		"no-op for finished slice": {
			// Slice replacement marks the previous slice Finished while keeping
			// its Admitted and QuotaReserved conditions True. Reconciling the chain
			// must not ungate any pods using this slice's stale count: the shared lookup
			// skips finished slices and, with no other live slice in the chain,
			// returns nil so nothing is ungated.
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "3").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					FinishedAt(now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
		},
		"ungate surplus once replacement admitted": {
			// The replacement slice ("wl-slice-1") becomes the latest admitted
			// slice on scale-up to 3 replicas. Reconciling by the chain key
			// resolves it as the active slice and ungates the surplus pods that
			// were stuck during scale-up — including the ones still carrying the
			// chain-root name in their WorkloadAnnotation. All slices share the
			// chain key, so the workload order in the fixture does not matter.
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-slice-1", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "3").
								Count(3).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
				// Root slice, now Finished by the replacement. Kept so the test
				// fixture matches a real chain, even though the reconcile target
				// is the replacement above.
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					FinishedAt(now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-1", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-2", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl-slice-1").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
				*testingpod.MakePod("pod-1", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl-slice-1").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
				*testingpod.MakePod("pod-2", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl-slice-1").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
			},
		},
		"redirects from finished origin slice to active replacement": {
			// Reproduces the scale-rollover stall: an enqueued reconcile (e.g. a
			// requeue after a pod-patch conflict lost the race to the TAS ungater)
			// can re-run against the origin slice after it finished as part of the
			// scale-up. Reconcile must redirect to the chain's current active slice
			// and ungate, not bail on the finished slice and wait for a resync.
			workloads: []kueue.Workload{
				// Origin slice: admitted at parallelism 1, then finished when the
				// scale-up replacement took over.
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "1").
								Obj()).
							Obj(), now.Add(-time.Minute),
					).
					AdmittedAt(true, now.Add(-time.Minute)).
					Finished().
					Obj(),
				// Active slice: the scale-up replacement, admitted at parallelism 2,
				// still pointing back at the origin name via the slice annotation.
				*utiltestingapi.MakeWorkload("wl-2", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "2").
								Count(2).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			// Origin granted 1, replacement granted 2; ungating both requires the replacement's admission.
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-1", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			// Reconcile keyed on the FINISHED origin slice, as a conflict-requeue would.
			reconcileKey: client.ObjectKey{Name: "wl", Namespace: "ns"},
			// The workload annotation is refreshed to the active replacement
			// ("wl-2"), not left pointing at the finished, potentially-GC'd
			// origin: it is Kueue-owned and mutable, unlike the PRQ consume/class
			// identity. The stable workload-slice-name annotation still tracks
			// the origin ("wl") since that identifies the chain, not a single
			// admission.
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl-2").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
				*testingpod.MakePod("pod-1", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl-2").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
			},
		},
		"failed pod patches are all reported and do not block the other pods": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "flavor", "3").
								Count(3).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-1", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-2", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			patchErrs: map[string]error{
				"pod-0": errPatchPod0,
				"pod-2": errPatchPod2,
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
				*testingpod.MakePod("pod-1", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Obj(),
				*testingpod.MakePod("pod-2", "ns").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			wantErrs: []error{errPatchPod0, errPatchPod2},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)

			// Real elastic pods always carry the PodSet label; default it here so the
			// per-PodSet ungating cap has a key to match against.
			if !tc.skipDefaultPodSetLabels {
				for i := range tc.pods {
					ensureDefaultPodSetLabel(&tc.pods[i])
				}
				for i := range tc.wantPods {
					ensureDefaultPodSetLabel(&tc.wantPods[i])
				}
			}

			gets := make(map[string]int)
			clientBuilder := utiltesting.NewClientBuilder().
				WithIndex(&corev1.Pod{}, coreindexer.WorkloadSliceNameKey, coreindexer.IndexPodWorkloadSliceName).
				WithIndex(&kueue.Workload{}, coreindexer.OwnerReferenceIndexKey(rayClusterGVK), coreindexer.WorkloadOwnerIndexFunc(rayClusterGVK)).
				WithIndex(&kueue.Workload{}, coreindexer.OwnerReferenceIndexKey(batchJobGVK), coreindexer.WorkloadOwnerIndexFunc(batchJobGVK)).
				WithIndex(&kueue.Workload{}, coreindexer.WorkloadSliceNameKey, coreindexer.IndexWorkloadSliceName).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, clnt client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, isWorkload := obj.(*kueue.Workload); isWorkload {
							if err, ok := tc.getErrs[key.Name]; ok {
								return err
							}
							gets[key.Name]++
							if err, ok := tc.secondGetErrs[key.Name]; ok && gets[key.Name] == 2 {
								return err
							}
							if write, ok := tc.beforeGet[key.Name]; ok {
								delete(tc.beforeGet, key.Name)
								if err := write(ctx, clnt); err != nil {
									return err
								}
							}
						}
						return clnt.Get(ctx, key, obj, opts...)
					},
					Patch: func(ctx context.Context, clnt client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
						if err, ok := tc.patchErrs[obj.GetName()]; ok {
							return err
						}
						// The fake client doesn't handle MergePatch for slice fields correctly.
						// The obj already has the mutation applied by utilclient.Patch, so Update works.
						return clnt.Update(ctx, obj)
					},
				})

			for i := range tc.pods {
				clientBuilder = clientBuilder.WithObjects(&tc.pods[i])
			}
			for i := range tc.workloads {
				clientBuilder = clientBuilder.WithStatusSubresource(&tc.workloads[i])
			}

			kClient := clientBuilder.Build()
			for i := range tc.workloads {
				if err := kClient.Create(ctx, &tc.workloads[i]); err != nil {
					t.Fatalf("Could not create workload: %v", err)
				}
			}

			ungater := &elasticJobUngater{
				client:            kClient,
				clock:             testingclock.NewFakeClock(now),
				expectationsStore: expectations.NewStore(ControllerName),
			}

			if len(tc.workloads) == 0 {
				_, err := ungater.Reconcile(ctx, reconcile.Request{
					Name: "missing", Namespace: "ns",
				})
				if diff := gocmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
					t.Errorf("Reconcile returned error (-want,+got):\n%s", diff)
				}
				return
			}

			// The ungater now reconciles by the chain's ACTIVE slice: the enqueue
			// handlers resolve it via FindLatestAdmittedWorkload, so mirror that here to pick the
			// request key. Expectations stay keyed by the stable chain key (the
			// active slice's origin name).
			active, err := workloadslicing.FindLatestAdmittedWorkload(ctx, kClient, &tc.workloads[0], false)
			if err != nil {
				t.Fatalf("resolving active slice: %v", err)
			}
			if active == nil {
				active = &tc.workloads[0]
			}
			key := types.NamespacedName{Namespace: active.Namespace, Name: active.Name}
			if tc.reconcileKey != (client.ObjectKey{}) {
				key = tc.reconcileKey
			}
			sliceKey := types.NamespacedName{Namespace: active.Namespace, Name: workloadslicing.SliceName(active)}
			if len(tc.expectUIDs) > 0 {
				ungater.expectationsStore.ExpectUIDs(log, sliceKey, tc.expectUIDs)
			}

			_, err = ungater.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			if len(tc.wantErrs) > 0 {
				for _, want := range tc.wantErrs {
					if !errors.Is(err, want) {
						t.Errorf("Reconcile returned error %v, want it to match %v", err, want)
					}
				}
			} else if diff := gocmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Reconcile returned error (-want,+got):\n%s", diff)
			}

			var gotPods corev1.PodList
			if err := kClient.List(ctx, &gotPods); err != nil {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("Could not list pods after reconcile: %v", err)
				}
			}
			if diff := gocmp.Diff(tc.wantPods, gotPods.Items, podCmpOpts...); diff != "" {
				t.Errorf("Pods after reconcile (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestProvisioningRequestFeatureGateDisabled(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesForProvisioningRequests, false)

	wl := utiltestingapi.MakeWorkload("wl", "ns").
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		AdmissionChecks(kueue.AdmissionCheckState{
			Name:  "provisioning",
			State: kueue.CheckStateReady,
			PodSetUpdates: []kueue.PodSetUpdate{{
				Name: "main",
				Annotations: map[string]string{
					autoscaling.ProvisioningRequestPodAnnotationKey: "new-request",
				},
			}},
		}).
		Obj()
	pod := testingpod.MakePod("pod", "ns").
		Label(constants.PodSetLabel, "main").
		Annotation(autoscaling.ProvisioningRequestPodAnnotationKey, "old-request").
		Obj()

	update, err := admissionUpdateForPodSet(wl, "main")
	if err != nil {
		t.Fatalf("admissionUpdateForPodSet() error: %v", err)
	}
	if _, found := update.annotations[kueue.WorkloadAnnotation]; found {
		t.Error("feature-disabled update contains mutable workload identity")
	}
	if podAdmissionCompatible(pod, update) {
		t.Error("feature-disabled compatibility should preserve the legacy annotation conflict")
	}
}

func TestShouldUngate(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	admittedElasticWorkload := func() *utiltestingapi.WorkloadWrapper {
		return utiltestingapi.MakeWorkload("wl", "ns").
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
			AdmittedAt(true, now)
	}

	testCases := map[string]struct {
		workload *kueue.Workload
		want     bool
	}{
		"fully admitted elastic workload": {
			workload: admittedElasticWorkload().Obj(),
			want:     true,
		},
		"quota reserved with pending admission check": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "provisioning",
					State: kueue.CheckStatePending,
				}).
				Obj(),
		},
		"finished admitted elastic workload": {
			workload: admittedElasticWorkload().FinishedAt(now).Obj(),
		},
		"deactivated admitted elastic workload": {
			workload: admittedElasticWorkload().Active(false).Obj(),
		},
		"admitted non-elastic workload": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				AdmittedAt(true, now).
				Obj(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if got := shouldUngate(tc.workload); got != tc.want {
				t.Errorf("shouldUngate() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUpdatePredicate(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	elasticWorkload := utiltestingapi.MakeWorkload("wl", "ns").
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
		AdmittedAt(true, now)

	testCases := map[string]struct {
		oldWorkload *kueue.Workload
		newWorkload *kueue.Workload
		want        bool
	}{
		"admitted elastic workload": {
			oldWorkload: elasticWorkload.Clone().Obj(),
			newWorkload: elasticWorkload.Clone().Obj(),
			want:        true,
		},
		"deactivated admitted elastic workload": {
			oldWorkload: elasticWorkload.Clone().Obj(),
			newWorkload: elasticWorkload.Clone().Active(false).Obj(),
		},
		// The finish can release the Pods of the slice that replaces it.
		"deactivated elastic workload is finished": {
			oldWorkload: elasticWorkload.Clone().Active(false).Obj(),
			newWorkload: elasticWorkload.Clone().Active(false).FinishedAt(now).Obj(),
			want:        true,
		},
		"finished elastic workload is updated": {
			oldWorkload: elasticWorkload.Clone().FinishedAt(now).Obj(),
			newWorkload: elasticWorkload.Clone().FinishedAt(now).Active(false).Obj(),
		},
		"non-elastic workload is finished": {
			oldWorkload: utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			newWorkload: utiltestingapi.MakeWorkload("wl", "ns").FinishedAt(now).Obj(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ungater := &elasticJobUngater{}
			got := ungater.Update(event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: tc.oldWorkload, ObjectNew: tc.newWorkload})
			if got != tc.want {
				t.Errorf("Update() = %v, want %v", got, tc.want)
			}
		})
	}
}

// ensureDefaultPodSetLabel sets the default PodSet label on the pod unless it
// already carries one. Elastic pods always have this label in practice (set
// when the job is started), and the ungater relies on it to cap ungating per
// PodSet to the granted quota.
func ensureDefaultPodSetLabel(p *corev1.Pod) {
	if p.Labels == nil {
		p.Labels = map[string]string{}
	}
	if _, ok := p.Labels[constants.PodSetLabel]; !ok {
		p.Labels[constants.PodSetLabel] = string(kueue.DefaultPodSetName)
	}
}

func TestRecordPodSchedulingGateRemovalSeconds(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesForProvisioningRequests, true)
	const (
		rfName = "rf"
		cqName = "cq"
	)

	now := time.Now().Truncate(time.Second)

	testCases := map[string]struct {
		// cqTeam is the ClusterQueue team label the recorded series should carry.
		cqTeam             string
		pods               []corev1.Pod
		workloads          []kueue.Workload
		wantPods           []corev1.Pod
		wantMetricsCount   uint64
		wantMetricsSeconds float64
		wantErr            error
	}{
		"one workload with one pod (no group)": {
			pods: []corev1.Pod{
				*testingpod.MakePod("pod", corev1.NamespaceDefault).
					Annotation(kueue.WorkloadAnnotation, "wl").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", corev1.NamespaceDefault).Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(cqName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, rfName, "1").
								Obj()).
							Obj(), now.Add(-2*time.Second),
					).
					AdmittedAt(true, now.Add(-2*time.Second)).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod", corev1.NamespaceDefault).
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					Obj(),
			},
			wantMetricsCount:   1,
			wantMetricsSeconds: 2,
			wantErr:            nil,
		},
		"one workload with one pod; the series carries the admitting ClusterQueue's custom label": {
			cqTeam: "red",
			pods: []corev1.Pod{
				*testingpod.MakePod("pod", corev1.NamespaceDefault).
					Annotation(kueue.WorkloadAnnotation, "wl").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					Gate(kueue.ElasticJobSchedulingGate).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", corev1.NamespaceDefault).Finalizers(kueue.ResourceInUseFinalizerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(rayClusterGVK, "ray", "ray-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(cqName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, rfName, "1").
								Obj()).
							Obj(), now.Add(-2*time.Second),
					).
					AdmittedAt(true, now.Add(-2*time.Second)).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod", corev1.NamespaceDefault).
					Annotation(kueue.WorkloadAnnotation, "wl").
					Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					Obj(),
			},
			wantMetricsCount:   1,
			wantMetricsSeconds: 2,
			wantErr:            nil,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			metrics.ClearClusterQueueMetrics(cqName)

			ctx, _ := utiltesting.ContextWithLog(t)

			clientBuilder := utiltesting.
				NewClientBuilder().
				WithLists(&corev1.PodList{Items: tc.pods}).
				WithLists(&kueue.WorkloadList{Items: tc.workloads}).
				WithStatusSubresource(&kueue.Workload{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				})

			if err := indexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder)); err != nil {
				t.Fatalf("Could not setup indexes: %v", err)
			}
			if err := utiltesting.AsIndexer(clientBuilder).IndexField(ctx, &corev1.Pod{}, coreindexer.WorkloadSliceNameKey, coreindexer.IndexPodWorkloadSliceName); err != nil {
				t.Fatalf("Could not setup WorkloadSliceNameKey index: %v", err)
			}
			if err := utiltesting.AsIndexer(clientBuilder).IndexField(
				ctx,
				&kueue.Workload{},
				coreindexer.OwnerReferenceIndexKey(rayClusterGVK),
				coreindexer.WorkloadOwnerIndexFunc(rayClusterGVK),
			); err != nil {
				t.Fatalf("Could not setup workload owner index: %v", err)
			}
			if err := utiltesting.AsIndexer(clientBuilder).IndexField(
				ctx,
				&kueue.Workload{},
				coreindexer.WorkloadSliceNameKey,
				coreindexer.IndexWorkloadSliceName,
			); err != nil {
				t.Fatalf("Could not setup workload slice name index: %v", err)
			}

			kClient := clientBuilder.Build()

			var customLabels *metrics.CustomLabels
			if tc.cqTeam != "" {
				customLabels = metrics.NewCustomLabels([]configapi.ControllerMetricsCustomLabel{{Name: "team"}})
				t.Cleanup(func() { metrics.InitMetricVectors(nil) })
				customLabels.CQStore(cqName, map[string]string{"team": tc.cqTeam}, nil)
			}

			ungater := &elasticJobUngater{
				client:            kClient,
				clock:             testingclock.NewFakeClock(now),
				expectationsStore: expectations.NewStore(ControllerName),
				customLabels:      customLabels,
			}

			key := client.ObjectKeyFromObject(&tc.workloads[0])
			request := reconcile.Request{NamespacedName: key}

			_, err := ungater.Reconcile(ctx, request)

			if diff := gocmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Reconcile returned error (-want,+got):\n%s", diff)
			}

			var gotPods corev1.PodList
			if err := kClient.List(ctx, &gotPods); err != nil {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("Could not get Pods after reconcile: %v", err)
				}
			}

			if diff := gocmp.Diff(tc.wantPods, gotPods.Items, podCmpOpts...); diff != "" {
				t.Errorf("Pods after reconcile (-want,+got):\n%s", diff)
			}

			labelValues := []string{kueue.ElasticJobSchedulingGate, cqName, "false", roletracker.RoleStandalone}
			if tc.cqTeam != "" {
				labelValues = append(labelValues, tc.cqTeam)
			}

			count, err := testutil.GetHistogramMetricCount(
				metrics.PodSchedulingGateRemovalSeconds.WithLabelValues(labelValues...),
			)
			if err != nil {
				t.Fatalf("Error getting PodSchedulingGateRemovalSeconds metric count: %v", err)
			}
			if diff := gocmp.Diff(tc.wantMetricsCount, count, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Invalid PodSchedulingGateRemovalSeconds count (-want,+got):\n%s", diff)
			}

			seconds, err := testutil.GetHistogramMetricValue(
				metrics.PodSchedulingGateRemovalSeconds.WithLabelValues(labelValues...),
			)
			if err != nil {
				t.Fatalf("Error getting PodSchedulingGateRemovalSeconds metric seconds: %v", err)
			}
			if diff := gocmp.Diff(tc.wantMetricsSeconds, seconds, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Invalid PodSchedulingGateRemovalSeconds seconds (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestUngaterReleasesReclaimedQuota(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
	features.SetFeatureGateDuringTest(t, features.PartialPreemption, true)
	now := time.Now().Truncate(time.Second)

	const specCount int32 = 5

	makeWorkload := func(target int32) *kueue.Workload {
		wl := utiltestingapi.MakeWorkload("wl", "ns").
			Finalizers(kueue.ResourceInUseFinalizerName).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Annotation(constants.PartialPreemptionAnnotation, "true").
			ControllerReference(rayClusterGVK, "ray", "ray-uid").
			PodSets(*utiltestingapi.MakePodSet(workersPodSet, int(specCount)).Request(corev1.ResourceCPU, "1").Obj()).
			ReserveQuotaAt(
				utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(workersPodSet).
						Assignment(corev1.ResourceCPU, "flavor", "5").
						Count(specCount).
						Obj()).
					Obj(), now,
			).
			AdmittedAt(true, now).
			Obj()
		wl.Status.Admission.PodSetAssignments[0].PartialPreemption = &kueue.PodSetPartialPreemptionStatus{RetainedCount: new(target)}
		workload.SetPartiallyPreemptedCondition(wl, now, true, kueue.InClusterQueueReason, "requested scale-down")
		return wl
	}

	makeUngatedPods := func(count int) []corev1.Pod {
		pods := make([]corev1.Pod, 0, count)
		for i := range count {
			pods = append(pods, *makeElasticPodForPodSet(fmt.Sprintf("worker-%d", i), workersPodSet).Obj())
		}
		return pods
	}

	// The ungater only releases quota: it lowers the admitted count (and resourceUsage) to follow
	// the live Pods down toward the target. It never evicts Pods (the job integration does) and
	// never flips the condition (the workload controller does).
	cases := map[string]struct {
		target            int32
		ungatedPods       int
		wantAdmittedCount int32
	}{
		"live pods exceed the admitted count":          {target: 2, ungatedPods: 6, wantAdmittedCount: 5},
		"no drain yet keeps the admitted count":        {target: 2, ungatedPods: 5, wantAdmittedCount: 5},
		"partial drain lowers the admitted count":      {target: 2, ungatedPods: 3, wantAdmittedCount: 3},
		"drained to target lowers count to the target": {target: 2, ungatedPods: 2, wantAdmittedCount: 2},
		"live pods drop below the target":              {target: 2, ungatedPods: 1, wantAdmittedCount: 2},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			wl := makeWorkload(tc.target)
			pods := makeUngatedPods(tc.ungatedPods)

			clientBuilder := utiltesting.NewClientBuilder().
				WithIndex(&corev1.Pod{}, coreindexer.WorkloadSliceNameKey, coreindexer.IndexPodWorkloadSliceName).
				WithIndex(&kueue.Workload{}, coreindexer.OwnerReferenceIndexKey(rayClusterGVK), coreindexer.WorkloadOwnerIndexFunc(rayClusterGVK)).
				WithIndex(&kueue.Workload{}, coreindexer.WorkloadSliceNameKey, coreindexer.IndexWorkloadSliceName).
				WithStatusSubresource(wl).
				WithObjects(wl)
			for i := range pods {
				clientBuilder = clientBuilder.WithObjects(&pods[i])
			}
			kClient := clientBuilder.Build()

			ungater := &elasticJobUngater{
				client:            kClient,
				clock:             testingclock.NewFakeClock(now),
				expectationsStore: expectations.NewStore(ControllerName),
			}

			key := types.NamespacedName{Namespace: wl.Namespace, Name: wl.Name}
			if _, err := ungater.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
				t.Fatalf("Reconcile returned error: %v", err)
			}

			var gotPods corev1.PodList
			if err := kClient.List(ctx, &gotPods); err != nil {
				t.Fatalf("listing pods: %v", err)
			}
			if len(gotPods.Items) != tc.ungatedPods {
				t.Errorf("remaining pods = %d, want %d (ungater must not evict)", len(gotPods.Items), tc.ungatedPods)
			}

			var gotWl kueue.Workload
			if err := kClient.Get(ctx, key, &gotWl); err != nil {
				t.Fatalf("getting workload: %v", err)
			}
			psa := gotWl.Status.Admission.PodSetAssignments[0]
			if psa.Count == nil || *psa.Count != tc.wantAdmittedCount {
				t.Errorf("admitted count = %v, want %d", psa.Count, tc.wantAdmittedCount)
			}
			if got := psa.ResourceUsage[corev1.ResourceCPU]; got.Value() != int64(tc.wantAdmittedCount) {
				t.Errorf("resourceUsage cpu = %s, want %d", got.String(), tc.wantAdmittedCount)
			}
			cond := apimeta.FindStatusCondition(gotWl.Status.Conditions, kueue.WorkloadPartiallyPreempted)
			if cond == nil || cond.Status != metav1.ConditionTrue {
				t.Errorf("PartiallyPreempted condition = %v, want True (ungater does not flip it)", cond)
			}
		})
	}
}
