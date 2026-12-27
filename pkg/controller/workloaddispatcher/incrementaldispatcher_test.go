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

package workloaddispatcher

import (
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kueueconfig "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	utilmaps "sigs.k8s.io/kueue/pkg/util/maps"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestIncrementalDispatcherReconciler_Reconcile(t *testing.T) {
	const workloadName = "test-workload"

	now := time.Now()
	fakeClock := testingclock.NewFakeClock(now)
	baseWorkload := utiltestingapi.MakeWorkload(workloadName, metav1.NamespaceDefault)

	tests := map[string]struct {
		workload       *kueue.Workload
		mkAcState      *kueue.AdmissionCheckState
		wantErr        error
		remoteClusters []string
		clusters       []kueue.MultiKueueCluster
		// wantRoundStartTimeCleared starts a nomination round for the Workload
		// before Reconcile, and expects Reconcile to clear it.
		wantRoundStartTimeCleared bool
		// wantRoundStartTimeKept starts a nomination round for the Workload
		// before Reconcile, and expects Reconcile to keep it.
		wantRoundStartTimeKept bool

		wantNominatedClusters []string
	}{
		"workload not found": {
			workload:                  nil,
			wantRoundStartTimeCleared: true,
		},
		"workload deleted": {
			workload: baseWorkload.Clone().DeletionTimestamp(now).Finalizers("kubernetes").Obj(),
		},
		"admission check nil": {
			workload: baseWorkload.DeepCopy(),
		},
		"admission check is rejected": {
			workload: baseWorkload.DeepCopy(),
			mkAcState: &kueue.AdmissionCheckState{
				Name:  "ac1",
				State: kueue.CheckStateRejected,
			},
		},
		"admission check is ready": {
			workload: baseWorkload.DeepCopy(),
			mkAcState: &kueue.AdmissionCheckState{
				Name:  "ac1",
				State: kueue.CheckStateReady,
			},
		},
		"already assigned to cluster": {
			workload: baseWorkload.Clone().ClusterName("assigned").Obj(),
			mkAcState: &kueue.AdmissionCheckState{
				Name:  "ac1",
				State: kueue.CheckStatePending,
			},
		},
		"workload is already finished": {
			workload: baseWorkload.Clone().Finished().Obj(),
			mkAcState: &kueue.AdmissionCheckState{
				Name:  "ac1",
				State: kueue.CheckStatePending,
			},
			remoteClusters: []string{"cluster1"},
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("cluster1").
					KubeConfig(kueue.SecretLocationType, "cluster1").
					Generation(1).
					Obj(),
			},
		},
		"workload being evicted while it still holds quota": {
			workload: baseWorkload.Clone().
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				EvictedAt(now).
				Obj(),
			mkAcState: &kueue.AdmissionCheckState{
				Name:  "ac1",
				State: kueue.CheckStatePending,
			},
			remoteClusters: []string{"cluster1"},
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("cluster1").
					KubeConfig(kueue.SecretLocationType, "cluster1").
					Generation(1).
					Obj(),
			},
			wantRoundStartTimeCleared: true,
		},
		"workload being evicted while it still holds quota, no round in progress": {
			workload: baseWorkload.Clone().
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				EvictedAt(now).
				Obj(),
			mkAcState: &kueue.AdmissionCheckState{
				Name:  "ac1",
				State: kueue.CheckStatePending,
			},
			remoteClusters: []string{"cluster1"},
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("cluster1").
					KubeConfig(kueue.SecretLocationType, "cluster1").
					Generation(1).
					Obj(),
			},
		},
		"other admission check still pending": {
			workload: baseWorkload.Clone().
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "prov",
					State: kueue.CheckStatePending,
				}).
				Obj(),
			mkAcState: &kueue.AdmissionCheckState{
				Name:  "ac1",
				State: kueue.CheckStatePending,
			},
			remoteClusters: []string{"cluster1"},
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("cluster1").
					KubeConfig(kueue.SecretLocationType, "cluster1").
					Generation(1).
					Obj(),
			},
			wantRoundStartTimeCleared: true,
		},
		"other admission check still pending, no round in progress": {
			workload: baseWorkload.Clone().
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "prov",
					State: kueue.CheckStatePending,
				}).
				Obj(),
			mkAcState: &kueue.AdmissionCheckState{
				Name:  "ac1",
				State: kueue.CheckStatePending,
			},
			remoteClusters: []string{"cluster1"},
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("cluster1").
					KubeConfig(kueue.SecretLocationType, "cluster1").
					Generation(1).
					Obj(),
			},
		},
		"other admission check pending after a nomination": {
			workload: baseWorkload.Clone().
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "prov",
					State: kueue.CheckStatePending,
				}).
				NominatedClusterNames("cluster1").
				Obj(),
			mkAcState: &kueue.AdmissionCheckState{
				Name:  "ac1",
				State: kueue.CheckStatePending,
			},
			remoteClusters: []string{"cluster1"},
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("cluster1").
					KubeConfig(kueue.SecretLocationType, "cluster1").
					Generation(1).
					Obj(),
			},
			wantRoundStartTimeKept: true,
			wantNominatedClusters:  []string{"cluster1"},
		},
		"finished workload with a nomination while another admission check is pending": {
			workload: baseWorkload.Clone().
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "prov",
					State: kueue.CheckStatePending,
				}).
				NominatedClusterNames("cluster1").
				Finished().
				Obj(),
			mkAcState: &kueue.AdmissionCheckState{
				Name:  "ac1",
				State: kueue.CheckStatePending,
			},
			remoteClusters: []string{"cluster1"},
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("cluster1").
					KubeConfig(kueue.SecretLocationType, "cluster1").
					Generation(1).
					Obj(),
			},
			wantRoundStartTimeCleared: true,
			wantNominatedClusters:     []string{"cluster1"},
		},
		"workload has quota reserved": {
			workload: baseWorkload.DeepCopy(),
			mkAcState: &kueue.AdmissionCheckState{
				Name:  "ac1",
				State: kueue.CheckStatePending,
			},
			remoteClusters: []string{"cluster1"},
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("cluster1").
					KubeConfig(kueue.SecretLocationType, "cluster1").
					Generation(1).
					Obj(),
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			objs := []client.Object{}
			if tc.mkAcState != nil {
				tc.workload.Status.AdmissionChecks = append(tc.workload.Status.AdmissionChecks, *tc.mkAcState)
				ac := utiltestingapi.MakeAdmissionCheck(string(tc.mkAcState.Name)).
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", string(tc.mkAcState.Name)).
					Obj()

				objs = append(objs, ac)
			}

			if tc.workload != nil {
				objs = append(objs, tc.workload)
			}

			if tc.mkAcState != nil {
				mkConfig := utiltestingapi.MakeMultiKueueConfig(string(tc.mkAcState.Name)).Clusters("cluster1").Obj()
				objs = append(objs, mkConfig)
			}
			scheme := runtime.NewScheme()
			if err := kueue.AddToScheme(scheme); err != nil {
				t.Fatalf("Fail to add to scheme %s", err)
			}

			if tc.clusters != nil {
				for _, cluster := range tc.clusters {
					objs = append(objs, &cluster)
				}
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&kueue.Workload{}).Build()
			helper, _ := admissioncheck.NewMultiKueueStoreHelper(cl)
			rec := &IncrementalDispatcherReconciler{
				client:          cl,
				helper:          helper,
				clock:           fakeClock,
				roundStartTimes: utilmaps.NewSyncMap[types.NamespacedName, time.Time](0),
			}

			req := ctrl.Request{Namespace: metav1.NamespaceDefault, Name: workloadName}
			roundStart := now.Add(-time.Minute)
			if tc.wantRoundStartTimeCleared || tc.wantRoundStartTimeKept {
				rec.setRoundStartTime(req.NamespacedName, roundStart)
			}
			ctx, _ := utiltesting.ContextWithLog(t)
			gotResult, gotErr := rec.Reconcile(ctx, req)
			if diff := cmp.Diff(tc.wantErr, gotErr); diff != "" {
				t.Errorf("Unexpected error (-want/+got)\n%s", diff)
			}
			if tc.workload != nil {
				got := &kueue.Workload{}
				if err := cl.Get(ctx, req.NamespacedName, got); err != nil {
					t.Fatalf("Failed to get the Workload: %v", err)
				}
				if diff := cmp.Diff(tc.wantNominatedClusters, got.Status.NominatedClusterNames, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("Unexpected nominated clusters (-want/+got)\n%s", diff)
				}
			}
			if tc.wantRoundStartTimeKept {
				if diff := cmp.Diff(ctrl.Result{}, gotResult); diff != "" {
					t.Errorf("Unexpected result (-want/+got)\n%s", diff)
				}
				gotRoundStart, _ := rec.getRoundStartTime(req.NamespacedName)
				if diff := cmp.Diff(roundStart, gotRoundStart); diff != "" {
					t.Errorf("Unexpected round start time (-want/+got)\n%s", diff)
				}
			}
			if tc.wantRoundStartTimeCleared {
				if diff := cmp.Diff(ctrl.Result{}, gotResult); diff != "" {
					t.Errorf("Unexpected result (-want/+got)\n%s", diff)
				}
				if _, found := rec.getRoundStartTime(req.NamespacedName); found {
					t.Error("Round start time was not cleared")
				}
			}
		})
	}
}

