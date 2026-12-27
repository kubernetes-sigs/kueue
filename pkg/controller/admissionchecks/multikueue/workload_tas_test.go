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

package multikueue

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobs"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

func TestWlReconcileDelayedTopology(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)

	objCheckOpts := cmp.Options{
		cmpopts.IgnoreFields(metav1.TypeMeta{}, "Kind", "APIVersion"),
		behavioral.IgnoreObjectMetaResourceVersion,
		cmpopts.EquateEmpty(),
		behavioral.IgnoreConditionTimestamps,
		cmpopts.IgnoreFields(kueue.AdmissionCheckState{}, "LastTransitionTime"),
		cmpopts.SortSlices(func(a, b metav1.Condition) bool { return a.Type < b.Type }),
	}

	topologyAssignment := utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
		Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{"node1"}, 1).Obj()).
		Obj()

	baseLocalJob := testingjob.MakeJob("job1", TestNamespace).
		UID("uid1").
		Suspend(false).
		ManagedBy(kueue.MultiKueueControllerName)
	baseRemoteJob := testingjob.MakeJob("job1", TestNamespace).
		Suspend(false).
		Label(constants.PrebuiltWorkloadLabel, "wl1").
		Label(kueue.MultiKueueOriginLabel, defaultOrigin)

	baseLocalWl := utiltestingapi.MakeWorkload("wl1", TestNamespace).
		ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1")
	baseReadyLocalWl := baseLocalWl.Clone().
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:               "ac1",
			State:              kueue.CheckStateReady,
			Message:            `The workload was admitted on "worker1"`,
			LastTransitionTime: metav1.NewTime(now),
		}).
		ClusterName("worker1")
	baseRemoteAdmittedWl := utiltestingapi.MakeWorkload("wl1", TestNamespace).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
		Label(kueue.MultiKueueOriginLabel, defaultOrigin).
		Condition(metav1.Condition{
			Type:               kueue.WorkloadAdmitted,
			Status:             metav1.ConditionTrue,
			Reason:             "Admitted",
			LastTransitionTime: metav1.NewTime(now),
		})

	singleTASPodSet := *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
		RequiredTopologyRequest(corev1.LabelHostname).
		Obj()
	multiTASPodSets := []kueue.PodSet{
		*utiltestingapi.MakePodSet("ps-unassigned", 1).Obj(),
		*utiltestingapi.MakePodSet("ps-assigned", 1).RequiredTopologyRequest(corev1.LabelHostname).Obj(),
	}
	mixedTASPodSets := []kueue.PodSet{
		*utiltestingapi.MakePodSet("ps-non-tas", 1).Obj(),
		*utiltestingapi.MakePodSet("ps-tas", 1).RequiredTopologyRequest(corev1.LabelHostname).Obj(),
	}

	singlePodSetPendingAdmission := utiltestingapi.MakeAdmission("q1").
		PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
			DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
			Obj()).
		Obj()
	singlePodSetReadyAdmission := utiltestingapi.MakeAdmission("q1").
		PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
			DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
			Obj()).
		Obj()
	singlePodSetRemoteTASAdmission := utiltestingapi.MakeAdmission("q1").
		PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
			TopologyAssignment(topologyAssignment.DeepCopy()).
			Obj()).
		Obj()

	admittedEvent := utiltesting.EventRecord{
		Key:       client.ObjectKey{Name: "wl1", Namespace: TestNamespace},
		EventType: corev1.EventTypeNormal,
		Reason:    "MultiKueue",
		Message:   `The workload was admitted on "worker1"`,
	}

	cases := map[string]struct {
		localWorkload    *kueue.Workload
		worker1Workload  *kueue.Workload
		wantStatusWrites int
		wantEvents       []utiltesting.EventRecord
		wantWorkload     *kueue.Workload
	}{
		"admission check and delayed topology request are Pending, both become Ready in one write": {
			localWorkload: baseLocalWl.Clone().
				PodSets(*singleTASPodSet.DeepCopy()).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:               "ac1",
					State:              kueue.CheckStatePending,
					LastTransitionTime: metav1.NewTime(now),
				}).
				ReserveQuotaAt(singlePodSetPendingAdmission.DeepCopy(), now).
				Obj(),
			worker1Workload: baseRemoteAdmittedWl.Clone().
				PodSets(*singleTASPodSet.DeepCopy()).
				Admission(singlePodSetRemoteTASAdmission.DeepCopy()).
				Obj(),
			wantStatusWrites: 1,
			wantEvents:       []utiltesting.EventRecord{admittedEvent},
			wantWorkload: baseReadyLocalWl.Clone().
				PodSets(*singleTASPodSet.DeepCopy()).
				ReserveQuotaAt(singlePodSetReadyAdmission.DeepCopy(), now).
				Obj(),
		},
		"admission check and delayed topology request are Ready, nothing is written": {
			localWorkload: baseReadyLocalWl.Clone().
				PodSets(*singleTASPodSet.DeepCopy()).
				ReserveQuotaAt(singlePodSetReadyAdmission.DeepCopy(), now).
				AdmittedAt(true, now).
				Obj(),
			worker1Workload: baseRemoteAdmittedWl.Clone().
				PodSets(*singleTASPodSet.DeepCopy()).
				Admission(singlePodSetRemoteTASAdmission.DeepCopy()).
				Obj(),
			wantStatusWrites: 0,
			wantWorkload: baseReadyLocalWl.Clone().
				PodSets(*singleTASPodSet.DeepCopy()).
				ReserveQuotaAt(singlePodSetReadyAdmission.DeepCopy(), now).
				AdmittedAt(true, now).
				Obj(),
		},
		"manager has no delayed topology request but worker assigns a topology, nothing is written": {
			localWorkload: baseReadyLocalWl.Clone().
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				AdmittedAt(true, now).
				Obj(),
			worker1Workload: baseRemoteAdmittedWl.Clone().
				Admission(singlePodSetRemoteTASAdmission.DeepCopy()).
				Obj(),
			wantStatusWrites: 0,
			wantWorkload: baseReadyLocalWl.Clone().
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				AdmittedAt(true, now).
				Obj(),
		},
		"worker assigns no topology, admission check becomes Ready and delayed topology request stays Pending": {
			localWorkload: baseLocalWl.Clone().
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:               "ac1",
					State:              kueue.CheckStatePending,
					LastTransitionTime: metav1.NewTime(now),
				}).
				ReserveQuotaAt(singlePodSetPendingAdmission.DeepCopy(), now).
				Obj(),
			worker1Workload: baseRemoteAdmittedWl.Clone().
				Admission(utiltestingapi.MakeAdmission("q1").Obj()).
				Obj(),
			wantStatusWrites: 1,
			wantEvents:       []utiltesting.EventRecord{admittedEvent},
			wantWorkload: baseReadyLocalWl.Clone().
				ReserveQuotaAt(singlePodSetPendingAdmission.DeepCopy(), now).
				Obj(),
		},
		"worker assigns a topology to one of two PodSets, its delayed topology request becomes Ready and the other stays Pending": {
			localWorkload: baseReadyLocalWl.Clone().
				PodSets(multiTASPodSets...).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("q1").
						PodSets(
							utiltestingapi.MakePodSetAssignment("ps-unassigned").
								DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
								Obj(),
							utiltestingapi.MakePodSetAssignment("ps-assigned").
								DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
								Obj(),
						).
						Obj(),
					now,
				).
				Obj(),
			worker1Workload: baseRemoteAdmittedWl.Clone().
				PodSets(multiTASPodSets...).
				Admission(
					utiltestingapi.MakeAdmission("q1").
						PodSets(
							utiltestingapi.MakePodSetAssignment("ps-unassigned").Obj(),
							utiltestingapi.MakePodSetAssignment("ps-assigned").
								TopologyAssignment(topologyAssignment.DeepCopy()).
								Obj(),
						).
						Obj(),
				).
				Obj(),
			wantStatusWrites: 1,
			wantWorkload: baseReadyLocalWl.Clone().
				PodSets(multiTASPodSets...).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("q1").
						PodSets(
							utiltestingapi.MakePodSetAssignment("ps-unassigned").
								DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
								Obj(),
							utiltestingapi.MakePodSetAssignment("ps-assigned").
								DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
								Obj(),
						).
						Obj(),
					now,
				).
				Obj(),
		},
		"worker assigns a topology to both PodSets, only the existing delayed topology request becomes Ready": {
			localWorkload: baseReadyLocalWl.Clone().
				PodSets(mixedTASPodSets...).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("q1").
						PodSets(
							utiltestingapi.MakePodSetAssignment("ps-non-tas").Obj(),
							utiltestingapi.MakePodSetAssignment("ps-tas").
								DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
								Obj(),
						).
						Obj(),
					now,
				).
				Obj(),
			worker1Workload: baseRemoteAdmittedWl.Clone().
				PodSets(mixedTASPodSets...).
				Admission(
					utiltestingapi.MakeAdmission("q1").
						PodSets(
							utiltestingapi.MakePodSetAssignment("ps-non-tas").
								TopologyAssignment(topologyAssignment.DeepCopy()).
								Obj(),
							utiltestingapi.MakePodSetAssignment("ps-tas").
								TopologyAssignment(topologyAssignment.DeepCopy()).
								Obj(),
						).
						Obj(),
				).
				Obj(),
			wantStatusWrites: 1,
			wantWorkload: baseReadyLocalWl.Clone().
				PodSets(mixedTASPodSets...).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("q1").
						PodSets(
							utiltestingapi.MakePodSetAssignment("ps-non-tas").Obj(),
							utiltestingapi.MakePodSetAssignment("ps-tas").
								DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
								Obj(),
						).
						Obj(),
					now,
				).
				Obj(),
		},
	}

	wantResult := reconcile.Result{RequeueAfter: defaultWorkerLostTimeout, Priority: new(handler.LowPriority)}

	for name, tc := range cases {
		for _, useMergePatch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s when WorkloadRequestUseMergePatch=%t", name, useMergePatch), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, useMergePatch)

				ctx, _ := utiltesting.ContextWithLog(t)
				var statusWrites int

				localWl := tc.localWorkload.DeepCopy()
				localJob := baseLocalJob.Clone().Obj()

				managerClient := getClientBuilder(ctx).
					WithObjects(
						localWl,
						localJob,
						utiltestingapi.MakeAdmissionCheck("ac1").
							ControllerName(kueue.MultiKueueControllerName).
							Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
							Obj(),
						utiltestingapi.MakeMultiKueueCluster("worker1").Obj(),
						utiltestingapi.MakeMultiKueueConfig("config1").Clusters("worker1").Obj(),
					).
					WithStatusSubresource(localWl, localJob).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: func(ctx context.Context, clnt client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							if subResourceName == "status" {
								if obj, _, err := utiltesting.ConvertApplyConfigToObject(applyConf); err == nil && obj.GetObjectKind().GroupVersionKind().Kind == "Workload" {
									statusWrites++
								}
							}
							return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, clnt, subResourceName, applyConf, opts...)
						},
						SubResourcePatch: func(ctx context.Context, clnt client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
							if subResourceName == "status" {
								if _, ok := obj.(*kueue.Workload); ok {
									statusWrites++
								}
							}
							return clnt.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
						},
						SubResourceUpdate: func(ctx context.Context, clnt client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
							if subResourceName == "status" {
								if _, ok := obj.(*kueue.Workload); ok {
									statusWrites++
								}
							}
							return clnt.SubResource(subResourceName).Update(ctx, obj, opts...)
						},
					}).
					Build()

				adapters, err := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
				if err != nil {
					t.Fatalf("failed to get MultiKueue adapters: %v", err)
				}
				recorder := &utiltesting.EventRecorder{}
				cRec := newClustersReconciler(managerClient, TestNamespace, withAdapters(adapters), withEventRecorder(recorder))

				worker1Client := getClientBuilder(ctx).
					WithObjects(tc.worker1Workload.DeepCopy(), baseRemoteJob.Clone().Obj()).
					WithStatusSubresource(&kueue.Workload{}).
					Build()
				worker1Remote := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, "", adapters)
				worker1Remote.client = NewNeverCachingClient(worker1Client)
				worker1Remote.connState.connected = true
				cRec.remoteClients["worker1"] = worker1Remote

				helper, err := admissioncheck.NewMultiKueueStoreHelper(managerClient)
				if err != nil {
					t.Fatalf("failed to create MultiKueue store helper: %v", err)
				}
				reconciler := newWlReconciler(
					managerClient,
					helper,
					cRec,
					defaultOrigin,
					recorder,
					defaultWorkerLostTimeout,
					time.Second,
					adapters,
					config.MultiKueueDispatcherModeAllAtOnce,
					nil,
					WithClock(t, fakeClock),
				)

				req := reconcile.Request{Name: "wl1", Namespace: TestNamespace}
				gotRes, err := reconciler.Reconcile(ctx, req)
				if err != nil {
					t.Fatalf("first Reconcile() returned unexpected error: %v", err)
				}
				if diff := cmp.Diff(wantResult, gotRes); diff != "" {
					t.Errorf("first Reconcile() unexpected result (-want,+got):\n%s", diff)
				}
				if diff := cmp.Diff(tc.wantStatusWrites, statusWrites); diff != "" {
					t.Errorf("first Reconcile() unexpected workload status write count (-want,+got):\n%s", diff)
				}
				if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents); diff != "" {
					t.Errorf("first Reconcile() unexpected events (-want,+got):\n%s", diff)
				}

				gotWl := &kueue.Workload{}
				if err := managerClient.Get(ctx, req.NamespacedName, gotWl); err != nil {
					t.Fatalf("failed to get manager workload after first Reconcile: %v", err)
				}
				if diff := cmp.Diff(tc.wantWorkload, gotWl, objCheckOpts...); diff != "" {
					t.Errorf("unexpected manager workload after first Reconcile (-want,+got):\n%s", diff)
				}

				// Subsequent reconcile must be idempotent with zero status writes and no events.
				statusWrites = 0
				recorder.RecordedEvents = nil
				gotRes, err = reconciler.Reconcile(ctx, req)
				if err != nil {
					t.Fatalf("second Reconcile() returned unexpected error: %v", err)
				}
				if diff := cmp.Diff(wantResult, gotRes); diff != "" {
					t.Errorf("second Reconcile() unexpected result (-want,+got):\n%s", diff)
				}
				if diff := cmp.Diff(0, statusWrites); diff != "" {
					t.Errorf("second Reconcile() unexpected workload status write count (-want,+got):\n%s", diff)
				}
				if diff := cmp.Diff([]utiltesting.EventRecord(nil), recorder.RecordedEvents); diff != "" {
					t.Errorf("second Reconcile() unexpected events (-want,+got):\n%s", diff)
				}

				gotWl = &kueue.Workload{}
				if err := managerClient.Get(ctx, req.NamespacedName, gotWl); err != nil {
					t.Fatalf("failed to get manager workload after second Reconcile: %v", err)
				}
				if diff := cmp.Diff(tc.wantWorkload, gotWl, objCheckOpts...); diff != "" {
					t.Errorf("unexpected manager workload after second Reconcile (-want,+got):\n%s", diff)
				}
			})
		}
	}
}
