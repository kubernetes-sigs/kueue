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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	coreindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var workloadGVK = kueue.SchemeGroupVersion.WithKind("Workload")

// makeReplacedChain models a scale rollover where the root slice "wl" (count 1)
// was replaced by "wl-slice-1" (count 2). The replacement needs no
// ProvisioningRequest of its own for the podset (zero delta on the managed
// resource), so its check is Ready without PodSetUpdates, and the root slice's
// request is no longer referenced by any live slice.
func makeReplacedChain(now time.Time) []kueue.Workload {
	return []kueue.Workload{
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
						Count(2).
						Obj()).
					Obj(), now,
			).
			AdmittedAt(true, now).
			AdmissionChecks(kueue.AdmissionCheckState{
				Name:  "provisioning",
				State: kueue.CheckStateReady,
			}).
			Obj(),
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
	}
}

// makeLiveRootSlice is the root slice "wl" before any rollover: admitted and
// active, so the provisioning controller still reconciles it and acts on its
// request "wl-provisioning-1" turning terminal.
func makeLiveRootSlice(now time.Time) *utiltestingapi.WorkloadWrapper {
	return utiltestingapi.MakeWorkload("wl", "ns").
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
		AdmissionChecks(kueue.AdmissionCheckState{
			Name:  "provisioning",
			State: kueue.CheckStateReady,
		})
}

// makeBoundPod is a pod released against the root slice and bound to its
// ProvisioningRequest; the scheduler has already reported it Unschedulable.
func makeBoundPod(name string) *testingpod.PodWrapper {
	return makeDetachedPod(name).
		Annotation(autoscaling.ProvisioningRequestPodAnnotationKey, "wl-provisioning-1").
		Annotation(autoscaling.ProvisioningClassPodAnnotationKey, "atomic")
}

// makeDetachedPod is makeBoundPod after the detacher removed the request binding.
func makeDetachedPod(name string) *testingpod.PodWrapper {
	return testingpod.MakePod(name, "ns").
		Annotation(kueue.WorkloadAnnotation, "wl").
		Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
		StatusConditions(corev1.PodCondition{
			Type:   corev1.PodScheduled,
			Status: corev1.ConditionFalse,
			Reason: corev1.PodReasonUnschedulable,
		})
}

// makeRootSliceRequest builds the root slice's ProvisioningRequest the way the
// provisioning controller creates it: controlled by the Workload "wl".
func makeRootSliceRequest() *utiltestingapi.ProvisioningRequestWrapper {
	return utiltestingapi.MakeProvisioningRequest("wl-provisioning-1", "ns").
		ControllerReference(workloadGVK, "wl", "wl-uid")
}

func detachedEvent(pod, reqName string) utiltesting.EventRecord {
	return utiltesting.EventRecord{
		Key:       types.NamespacedName{Namespace: "ns", Name: pod},
		EventType: corev1.EventTypeNormal,
		Reason:    ProvisioningRequestDetachedReason,
		Message:   fmt.Sprintf("ProvisioningRequest %q can no longer deliver capacity for this unschedulable pod; removed its annotations so the cluster autoscaler handles the pod directly", reqName),
	}
}

func newDetacherClientBuilder() *fake.ClientBuilder {
	return utiltesting.NewClientBuilder(autoscaling.AddToScheme).
		WithIndex(&corev1.Pod{}, coreindexer.WorkloadSliceNameKey, coreindexer.IndexPodWorkloadSliceName).
		WithIndex(&kueue.Workload{}, coreindexer.OwnerReferenceIndexKey(rayClusterGVK), coreindexer.WorkloadOwnerIndexFunc(rayClusterGVK)).
		WithIndex(&kueue.Workload{}, coreindexer.WorkloadSliceNameKey, coreindexer.IndexWorkloadSliceName)
}