func TestIncrementalDispatcherNominateWorkers(t *testing.T) {
	const testName = "test-wl"
	now := time.Now()
	fakeClock := testingclock.NewFakeClock(now)
	baseWl := utiltestingapi.MakeWorkload(testName, metav1.NamespaceDefault).
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:  "ac1",
			State: kueue.CheckStatePending,
		})

	// Cluster names are anti-alphabetical throughout, so a configured-order result is
	// always distinguishable from a sorted one. Unless a case sets orderingGateOff,
	// MultiKueueIncrementalDispatcherRespectConfigOrder is enabled.
	testCases := map[string]struct {
		remoteClusters        []string
		workload              *kueue.Workload
		cfg                   *kueueconfig.IncrementalDispatcherConfig
		featureGates          map[featuregate.Feature]bool
		orderingGateOff       bool
		wantErr               error
		advanceRoundTime      bool
		wantNominatedClusters []string
	}{
		"one remote": {
			remoteClusters:        []string{"A"},
			workload:              baseWl.DeepCopy(),
			wantErr:               nil,
			advanceRoundTime:      false,
			wantNominatedClusters: []string{"A"},
		},
		"two remotes": {
			remoteClusters:        []string{"B", "A"},
			workload:              baseWl.DeepCopy(),
			wantErr:               nil,
			advanceRoundTime:      false,
			wantNominatedClusters: []string{"B", "A"},
		},
		"three remotes": {
			remoteClusters:        []string{"C", "B", "A"},
			workload:              baseWl.DeepCopy(),
			wantErr:               nil,
			advanceRoundTime:      false,
			wantNominatedClusters: []string{"C", "B", "A"},
		},
		"fifteen remotes": {
			remoteClusters:        []string{"O", "N", "M", "L", "K", "J", "I", "H", "G", "F", "E", "D", "C", "B", "A"},
			workload:              baseWl.DeepCopy(),
			wantErr:               nil,
			advanceRoundTime:      false,
			wantNominatedClusters: []string{"O", "N", "M"},
		},
		"all already nominated (3)": {
			remoteClusters:        []string{"C", "B", "A"},
			workload:              baseWl.Clone().NominatedClusterNames("C", "B", "A").Obj(),
			wantErr:               ErrNoMoreWorkers,
			advanceRoundTime:      true,
			wantNominatedClusters: []string{"C", "B", "A"},
		},
		"all already nominated (1)": {
			remoteClusters:        []string{"A"},
			workload:              baseWl.Clone().NominatedClusterNames("A").Obj(),
			wantErr:               ErrNoMoreWorkers,
			advanceRoundTime:      true,
			wantNominatedClusters: []string{"A"},
		},
		"round expired, next set nominated": {
			remoteClusters:        []string{"F", "E", "D", "C", "B", "A"},
			workload:              baseWl.Clone().NominatedClusterNames("F", "E", "D").Obj(),
			wantErr:               nil,
			advanceRoundTime:      true,
			wantNominatedClusters: []string{"F", "E", "D", "C", "B", "A"},
		},
		"round in progress, keep current": {
			remoteClusters:        []string{"F", "E", "D", "C", "B", "A"},
			workload:              baseWl.Clone().NominatedClusterNames("F", "E", "D").Obj(),
			wantErr:               nil,
			advanceRoundTime:      false,
			wantNominatedClusters: []string{"F", "E", "D"},
		},
		"round expired, nominate all": {
			remoteClusters:        []string{"H", "G", "F", "E", "D", "C", "B", "A"},
			workload:              baseWl.Clone().NominatedClusterNames("H", "G", "F", "E", "D", "C").Obj(),
			wantErr:               nil,
			advanceRoundTime:      true,
			wantNominatedClusters: []string{"H", "G", "F", "E", "D", "C", "B", "A"},
		},
		"no remotes": {
			remoteClusters:        []string{},
			workload:              baseWl.DeepCopy(),
			wantErr:               ErrNoMoreWorkers,
			advanceRoundTime:      false,
			wantNominatedClusters: []string{},
		},
		"stepSize=2, five remotes — first batch is exactly 2": {
			remoteClusters: []string{"E", "D", "C", "B", "A"},
			workload:       baseWl.DeepCopy(),
			cfg: &kueueconfig.IncrementalDispatcherConfig{
				StepSize: new(int32(2)),
			},
			wantErr:               nil,
			advanceRoundTime:      false,
			wantNominatedClusters: []string{"E", "D"},
		},
		"stepSize=2, round expired — second batch is next 2": {
			remoteClusters: []string{"E", "D", "C", "B", "A"},
			workload:       baseWl.Clone().NominatedClusterNames("E", "D").Obj(),
			cfg: &kueueconfig.IncrementalDispatcherConfig{
				StepSize: new(int32(2)),
			},
			wantErr:               nil,
			advanceRoundTime:      true,
			wantNominatedClusters: []string{"E", "D", "C", "B"},
		},
		"config gate disabled — ignores stepSize=10, uses default 3": {
			remoteClusters: []string{"G", "F", "E", "D", "C", "B", "A"},
			workload:       baseWl.DeepCopy(),
			cfg: &kueueconfig.IncrementalDispatcherConfig{
				StepSize: new(int32(10)),
			},
			featureGates: map[featuregate.Feature]bool{
				features.MultiKueueIncrementalDispatcherConfig: false,
			},
			wantErr:               nil,
			advanceRoundTime:      false,
			wantNominatedClusters: []string{"G", "F", "E"},
		},
		// A subset of the above, re-run with the ordering gate off, expecting the
		// legacy alphabetical order instead of the configured one.
		"ordering gate off: three remotes nominated alphabetically": {
			remoteClusters:        []string{"C", "B", "A"},
			workload:              baseWl.DeepCopy(),
			orderingGateOff:       true,
			wantErr:               nil,
			advanceRoundTime:      false,
			wantNominatedClusters: []string{"A", "B", "C"},
		},
		"ordering gate off: first batch of fifteen is alphabetical": {
			remoteClusters:        []string{"O", "N", "M", "L", "K", "J", "I", "H", "G", "F", "E", "D", "C", "B", "A"},
			workload:              baseWl.DeepCopy(),
			orderingGateOff:       true,
			wantErr:               nil,
			advanceRoundTime:      false,
			wantNominatedClusters: []string{"A", "B", "C"},
		},
		"ordering gate off: prior nomination retained, remainder alphabetical": {
			remoteClusters:        []string{"F", "E", "D", "C", "B", "A"},
			workload:              baseWl.Clone().NominatedClusterNames("F", "E", "D").Obj(),
			orderingGateOff:       true,
			wantErr:               nil,
			advanceRoundTime:      true,
			wantNominatedClusters: []string{"F", "E", "D", "A", "B", "C"},
		},
		"ordering gate off: stepSize=2 first batch is alphabetical": {
			remoteClusters: []string{"E", "D", "C", "B", "A"},
			workload:       baseWl.DeepCopy(),
			cfg: &kueueconfig.IncrementalDispatcherConfig{
				StepSize: new(int32(2)),
			},
			orderingGateOff:       true,
			wantErr:               nil,
			advanceRoundTime:      false,
			wantNominatedClusters: []string{"A", "B"},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			for f, v := range tc.featureGates {
				features.SetFeatureGateDuringTest(t, f, v)
			}
			features.SetFeatureGateDuringTest(t, features.MultiKueueIncrementalDispatcherRespectConfigOrder, !tc.orderingGateOff)

			scheme := runtime.NewScheme()
			if err := kueue.AddToScheme(scheme); err != nil {
				t.Fatalf("Fail to add to scheme %s", err)
			}

			objs := []client.Object{tc.workload}
			client := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(objs...).WithStatusSubresource(objs...).Build()

			reconciler := &IncrementalDispatcherReconciler{
				client:          client,
				clock:           fakeClock,
				roundStartTimes: utilmaps.NewSyncMap[types.NamespacedName, time.Time](0),
				cfg:             tc.cfg,
			}

			key := types.NamespacedName{Namespace: tc.workload.Namespace, Name: tc.workload.Name}
			if tc.advanceRoundTime {
				reconciler.setRoundStartTime(key, fakeClock.Now().Add(-incrementalDispatcherRoundTimeout-time.Second))
			} else if tc.workload.Status.NominatedClusterNames != nil {
				reconciler.setRoundStartTime(key, fakeClock.Now())
			}

			previousRoundNominatedClusters := tc.workload.Status.NominatedClusterNames
			originalRemoteClusters := slices.Clone(tc.remoteClusters)

			ctx, log := utiltesting.ContextWithLog(t)
			_, gotErr := reconciler.nominateWorkers(ctx, tc.workload, tc.remoteClusters, log)

			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want/+got)\n%s", diff)
			}

			if tc.wantErr != nil && tc.workload.Status.NominatedClusterNames != nil {
				if len(tc.workload.Status.NominatedClusterNames) != len(previousRoundNominatedClusters) {
					t.Errorf("expected nominated clusters to remain unchanged, got %v", tc.workload.Status.NominatedClusterNames)
				}
			}

			if diff := cmp.Diff(tc.wantNominatedClusters, tc.workload.Status.NominatedClusterNames, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("unexpected nominated clusters (-want/+got):\n%s", diff)
			}

			// remoteClusters aliases the cached MultiKueueConfig, so nominating must not reorder it.
			if diff := cmp.Diff(originalRemoteClusters, tc.remoteClusters); diff != "" {
				t.Errorf("nominateWorkers mutated remoteClusters (-want/+got):\n%s", diff)
			}
		})
	}
}