// TestDetacherReconcile drives the detacher over the pod "gpu-0" bound to the
// root slice's ProvisioningRequest and checks whether the binding is removed.
func TestDetacherReconcile(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	testCases := map[string]struct {
		workloads            []kueue.Workload
		provisioningRequests []autoscaling.ProvisioningRequest
		pod                  *corev1.Pod
		patchErr             error
		wantPod              *corev1.Pod
		wantEvents           []utiltesting.EventRecord
		wantErr              error
	}{
		// Scale rollover: the root slice's request was cleaned up with the slice,
		// but the pods it released are still Pending and bound to it. The
		// autoscaler ignores pods bound to a missing request, so detach them.
		"detach from a deleted request": {
			workloads:  makeReplacedChain(now),
			pod:        makeBoundPod("gpu-0").Obj(),
			wantPod:    makeDetachedPod("gpu-0").Obj(),
			wantEvents: []utiltesting.EventRecord{detachedEvent("gpu-0", "wl-provisioning-1")},
		},
		// Partial fulfilment: the request was Provisioned but its booking has
		// expired while some pods never found a node (e.g. a stockout after the
		// resize was issued). The request will never deliver more capacity.
		"detach from a booking-expired request": {
			workloads: makeReplacedChain(now),
			provisioningRequests: []autoscaling.ProvisioningRequest{
				*makeRootSliceRequest().Condition(autoscaling.Provisioned).Condition(autoscaling.BookingExpired).Obj(),
			},
			pod:        makeBoundPod("gpu-0").Obj(),
			wantPod:    makeDetachedPod("gpu-0").Obj(),
			wantEvents: []utiltesting.EventRecord{detachedEvent("gpu-0", "wl-provisioning-1")},
		},
		"detach from a failed request": {
			workloads: makeReplacedChain(now),
			provisioningRequests: []autoscaling.ProvisioningRequest{
				*makeRootSliceRequest().Condition(autoscaling.Failed).Obj(),
			},
			pod:        makeBoundPod("gpu-0").Obj(),
			wantPod:    makeDetachedPod("gpu-0").Obj(),
			wantEvents: []utiltesting.EventRecord{detachedEvent("gpu-0", "wl-provisioning-1")},
		},
		// The replaced slice is no longer reconciled by the provisioning
		// controller, so nothing else reacts to its request losing capacity.
		"detach from a capacity-revoked request of a replaced slice": {
			workloads: makeReplacedChain(now),
			provisioningRequests: []autoscaling.ProvisioningRequest{
				*makeRootSliceRequest().Condition(autoscaling.Provisioned).Condition(autoscaling.CapacityRevoked).Obj(),
			},
			pod:        makeBoundPod("gpu-0").Obj(),
			wantPod:    makeDetachedPod("gpu-0").Obj(),
			wantEvents: []utiltesting.EventRecord{detachedEvent("gpu-0", "wl-provisioning-1")},
		},
		// After admission the provisioning controller ignores an expired
		// booking, so this is the detacher's to handle even on a live slice.
		"detach from a booking-expired request of a live slice": {
			workloads: []kueue.Workload{*makeLiveRootSlice(now).Obj()},
			provisioningRequests: []autoscaling.ProvisioningRequest{
				*makeRootSliceRequest().Condition(autoscaling.Provisioned).Condition(autoscaling.BookingExpired).Obj(),
			},
			pod:        makeBoundPod("gpu-0").Obj(),
			wantPod:    makeDetachedPod("gpu-0").Obj(),
			wantEvents: []utiltesting.EventRecord{detachedEvent("gpu-0", "wl-provisioning-1")},
		},
		// The provisioning controller rejects the admission check of a live
		// slice whose request is CapacityRevoked, which deactivates the
		// Workload and deletes its pods. Detaching them first would only have
		// the autoscaler scale up for pods about to go.
		"keep on a capacity-revoked request of a live slice": {
			workloads: []kueue.Workload{*makeLiveRootSlice(now).Obj()},
			provisioningRequests: []autoscaling.ProvisioningRequest{
				*makeRootSliceRequest().Condition(autoscaling.Provisioned).Condition(autoscaling.CapacityRevoked).Obj(),
			},
			pod:     makeBoundPod("gpu-0").Obj(),
			wantPod: makeBoundPod("gpu-0").Obj(),
		},
		// Likewise a Failed request of a live slice is retried, or rejected,
		// by the provisioning controller.
		"keep on a failed request of a live slice": {
			workloads: []kueue.Workload{*makeLiveRootSlice(now).Obj()},
			provisioningRequests: []autoscaling.ProvisioningRequest{
				*makeRootSliceRequest().Condition(autoscaling.Failed).Obj(),
			},
			pod:     makeBoundPod("gpu-0").Obj(),
			wantPod: makeBoundPod("gpu-0").Obj(),
		},
		// Deactivation already under way (spec.active=false, not evicted yet):
		// the pods are about to be deleted with the Workload's eviction.
		"keep on a booking-expired request of a slice being deactivated": {
			workloads: []kueue.Workload{*makeLiveRootSlice(now).Active(false).Obj()},
			provisioningRequests: []autoscaling.ProvisioningRequest{
				*makeRootSliceRequest().Condition(autoscaling.Provisioned).Condition(autoscaling.BookingExpired).Obj(),
			},
			pod:     makeBoundPod("gpu-0").Obj(),
			wantPod: makeBoundPod("gpu-0").Obj(),
		},
		"detach from a live request that is being deleted": {
			workloads: makeReplacedChain(now),
			provisioningRequests: []autoscaling.ProvisioningRequest{
				*makeRootSliceRequest().Condition(autoscaling.Provisioned).DeletionTimestamp(now).Finalizers("test/block").Obj(),
			},
			pod:        makeBoundPod("gpu-0").Obj(),
			wantPod:    makeDetachedPod("gpu-0").Obj(),
			wantEvents: []utiltesting.EventRecord{detachedEvent("gpu-0", "wl-provisioning-1")},
		},
		// The replaced slice was deleted but garbage collection has not removed
		// its request yet; the request alone still reads as a live booking.
		"detach from a live request whose workload is gone": {
			workloads: makeReplacedChain(now)[:1],
			provisioningRequests: []autoscaling.ProvisioningRequest{
				*makeRootSliceRequest().Condition(autoscaling.Provisioned).Obj(),
			},
			pod:        makeBoundPod("gpu-0").Obj(),
			wantPod:    makeDetachedPod("gpu-0").Obj(),
			wantEvents: []utiltesting.EventRecord{detachedEvent("gpu-0", "wl-provisioning-1")},
		},
		// The replaced slice is being deleted (finalizer still held), so its
		// request is on its way out too: only the request still reads as live.
		"detach from a live request whose workload is being deleted": {
			workloads: []kueue.Workload{
				makeReplacedChain(now)[0],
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
					DeletionTimestamp(now).
					Obj(),
			},
			provisioningRequests: []autoscaling.ProvisioningRequest{
				*makeRootSliceRequest().Condition(autoscaling.Provisioned).Obj(),
			},
			pod:        makeBoundPod("gpu-0").Obj(),
			wantPod:    makeDetachedPod("gpu-0").Obj(),
			wantEvents: []utiltesting.EventRecord{detachedEvent("gpu-0", "wl-provisioning-1")},
		},
		// A request owned by something other than a Workload is only judged by
		// its own conditions.
		"detach from a terminal request not controlled by a workload": {
			provisioningRequests: []autoscaling.ProvisioningRequest{
				*utiltestingapi.MakeProvisioningRequest("wl-provisioning-1", "ns").Condition(autoscaling.Failed).Obj(),
			},
			pod:        makeBoundPod("gpu-0").Obj(),
			wantPod:    makeDetachedPod("gpu-0").Obj(),
			wantEvents: []utiltesting.EventRecord{detachedEvent("gpu-0", "wl-provisioning-1")},
		},
		"keep on a live request not controlled by a workload": {
			provisioningRequests: []autoscaling.ProvisioningRequest{
				*utiltestingapi.MakeProvisioningRequest("wl-provisioning-1", "ns").Condition(autoscaling.Provisioned).Obj(),
			},
			pod:     makeBoundPod("gpu-0").Obj(),
			wantPod: makeBoundPod("gpu-0").Obj(),
		},
		// The request is Provisioned and still within its booking: the nodes it
		// triggered may simply not be Ready yet. Leave the binding in place.
		"keep on a provisioned request within its booking": {
			workloads: makeReplacedChain(now),
			provisioningRequests: []autoscaling.ProvisioningRequest{
				*makeRootSliceRequest().Condition(autoscaling.Accepted).Condition(autoscaling.Provisioned).Obj(),
			},
			pod:     makeBoundPod("gpu-0").Obj(),
			wantPod: makeBoundPod("gpu-0").Obj(),
		},
		"keep on an in-flight (accepted, not yet provisioned) request": {
			workloads: makeReplacedChain(now),
			provisioningRequests: []autoscaling.ProvisioningRequest{
				*makeRootSliceRequest().Condition(autoscaling.Accepted).Obj(),
			},
			pod:     makeBoundPod("gpu-0").Obj(),
			wantPod: makeBoundPod("gpu-0").Obj(),
		},
		// Only pods the scheduler has given up on are detached: a pod that has
		// not been reported Unschedulable may still be about to land on a node
		// the request provisioned before it went away.
		"keep on a deleted request until reported unschedulable": {
			workloads: makeReplacedChain(now),
			pod: testingpod.MakePod("gpu-0", "ns").
				Annotation(kueue.WorkloadAnnotation, "wl").
				Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
				Annotation(autoscaling.ProvisioningRequestPodAnnotationKey, "wl-provisioning-1").
				Annotation(autoscaling.ProvisioningClassPodAnnotationKey, "atomic").
				Obj(),
			wantPod: testingpod.MakePod("gpu-0", "ns").
				Annotation(kueue.WorkloadAnnotation, "wl").
				Annotation(kueue.WorkloadSliceNameAnnotation, "wl").
				Annotation(autoscaling.ProvisioningRequestPodAnnotationKey, "wl-provisioning-1").
				Annotation(autoscaling.ProvisioningClassPodAnnotationKey, "atomic").
				Obj(),
		},
		// PodScheduled=False for any reason other than Unschedulable is not the
		// scheduler giving up: here the pod is still held by the topology gate.
		"keep on a deleted request while scheduling-gated": {
			workloads: makeReplacedChain(now),
			pod: makeBoundPod("gpu-0").TopologySchedulingGate().
				StatusConditions(corev1.PodCondition{
					Type:   corev1.PodScheduled,
					Status: corev1.ConditionFalse,
					Reason: corev1.PodReasonSchedulingGated,
				}).Obj(),
			wantPod: makeBoundPod("gpu-0").TopologySchedulingGate().
				StatusConditions(corev1.PodCondition{
					Type:   corev1.PodScheduled,
					Status: corev1.ConditionFalse,
					Reason: corev1.PodReasonSchedulingGated,
				}).Obj(),
		},
		// Still behind the elastic gate: the ungater will re-point the pod at
		// the active slice's request when it releases it.
		"keep on a deleted request while elastic-gated": {
			workloads: makeReplacedChain(now),
			pod:       makeBoundPod("gpu-0").Gate(kueue.ElasticJobSchedulingGate).Obj(),
			wantPod:   makeBoundPod("gpu-0").Gate(kueue.ElasticJobSchedulingGate).Obj(),
		},
		"keep scheduled pods on a deleted request": {
			workloads: makeReplacedChain(now),
			pod:       makeBoundPod("gpu-0").NodeName("node-a").Obj(),
			wantPod:   makeBoundPod("gpu-0").NodeName("node-a").Obj(),
		},
		"keep non-elastic pods on a deleted request": {
			workloads: makeReplacedChain(now),
			pod: testingpod.MakePod("gpu-0", "ns").
				Annotation(autoscaling.ProvisioningRequestPodAnnotationKey, "wl-provisioning-1").
				Annotation(autoscaling.ProvisioningClassPodAnnotationKey, "atomic").
				StatusConditions(corev1.PodCondition{
					Type:   corev1.PodScheduled,
					Status: corev1.ConditionFalse,
					Reason: corev1.PodReasonUnschedulable,
				}).Obj(),
			wantPod: testingpod.MakePod("gpu-0", "ns").
				Annotation(autoscaling.ProvisioningRequestPodAnnotationKey, "wl-provisioning-1").
				Annotation(autoscaling.ProvisioningClassPodAnnotationKey, "atomic").
				StatusConditions(corev1.PodCondition{
					Type:   corev1.PodScheduled,
					Status: corev1.ConditionFalse,
					Reason: corev1.PodReasonUnschedulable,
				}).Obj(),
		},
		"no-op for a pod that is gone": {
			workloads: makeReplacedChain(now),
		},
		"patch failure is returned": {
			workloads: makeReplacedChain(now),
			pod:       makeBoundPod("gpu-0").Obj(),
			patchErr:  errors.New("patch failed"),
			wantPod:   makeBoundPod("gpu-0").Obj(),
			wantErr:   errors.New("patch failed"),
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			clientBuilder := newDetacherClientBuilder().
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, clnt client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
						if tc.patchErr != nil {
							return tc.patchErr
						}
						// The fake client doesn't handle MergePatch for slice fields correctly.
						// The obj already has the mutation applied by utilclient.Patch, so Update works.
						return clnt.Update(ctx, obj)
					},
				})
			if tc.pod != nil {
				clientBuilder = clientBuilder.WithObjects(tc.pod)
			}
			for i := range tc.provisioningRequests {
				clientBuilder = clientBuilder.WithObjects(&tc.provisioningRequests[i])
			}
			for i := range tc.workloads {
				clientBuilder = clientBuilder.WithObjects(&tc.workloads[i]).WithStatusSubresource(&tc.workloads[i])
			}
			kClient := clientBuilder.Build()

			recorder := &utiltesting.EventRecorder{}
			r := &provisioningRequestDetacher{client: kClient, record: recorder}

			_, err := r.Reconcile(ctx, reconcile.Request{Namespace: "ns", Name: "gpu-0"})
			if tc.wantErr != nil {
				if err == nil || !errors.Is(err, tc.patchErr) {
					t.Errorf("Reconcile returned error %v, want it to wrap %v", err, tc.wantErr)
				}
			} else if err != nil {
				t.Errorf("Reconcile returned unexpected error: %v", err)
			}

			var gotPods corev1.PodList
			if err := kClient.List(ctx, &gotPods); err != nil {
				t.Fatalf("Could not list pods after reconcile: %v", err)
			}
			var wantPods []corev1.Pod
			if tc.wantPod != nil {
				wantPods = []corev1.Pod{*tc.wantPod}
			}
			if diff := gocmp.Diff(wantPods, gotPods.Items, podCmpOpts...); diff != "" {
				t.Errorf("Pods after reconcile (-want,+got):\n%s", diff)
			}
			if diff := gocmp.Diff(tc.wantEvents, recorder.RecordedEvents, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Events after reconcile (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestPodsBoundToRequest checks that a ProvisioningRequest maps to the pods of
// its controlling Workload's chain that are bound to it, and to nothing for
// requests owned by non-elastic or unknown Workloads.
func TestPodsBoundToRequest(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
	now := time.Now().Truncate(time.Second)
	ctx, _ := utiltesting.ContextWithLog(t)

	chain := makeReplacedChain(now)
	nonElastic := utiltestingapi.MakeWorkload("plain", "ns").Obj()
	clientBuilder := newDetacherClientBuilder().
		WithObjects(nonElastic,
			makeBoundPod("gpu-0").Obj(),
			makeBoundPod("gpu-1").Annotation(autoscaling.ProvisioningRequestPodAnnotationKey, "wl-slice-1-provisioning-1").Obj(),
			makeDetachedPod("gpu-2").Obj(),
			testingpod.MakePod("other", "ns").Annotation(autoscaling.ProvisioningRequestPodAnnotationKey, "wl-provisioning-1").Obj(),
		)
	for i := range chain {
		clientBuilder = clientBuilder.WithObjects(&chain[i])
	}
	r := &provisioningRequestDetacher{client: clientBuilder.Build()}

	cases := map[string]struct {
		pr   *autoscaling.ProvisioningRequest
		want []reconcile.Request
	}{
		"request owned by a replaced slice maps to the chain pods bound to it": {
			pr:   makeRootSliceRequest().Obj(),
			want: []reconcile.Request{{Namespace: "ns", Name: "gpu-0"}},
		},
		"request owned by the active slice maps to the chain pods bound to it": {
			pr:   utiltestingapi.MakeProvisioningRequest("wl-slice-1-provisioning-1", "ns").ControllerReference(workloadGVK, "wl-slice-1", "").Obj(),
			want: []reconcile.Request{{Namespace: "ns", Name: "gpu-1"}},
		},
		// Covered by the Workload watch instead; see TestReplacedSliceDeletingPredicate.
		"request whose owner workload is gone is ignored": {
			pr: utiltestingapi.MakeProvisioningRequest("gone-provisioning-1", "ns").ControllerReference(workloadGVK, "wl-deleted", "").Obj(),
		},
		"request owned by a non-elastic workload is ignored": {
			pr: utiltestingapi.MakeProvisioningRequest("plain-provisioning-1", "ns").ControllerReference(workloadGVK, "plain", "").Obj(),
		},
		"request owned by something else is ignored": {
			pr: utiltestingapi.MakeProvisioningRequest("other-provisioning-1", "ns").ControllerReference(batchJobGVK, "job", "").Obj(),
		},
		"request without a controller is ignored": {
			pr: utiltestingapi.MakeProvisioningRequest("orphan-provisioning-1", "ns").OwnerReference(workloadGVK, "wl", "").Obj(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if diff := gocmp.Diff(tc.want, r.podsBoundToRequest(ctx, tc.pr), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("requests (-want,+got):\n%s", diff)
			}
		})
	}

	t.Run("workload maps to all chain pods bound to any request", func(t *testing.T) {
		want := []reconcile.Request{
			{Namespace: "ns", Name: "gpu-0"},
			{Namespace: "ns", Name: "gpu-1"},
		}
		got := r.boundPods(ctx, &chain[1], "")
		if diff := gocmp.Diff(want, got, cmpopts.SortSlices(func(a, b reconcile.Request) bool { return a.Name < b.Name })); diff != "" {
			t.Errorf("requests (-want,+got):\n%s", diff)
		}
	})
}

// TestDetacherPredicates checks that only the transitions the detacher must
// act on pass the three watch predicates: a bound pod turning Unschedulable,
// a request turning terminal or deleting, and a replaced slice deleting.
func TestDetacherPredicates(t *testing.T) {
	now := time.Now()
	bound := makeBoundPod("gpu-0").Obj()
	pending := makeBoundPod("gpu-0").StatusConditions().Obj()
	detached := makeDetachedPod("gpu-0").Obj()
	live := makeRootSliceRequest().Condition(autoscaling.Provisioned).Obj()
	expired := makeRootSliceRequest().Condition(autoscaling.Provisioned).Condition(autoscaling.BookingExpired).Obj()
	deleting := makeRootSliceRequest().Condition(autoscaling.Provisioned).DeletionTimestamp(now).Finalizers("test/block").Obj()
	chain := makeReplacedChain(now)
	replaced := utiltestingapi.MakeWorkload("wl", "ns").
		Finalizers("example.com/held").
		Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: kueue.WorkloadSliceReplaced})
	replacedLive := replaced.Clone().Obj()
	replacedDeleting := replaced.Clone().DeletionTimestamp(now).Obj()
	finishedDeleting := utiltestingapi.MakeWorkload("wl", "ns").
		Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: kueue.WorkloadFinishedReasonSucceeded}).
		DeletionTimestamp(now).Obj()

	pod := podBecameUnschedulableOnRequest()
	req := requestBecameExhausted()
	wl := replacedSliceDeleting()
	cases := map[string]struct {
		got  bool
		want bool
	}{
		"pod: create of an unschedulable bound pod passes":        {got: pod.Create(event.TypedCreateEvent[*corev1.Pod]{Object: bound}), want: true},
		"pod: create of a pending bound pod is ignored":           {got: pod.Create(event.TypedCreateEvent[*corev1.Pod]{Object: pending})},
		"pod: create of an unschedulable detached pod is ignored": {got: pod.Create(event.TypedCreateEvent[*corev1.Pod]{Object: detached})},
		"pod: update turning unschedulable passes":                {got: pod.Update(event.TypedUpdateEvent[*corev1.Pod]{ObjectOld: pending, ObjectNew: bound}), want: true},
		"pod: update staying unschedulable is ignored":            {got: pod.Update(event.TypedUpdateEvent[*corev1.Pod]{ObjectOld: bound, ObjectNew: bound})},
		"pod: update detaching is ignored":                        {got: pod.Update(event.TypedUpdateEvent[*corev1.Pod]{ObjectOld: bound, ObjectNew: detached})},
		"pod: delete is ignored":                                  {got: pod.Delete(event.TypedDeleteEvent[*corev1.Pod]{Object: bound})},
		"pod: generic is ignored":                                 {got: pod.Generic(event.TypedGenericEvent[*corev1.Pod]{Object: bound})},

		"request: create is ignored":                     {got: req.Create(event.TypedCreateEvent[*autoscaling.ProvisioningRequest]{Object: expired})},
		"request: generic is ignored":                    {got: req.Generic(event.TypedGenericEvent[*autoscaling.ProvisioningRequest]{Object: expired})},
		"request: update that stays live is ignored":     {got: req.Update(event.TypedUpdateEvent[*autoscaling.ProvisioningRequest]{ObjectOld: live, ObjectNew: live})},
		"request: update that turns terminal passes":     {got: req.Update(event.TypedUpdateEvent[*autoscaling.ProvisioningRequest]{ObjectOld: live, ObjectNew: expired}), want: true},
		"request: update that stays terminal is ignored": {got: req.Update(event.TypedUpdateEvent[*autoscaling.ProvisioningRequest]{ObjectOld: expired, ObjectNew: expired})},
		"request: update that starts deletion passes":    {got: req.Update(event.TypedUpdateEvent[*autoscaling.ProvisioningRequest]{ObjectOld: live, ObjectNew: deleting}), want: true},
		"request: update while deleting is ignored":      {got: req.Update(event.TypedUpdateEvent[*autoscaling.ProvisioningRequest]{ObjectOld: deleting, ObjectNew: deleting})},
		"request: delete passes":                         {got: req.Delete(event.TypedDeleteEvent[*autoscaling.ProvisioningRequest]{Object: live}), want: true},

		"workload: create is ignored":                         {got: wl.Create(event.TypedCreateEvent[*kueue.Workload]{Object: replacedLive})},
		"workload: generic is ignored":                        {got: wl.Generic(event.TypedGenericEvent[*kueue.Workload]{Object: replacedLive})},
		"workload: active slice update is ignored":            {got: wl.Update(event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: &chain[0], ObjectNew: &chain[0]})},
		"workload: replaced slice that stays live is ignored": {got: wl.Update(event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: replacedLive, ObjectNew: replacedLive})},
		"workload: replaced slice that starts deletion passes": {
			got:  wl.Update(event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: replacedLive, ObjectNew: replacedDeleting}),
			want: true,
		},
		"workload: replaced slice already deleting is ignored":               {got: wl.Update(event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: replacedDeleting, ObjectNew: replacedDeleting})},
		"workload: finished for another reason starting deletion is ignored": {got: wl.Update(event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: &chain[1], ObjectNew: finishedDeleting})},
		"workload: replaced slice delete passes":                             {got: wl.Delete(event.TypedDeleteEvent[*kueue.Workload]{Object: replacedLive}), want: true},
		"workload: active slice delete is ignored":                           {got: wl.Delete(event.TypedDeleteEvent[*kueue.Workload]{Object: &chain[0]})},
		"workload: finished for another reason delete is ignored":            {got: wl.Delete(event.TypedDeleteEvent[*kueue.Workload]{Object: &chain[1]})},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Errorf("got %t, want %t", tc.got, tc.want)
			}
		})
	}
}
