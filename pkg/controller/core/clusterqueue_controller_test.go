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

package core

import (
	"math"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	testingclock "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

// TestUpdateCqStatusIfChanged verifies the recomputed ClusterQueue status and that the status is
// written to the API server only when it changes.
func TestUpdateCqStatusIfChanged(t *testing.T) {
	cqName := "test-cq"
	lqName := "test-lq"
	defaultWls := &kueue.WorkloadList{
		Items: []kueue.Workload{
			*utiltestingapi.MakeWorkload("alpha", "").Queue(kueue.LocalQueueName(lqName)).Obj(),
			*utiltestingapi.MakeWorkload("beta", "").Queue(kueue.LocalQueueName(lqName)).Obj(),
		},
	}

	testCases := map[string]struct {
		insertCqIntoCache   bool
		insertCqIntoManager bool
		cqStatus            kueue.ClusterQueueStatus
		newConditionStatus  metav1.ConditionStatus
		newReason           string
		newMessage          string
		newWl               *kueue.Workload
		wantCqStatus        kueue.ClusterQueueStatus
		wantError           error
		wantStatusUpdates   int
	}{
		"empty ClusterQueueStatus": {
			insertCqIntoCache:   true,
			insertCqIntoManager: true,
			cqStatus:            kueue.ClusterQueueStatus{},
			newConditionStatus:  metav1.ConditionFalse,
			newReason:           "FlavorNotFound",
			newMessage:          "Can't admit new workloads; some flavors are not found",
			wantCqStatus: kueue.ClusterQueueStatus{
				PendingWorkloads: int32(len(defaultWls.Items)),
				Conditions: []metav1.Condition{{
					Type:               kueue.ClusterQueueActive,
					Status:             metav1.ConditionFalse,
					Reason:             "FlavorNotFound",
					Message:            "Can't admit new workloads; some flavors are not found",
					ObservedGeneration: 1,
				}},
			},
			wantStatusUpdates: 1,
		},
		"same condition status": {
			insertCqIntoCache:   true,
			insertCqIntoManager: true,
			cqStatus: kueue.ClusterQueueStatus{
				PendingWorkloads: int32(len(defaultWls.Items)),
				Conditions: []metav1.Condition{{
					Type:    kueue.ClusterQueueActive,
					Status:  metav1.ConditionTrue,
					Reason:  "Ready",
					Message: "Can admit new workloads",
				}},
			},
			newConditionStatus: metav1.ConditionTrue,
			newReason:          "Ready",
			newMessage:         "Can admit new workloads",
			wantCqStatus: kueue.ClusterQueueStatus{
				PendingWorkloads: int32(len(defaultWls.Items)),
				Conditions: []metav1.Condition{{
					Type:               kueue.ClusterQueueActive,
					Status:             metav1.ConditionTrue,
					Reason:             "Ready",
					Message:            "Can admit new workloads",
					ObservedGeneration: 1,
				}},
			},
			wantStatusUpdates: 1,
		},
		"same condition status with different reason and message": {
			insertCqIntoCache:   true,
			insertCqIntoManager: true,
			cqStatus: kueue.ClusterQueueStatus{
				PendingWorkloads: int32(len(defaultWls.Items)),
				Conditions: []metav1.Condition{{
					Type:    kueue.ClusterQueueActive,
					Status:  metav1.ConditionFalse,
					Reason:  "FlavorNotFound",
					Message: "Can't admit new workloads; Can't admit new workloads; some flavors are not found",
				}},
			},
			newConditionStatus: metav1.ConditionFalse,
			newReason:          "Terminating",
			newMessage:         "Can't admit new workloads; clusterQueue is terminating",
			wantCqStatus: kueue.ClusterQueueStatus{
				PendingWorkloads: int32(len(defaultWls.Items)),
				Conditions: []metav1.Condition{{
					Type:               kueue.ClusterQueueActive,
					Status:             metav1.ConditionFalse,
					Reason:             "Terminating",
					Message:            "Can't admit new workloads; clusterQueue is terminating",
					ObservedGeneration: 1,
				}},
			},
			wantStatusUpdates: 1,
		},
		"different condition status": {
			insertCqIntoCache:   true,
			insertCqIntoManager: true,
			cqStatus: kueue.ClusterQueueStatus{
				PendingWorkloads: int32(len(defaultWls.Items)),
				Conditions: []metav1.Condition{{
					Type:    kueue.ClusterQueueActive,
					Status:  metav1.ConditionFalse,
					Reason:  "FlavorNotFound",
					Message: "Can't admit new workloads; some flavors are not found",
				}},
			},
			newConditionStatus: metav1.ConditionTrue,
			newReason:          "Ready",
			newMessage:         "Can admit new workloads",
			wantCqStatus: kueue.ClusterQueueStatus{
				PendingWorkloads: int32(len(defaultWls.Items)),
				Conditions: []metav1.Condition{{
					Type:               kueue.ClusterQueueActive,
					Status:             metav1.ConditionTrue,
					Reason:             "Ready",
					Message:            "Can admit new workloads",
					ObservedGeneration: 1,
				}},
			},
			wantStatusUpdates: 1,
		},
		"different pendingWorkloads with same condition status": {
			insertCqIntoCache:   true,
			insertCqIntoManager: true,
			cqStatus: kueue.ClusterQueueStatus{
				PendingWorkloads: int32(len(defaultWls.Items)),
				Conditions: []metav1.Condition{{
					Type:    kueue.ClusterQueueActive,
					Status:  metav1.ConditionTrue,
					Reason:  "Ready",
					Message: "Can admit new workloads",
				}},
			},
			newWl:              utiltestingapi.MakeWorkload("gamma", "").Queue(kueue.LocalQueueName(lqName)).Obj(),
			newConditionStatus: metav1.ConditionTrue,
			newReason:          "Ready",
			newMessage:         "Can admit new workloads",
			wantCqStatus: kueue.ClusterQueueStatus{
				PendingWorkloads: int32(len(defaultWls.Items) + 1),
				Conditions: []metav1.Condition{{
					Type:               kueue.ClusterQueueActive,
					Status:             metav1.ConditionTrue,
					Reason:             "Ready",
					Message:            "Can admit new workloads",
					ObservedGeneration: 1,
				}},
			},
			wantStatusUpdates: 1,
		},
		"status unchanged": {
			insertCqIntoCache:   true,
			insertCqIntoManager: true,
			cqStatus: kueue.ClusterQueueStatus{
				PendingWorkloads: int32(len(defaultWls.Items)),
				Conditions: []metav1.Condition{{
					Type:               kueue.ClusterQueueActive,
					Status:             metav1.ConditionTrue,
					Reason:             "Ready",
					Message:            "Can admit new workloads",
					ObservedGeneration: 1,
				}},
			},
			newConditionStatus: metav1.ConditionTrue,
			newReason:          "Ready",
			newMessage:         "Can admit new workloads",
			wantCqStatus: kueue.ClusterQueueStatus{
				PendingWorkloads: int32(len(defaultWls.Items)),
				Conditions: []metav1.Condition{{
					Type:               kueue.ClusterQueueActive,
					Status:             metav1.ConditionTrue,
					Reason:             "Ready",
					Message:            "Can admit new workloads",
					ObservedGeneration: 1,
				}},
			},
		},
		"cluster queue does not exist on manager": {
			wantError: qcache.ErrClusterQueueDoesNotExist,
		},
		"cluster queue does not exist on cache": {
			insertCqIntoManager: true,
			wantError:           schdcache.ErrCqNotFound,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			cq := utiltestingapi.MakeClusterQueue(cqName).
				QueueingStrategy(kueue.StrictFIFO).
				Generation(1).
				Obj()
			cq.Status = tc.cqStatus
			lq := utiltestingapi.MakeLocalQueue(lqName, "").
				ClusterQueue(cqName).Obj()
			ctx, log := utiltesting.ContextWithLog(t)

			var statusUpdates int
			cl := utiltesting.NewClientBuilder().WithLists(defaultWls).WithObjects(lq, cq).WithStatusSubresource(lq, cq).
				WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: utiltesting.CountSubResourceUpdates(&statusUpdates)}).
				Build()
			cqCache := schdcache.New(cl)
			options := qcache.WithPreemptionExpectations(preemptexpectations.New())
			qManager := qcache.NewManagerForUnitTests(cl, cqCache, options)
			if tc.insertCqIntoCache {
				if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Inserting clusterQueue in cache: %v", err)
				}
			}
			if tc.insertCqIntoManager {
				if err := qManager.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Inserting clusterQueue in manager: %v", err)
				}
			}
			if err := qManager.AddLocalQueue(ctx, lq); err != nil {
				t.Fatalf("Inserting localQueue in manager: %v", err)
			}
			for _, wl := range defaultWls.Items {
				cqCache.AddOrUpdateWorkload(t.Context(), log, &wl)
			}
			r := &ClusterQueueReconciler{
				client:   cl,
				logName:  "clusterqueue-reconciler",
				cache:    cqCache,
				qManager: qManager,
				clock:    testingclock.NewFakeClock(time.Now()),
			}
			if tc.newWl != nil {
				if err := r.qManager.AddOrUpdateWorkload(ctx, log, tc.newWl); err != nil {
					t.Fatalf("Failed to add or update workload : %v", err)
				}
			}
			_, gotError := r.updateCqStatusIfChanged(ctx, cq, tc.newConditionStatus, tc.newReason, tc.newMessage)
			if diff := cmp.Diff(tc.wantError, gotError, cmpopts.EquateErrors()); len(diff) != 0 {
				t.Errorf("Unexpected error (-want/+got):\n%s", diff)
			}
			configCmpOpts := cmp.Options{
				cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
				cmpopts.EquateEmpty(),
			}
			if diff := cmp.Diff(tc.wantCqStatus, cq.Status, configCmpOpts...); len(diff) != 0 {
				t.Errorf("unexpected ClusterQueueStatus (-want,+got):\n%s", diff)
			}
			if statusUpdates != tc.wantStatusUpdates {
				t.Errorf("unexpected number of status updates: want %d, got %d", tc.wantStatusUpdates, statusUpdates)
			}
		})
	}
}

// TestClusterQueueReconcile exercises ClusterQueueReconciler.Reconcile for a
// ClusterQueue that is being deleted, covering both the empty case (finalizer
// removed, ClusterQueue garbage-collected) and the terminating-but-not-empty case
// (finalizer held, status kept accurate).
func TestClusterQueueReconcile(t *testing.T) {
	const cqName = "cq"
	now := time.Now()

	cases := map[string]struct {
		// workload holds quota in the ClusterQueue; whether it still reserves quota
		// after the ClusterQueue is deleted decides if the finalizer is released.
		workload      *kueue.Workload
		wantDeleted   bool
		wantActive    metav1.ConditionStatus
		wantReason    string
		wantReserving int32
	}{
		"finished workload does not block deletion: finalizer removed and ClusterQueue deleted": {
			workload: utiltestingapi.MakeWorkload("wl", "").ReserveQuotaAt(&kueue.Admission{
				ClusterQueue: cqName,
			}, now).FinishedAt(now).Obj(),
			wantDeleted: true,
		},
		"reserving workload keeps ClusterQueue terminating: status refreshed to Active=Terminating": {
			workload: utiltestingapi.MakeWorkload("wl", "").ReserveQuotaAt(&kueue.Admission{
				ClusterQueue: cqName,
			}, now).Obj(),
			wantActive:    metav1.ConditionFalse,
			wantReason:    kueue.ClusterQueueActiveReasonTerminating,
			wantReserving: 1,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)

			cq := utiltestingapi.MakeClusterQueue(cqName).Generation(1).Obj()
			cq.Finalizers = []string{kueue.ResourceInUseFinalizerName}

			cl := utiltesting.NewClientBuilder().WithObjects(cq).WithStatusSubresource(cq).Build()
			cqCache := schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cqCache)
			if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Inserting clusterQueue in cache: %v", err)
			}
			if err := qManager.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Inserting clusterQueue in manager: %v", err)
			}

			cqCache.AddOrUpdateWorkload(t.Context(), log, tc.workload)

			r := &ClusterQueueReconciler{
				client:   cl,
				logName:  "clusterqueue-reconciler",
				cache:    cqCache,
				qManager: qManager,
				clock:    testingclock.NewFakeClock(time.Now()),
			}

			if err := cl.Delete(ctx, cq); err != nil {
				t.Fatalf("Failed to delete ClusterQueue: %v", err)
			}

			if _, err := r.Reconcile(ctx, ctrl.Request{Name: cqName}); err != nil {
				t.Fatalf("Reconcile failed: %v", err)
			}

			got := &kueue.ClusterQueue{}
			err := cl.Get(ctx, types.NamespacedName{Name: cqName}, got)

			if tc.wantDeleted {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("Expected ClusterQueue to be deleted after finalizer removal, but got: %v", err)
				}
				return
			}

			// The ClusterQueue is terminating but not empty, so the finalizer is held
			// and the object still exists.
			if err != nil {
				t.Fatalf("Terminating ClusterQueue should still exist while the finalizer is held: %v", err)
			}

			// Regression guard: before the fix, Reconcile returned early in the
			// finalizer-held deletion branch and never refreshed status, leaving the
			// Active condition and workload counters frozen at their pre-deletion values.
			// The fix falls through to updateCqStatusIfChanged so the terminating
			// ClusterQueue reports accurate status.
			active := apimeta.FindStatusCondition(got.Status.Conditions, kueue.ClusterQueueActive)
			if active == nil {
				t.Fatalf("Active condition not set: status was not refreshed while the CQ was terminating")
			}
			if active.Status != tc.wantActive || active.Reason != tc.wantReason {
				t.Errorf("Active condition = %s/%q, want %s/%q", active.Status, active.Reason, tc.wantActive, tc.wantReason)
			}
			if got.Status.ReservingWorkloads != tc.wantReserving {
				t.Errorf("ReservingWorkloads = %d, want %d", got.Status.ReservingWorkloads, tc.wantReserving)
			}
		})
	}
}

// The ClusterQueue controller owns the EffectiveQuotaActive condition and
// requeues the ClusterQueue for expirationTime while the effective quota is active.
func TestClusterQueueReconcileEffectiveQuotaActive(t *testing.T) {
	// The fake client stores timestamps with second precision.
	now := time.Now().Truncate(time.Second)

	cq := utiltestingapi.MakeClusterQueue("cq").
		Generation(1).
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj())
	effectiveQuotas := utiltestingapi.MakeEffectiveQuotaStatus().
		ResourceGroups(utiltestingapi.ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj(),
		))

	cases := map[string]struct {
		disableFeatureGate bool
		clusterQueue       *kueue.ClusterQueue
		wantCondition      *metav1.Condition
		wantRequeueAfter   time.Duration
	}{
		"expirationTime in the future: Issued and requeued for expirationTime": {
			clusterQueue: cq.Clone().EffectiveQuotaStatus(effectiveQuotas.Clone().ExpirationTime(now.Add(4 * time.Minute)).Obj()).Obj(),
			wantCondition: &metav1.Condition{
				Type:               kueue.EffectiveQuotaActive,
				Status:             metav1.ConditionTrue,
				Reason:             kueue.EffectiveQuotaActiveReasonIssued,
				Message:            "status.effectiveQuotas.expirationTime has not passed",
				ObservedGeneration: 1,
			},
			wantRequeueAfter: 4 * time.Minute,
		},
		"expirationTime passed: Expired": {
			clusterQueue: cq.Clone().EffectiveQuotaStatus(effectiveQuotas.Clone().ExpirationTime(now.Add(-time.Second)).Obj()).Obj(),
			wantCondition: &metav1.Condition{
				Type:               kueue.EffectiveQuotaActive,
				Status:             metav1.ConditionFalse,
				Reason:             kueue.EffectiveQuotaActiveReasonExpired,
				Message:            "status.effectiveQuotas.expirationTime has passed",
				ObservedGeneration: 1,
			},
		},
		"Issued when expirationTime is cleared": {
			clusterQueue: cq.Clone().
				EffectiveQuotaStatus(effectiveQuotas.Clone().Obj()).
				Condition(kueue.EffectiveQuotaActive, metav1.ConditionFalse, kueue.EffectiveQuotaActiveReasonExpired, "").
				Obj(),
			wantCondition: &metav1.Condition{
				Type:               kueue.EffectiveQuotaActive,
				Status:             metav1.ConditionTrue,
				Reason:             kueue.EffectiveQuotaActiveReasonIssued,
				Message:            "status.effectiveQuotas.expirationTime is not set",
				ObservedGeneration: 1,
			},
		},
		"condition removed when effectiveQuotas is cleared": {
			clusterQueue: cq.Clone().
				Condition(kueue.EffectiveQuotaActive, metav1.ConditionFalse, kueue.EffectiveQuotaActiveReasonExpired, "").
				Obj(),
		},
		"condition removed when the feature gate is disabled": {
			disableFeatureGate: true,
			clusterQueue: cq.Clone().
				EffectiveQuotaStatus(effectiveQuotas.Clone().ExpirationTime(now.Add(-time.Second)).Obj()).
				Condition(kueue.EffectiveQuotaActive, metav1.ConditionFalse, kueue.EffectiveQuotaActiveReasonExpired, "").
				Obj(),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.DynamicQuotaOrchestration, !tc.disableFeatureGate)
			ctx, _ := utiltesting.ContextWithLog(t)

			cl := utiltesting.NewClientBuilder().WithObjects(tc.clusterQueue).WithStatusSubresource(tc.clusterQueue).Build()
			cqCache := schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cqCache)
			if err := cqCache.AddClusterQueue(ctx, tc.clusterQueue); err != nil {
				t.Fatalf("Inserting clusterQueue in cache: %v", err)
			}
			if err := qManager.AddClusterQueue(ctx, tc.clusterQueue); err != nil {
				t.Fatalf("Inserting clusterQueue in manager: %v", err)
			}
			r := NewClusterQueueReconciler(cl, qManager, cqCache)
			r.clock = testingclock.NewFakeClock(now)

			result, err := r.Reconcile(ctx, ctrl.Request{Name: tc.clusterQueue.Name})
			if err != nil {
				t.Fatalf("Reconcile failed: %v", err)
			}
			if result.RequeueAfter != tc.wantRequeueAfter {
				t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, tc.wantRequeueAfter)
			}

			got := &kueue.ClusterQueue{}
			if err := cl.Get(ctx, types.NamespacedName{Name: tc.clusterQueue.Name}, got); err != nil {
				t.Fatalf("Failed to get ClusterQueue: %v", err)
			}
			gotCondition := apimeta.FindStatusCondition(got.Status.Conditions, kueue.EffectiveQuotaActive)
			if diff := cmp.Diff(tc.wantCondition, gotCondition, cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime")); diff != "" {
				t.Errorf("Unexpected EffectiveQuotaActive condition (-want,+got):\n%s", diff)
			}
		})
	}
}

type cqMetrics struct {
	NominalDPs       []testingmetrics.MetricDataPoint
	BorrowingDPs     []testingmetrics.MetricDataPoint
	LendingDPs       []testingmetrics.MetricDataPoint
	UsageDPs         []testingmetrics.MetricDataPoint
	WeightedShareDPs []testingmetrics.MetricDataPoint
}

func allMetricsForQueue(name string) cqMetrics {
	return cqMetrics{
		NominalDPs:       testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueResourceNominalQuota, map[string]string{"cluster_queue": name}),
		BorrowingDPs:     testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueResourceBorrowingLimit, map[string]string{"cluster_queue": name}),
		LendingDPs:       testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueResourceLendingLimit, map[string]string{"cluster_queue": name}),
		UsageDPs:         testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueResourceReservations, map[string]string{"cluster_queue": name}),
		WeightedShareDPs: testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueWeightedShare, map[string]string{"cluster_queue": name}),
	}
}

func weightedShareDataPoint(cohort, name string, v float64) testingmetrics.MetricDataPoint {
	return testingmetrics.MetricDataPoint{
		Labels: map[string]string{
			"cohort":        cohort,
			"cluster_queue": name,
			"replica_role":  roletracker.RoleStandalone,
		},
		Value: v,
	}
}

func resourceDataPoint(cohort, name, flavor, res string, v float64) testingmetrics.MetricDataPoint {
	return testingmetrics.MetricDataPoint{
		Labels: map[string]string{
			"cohort":        cohort,
			"cluster_queue": name,
			"flavor":        flavor,
			"resource":      res,
			"replica_role":  roletracker.RoleStandalone,
		},
		Value: v,
	}
}

func workloadForReservation(cqName string, reservation []kueue.FlavorUsage) *kueue.Workload {
	now := time.Now()
	psa := utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName)
	for _, fu := range reservation {
		for _, ru := range fu.Resources {
			psa = psa.Assignment(ru.Name, fu.Name, ru.Total.String())
		}
	}
	return utiltestingapi.MakeWorkload("test-wl", "").
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cqName)).
				PodSets(psa.Obj()).Obj(),
			now,
		).
		AdmittedAt(true, now).
		Obj()
}

func TestRecordResourceMetrics(t *testing.T) {
	baseQueue := &kueue.ClusterQueue{
		Name: "name",
		Spec: kueue.ClusterQueueSpec{
			CohortName: "cohort",
			ResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{corev1.ResourceCPU},
					Flavors: []kueue.FlavorQuotas{
						{
							Name: "flavor",
							Resources: []kueue.ResourceQuota{
								{
									Name:           corev1.ResourceCPU,
									NominalQuota:   resource.MustParse("1"),
									BorrowingLimit: new(resource.MustParse("2")),
								},
							},
						},
					},
				},
			},
		},
		Status: kueue.ClusterQueueStatus{
			FlavorsReservation: []kueue.FlavorUsage{
				{
					Name: "flavor",
					Resources: []kueue.ResourceUsage{
						{
							Name:     corev1.ResourceCPU,
							Total:    resource.MustParse("2"),
							Borrowed: resource.MustParse("1"),
						},
					},
				},
			},
		},
	}

	testCases := map[string]struct {
		queue              *kueue.ClusterQueue
		fairSharing        bool
		wantMetrics        cqMetrics
		updatedQueue       *kueue.ClusterQueue
		wantUpdatedMetrics cqMetrics
	}{
		"no change": {
			queue: baseQueue.DeepCopy(),
			wantMetrics: cqMetrics{
				NominalDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 1),
				},
				BorrowingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
				LendingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), math.Inf(1)),
				},
				UsageDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
			},
		},
		"update-in-place": {
			queue: baseQueue.DeepCopy(),
			wantMetrics: cqMetrics{
				NominalDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 1),
				},
				BorrowingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
				LendingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), math.Inf(1)),
				},
				UsageDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
			},
			updatedQueue: func() *kueue.ClusterQueue {
				ret := baseQueue.DeepCopy()
				ret.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("2")
				ret.Spec.ResourceGroups[0].Flavors[0].Resources[0].BorrowingLimit = new(resource.MustParse("1"))
				ret.Spec.ResourceGroups[0].Flavors[0].Resources[0].LendingLimit = new(resource.MustParse("3"))
				ret.Status.FlavorsReservation[0].Resources[0].Total = resource.MustParse("3")
				return ret
			}(),
			wantUpdatedMetrics: cqMetrics{
				NominalDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
				BorrowingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 1),
				},
				LendingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 3),
				},
				UsageDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 3),
				},
			},
		},
		"change-cohort": {
			queue:       baseQueue.DeepCopy(),
			fairSharing: true,
			wantMetrics: cqMetrics{
				NominalDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 1),
				},
				BorrowingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
				LendingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), math.Inf(1)),
				},
				UsageDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
				WeightedShareDPs: []testingmetrics.MetricDataPoint{
					weightedShareDataPoint("cohort", "name", 1000),
				},
			},
			updatedQueue: func() *kueue.ClusterQueue {
				ret := baseQueue.DeepCopy()
				ret.Spec.CohortName = "cohort2"
				return ret
			}(),
			wantUpdatedMetrics: cqMetrics{
				NominalDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort2", "name", "flavor", string(corev1.ResourceCPU), 1),
				},
				BorrowingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort2", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
				LendingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort2", "name", "flavor", string(corev1.ResourceCPU), math.Inf(1)),
				},
				UsageDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort2", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
				WeightedShareDPs: []testingmetrics.MetricDataPoint{
					weightedShareDataPoint("cohort2", "name", 1000),
				},
			},
		},
		"add-rm-flavor": {
			queue: baseQueue.DeepCopy(),
			wantMetrics: cqMetrics{
				NominalDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 1),
				},
				BorrowingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
				LendingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), math.Inf(1)),
				},
				UsageDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
			},
			updatedQueue: func() *kueue.ClusterQueue {
				ret := baseQueue.DeepCopy()
				ret.Spec.ResourceGroups[0].Flavors[0].Name = "flavor2"
				ret.Status.FlavorsReservation[0].Name = "flavor2"
				return ret
			}(),
			wantUpdatedMetrics: cqMetrics{
				NominalDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor2", string(corev1.ResourceCPU), 1),
				},
				BorrowingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor2", string(corev1.ResourceCPU), 2),
				},
				LendingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor2", string(corev1.ResourceCPU), math.Inf(1)),
				},
				UsageDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor2", string(corev1.ResourceCPU), 2),
				},
			},
		},
		"add-rm-resource": {
			queue: baseQueue.DeepCopy(),
			wantMetrics: cqMetrics{
				NominalDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 1),
				},
				BorrowingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
				LendingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), math.Inf(1)),
				},
				UsageDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
			},
			updatedQueue: func() *kueue.ClusterQueue {
				ret := baseQueue.DeepCopy()
				ret.Spec.ResourceGroups[0].Flavors[0].Resources[0].Name = corev1.ResourceMemory
				ret.Status.FlavorsReservation[0].Resources[0].Name = corev1.ResourceMemory
				return ret
			}(),
			wantUpdatedMetrics: cqMetrics{
				NominalDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceMemory), 1),
				},
				BorrowingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceMemory), 2),
				},
				LendingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceMemory), math.Inf(1)),
				},
				UsageDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceMemory), 2),
				},
			},
		},
		"drop-usage": {
			queue: baseQueue.DeepCopy(),
			wantMetrics: cqMetrics{
				NominalDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 1),
				},
				BorrowingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
				LendingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), math.Inf(1)),
				},
				UsageDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
			},
			updatedQueue: func() *kueue.ClusterQueue {
				ret := baseQueue.DeepCopy()
				ret.Status.FlavorsReservation = nil
				return ret
			}(),
			wantUpdatedMetrics: cqMetrics{
				NominalDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 1),
				},
				BorrowingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 2),
				},
				LendingDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), math.Inf(1)),
				},
				UsageDPs: []testingmetrics.MetricDataPoint{
					resourceDataPoint("cohort", "name", "flavor", string(corev1.ResourceCPU), 0),
				},
			},
		},
	}

	opts := cmp.Options{
		cmpopts.SortSlices(func(a, b testingmetrics.MetricDataPoint) bool { return a.Less(&b) }),
		cmpopts.EquateEmpty(),
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)

			cl := utiltesting.NewClientBuilder().Build()
			cqCache := schdcache.New(cl, schdcache.WithFairSharing(tc.fairSharing))
			r := &ClusterQueueReconciler{cache: cqCache}
			err := cqCache.AddClusterQueue(ctx, tc.queue)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			wl := workloadForReservation("name", tc.queue.Status.FlavorsReservation)
			cqCache.AddOrUpdateWorkload(t.Context(), log, wl)

			cqCache.RecordClusterQueueResourceMetrics(log, kueue.ClusterQueueReference(tc.queue.Name))
			gotMetrics := allMetricsForQueue(tc.queue.Name)
			if diff := cmp.Diff(tc.wantMetrics, gotMetrics, opts...); len(diff) != 0 {
				t.Errorf("Unexpected metrics (-want,+got):\n%s", diff)
			}

			if tc.updatedQueue != nil {
				wl := workloadForReservation("name", tc.updatedQueue.Status.FlavorsReservation)
				cqCache.AddOrUpdateWorkload(t.Context(), log, wl)
				if err := cqCache.UpdateClusterQueue(log, tc.updatedQueue); err != nil {
					t.Fatalf("Updating clusterQueue in cache: %v", err)
				}
				r.updateResourceMetrics(log, tc.queue, tc.updatedQueue)
				gotMetricsAfterUpdate := allMetricsForQueue(tc.queue.Name)
				if diff := cmp.Diff(tc.wantUpdatedMetrics, gotMetricsAfterUpdate, opts...); len(diff) != 0 {
					t.Errorf("Unexpected metrics (-want,+got):\n%s", diff)
				}
			}

			metrics.ClearClusterQueueResourceMetrics(tc.queue.Name)
			endMetrics := allMetricsForQueue(tc.queue.Name)
			if len(endMetrics.NominalDPs) != 0 || len(endMetrics.BorrowingDPs) != 0 || len(endMetrics.UsageDPs) != 0 || len(endMetrics.WeightedShareDPs) != 0 {
				t.Errorf("Unexpected metrics after cleanup:\n%v", endMetrics)
			}
		})
	}
}

func TestClusterQueueDeleteCohortSubtreeMetrics(t *testing.T) {
	testCases := map[string]struct {
		cohorts            []*kueue.Cohort
		clusterQueues      []*kueue.ClusterQueue
		workload           *kueue.Workload
		deleteClusterQueue string
		wantQuota          map[string]float64
		wantReservations   map[string]float64
	}{
		"last ClusterQueue in the cohort": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").
					Cohort("team").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
			},
			workload: workloadForReservation("cq-a", []kueue.FlavorUsage{{
				Name:      "default",
				Resources: []kueue.ResourceUsage{{Name: corev1.ResourceCPU, Total: resource.MustParse("2")}},
			}}),
			deleteClusterQueue: "cq-a",
		},
		"another ClusterQueue remains in the cohort": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").
					Cohort("team").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-b").
					Cohort("team").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "6").Obj()).
					Obj(),
			},
			workload: workloadForReservation("cq-b", []kueue.FlavorUsage{{
				Name:      "default",
				Resources: []kueue.ResourceUsage{{Name: corev1.ResourceCPU, Total: resource.MustParse("2")}},
			}}),
			deleteClusterQueue: "cq-a",
			wantQuota:          map[string]float64{"team": 6},
			wantReservations:   map[string]float64{"team": 2},
		},
		"a child cohort remains under the cohort": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("team").Parent("org").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").
					Cohort("org").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-b").
					Cohort("team").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "6").Obj()).
					Obj(),
			},
			workload: workloadForReservation("cq-b", []kueue.FlavorUsage{{
				Name:      "default",
				Resources: []kueue.ResourceUsage{{Name: corev1.ResourceCPU, Total: resource.MustParse("2")}},
			}}),
			deleteClusterQueue: "cq-a",
			wantQuota:          map[string]float64{"org": 6, "team": 6},
			wantReservations:   map[string]float64{"org": 2, "team": 2},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			t.Cleanup(func() {
				metrics.ClearCohortMetrics("org")
				metrics.ClearCohortMetrics("team")
			})

			cl := utiltesting.NewClientBuilder().Build()
			cqCache := schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cqCache)
			r := NewClusterQueueReconciler(cl, qManager, cqCache)

			for _, cohort := range tc.cohorts {
				if err := cqCache.AddOrUpdateCohort(cohort); err != nil {
					t.Fatalf("Adding cohort to cache: %v", err)
				}
				qManager.AddOrUpdateCohort(ctx, cohort)
			}
			var deleted *kueue.ClusterQueue
			for _, cq := range tc.clusterQueues {
				r.Create(event.TypedCreateEvent[*kueue.ClusterQueue]{Object: cq})
				if cq.Name == tc.deleteClusterQueue {
					deleted = cq
				}
			}
			cqCache.AddOrUpdateWorkload(ctx, log, tc.workload)
			// Mirror the per-ClusterQueue Reconcile, which records the metrics of its cohort.
			for _, cq := range tc.clusterQueues {
				cqCache.RecordCohortMetrics(log, cq.Spec.CohortName)
			}

			r.Delete(event.TypedDeleteEvent[*kueue.ClusterQueue]{Object: deleted})

			gotQuota := make(map[string]float64)
			for _, dp := range testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeQuota, map[string]string{"flavor": "default"}) {
				gotQuota[dp.Labels["cohort"]] = dp.Value
			}
			if diff := cmp.Diff(tc.wantQuota, gotQuota, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected cohort subtree quota (-want,+got):\n%s", diff)
			}
			gotReservations := make(map[string]float64)
			for _, dp := range testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeResourceReservations, map[string]string{"flavor": "default"}) {
				gotReservations[dp.Labels["cohort"]] = dp.Value
			}
			if diff := cmp.Diff(tc.wantReservations, gotReservations, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected cohort subtree resource reservations (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestClusterQueueCustomLabelUpdateMetricRefresh(t *testing.T) {
	unbounded := []configapi.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(configapi.SourceKindClusterQueue).Obj(),
	}
	bounded := []configapi.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(configapi.SourceKindClusterQueue).TrackedValues("alpha", "beta").Obj(),
	}
	mixed := []configapi.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(configapi.SourceKindClusterQueue).TrackedValues("alpha", "beta").Obj(),
		utiltestingapi.MakeCustomLabel("cost_cq").SourceLabelKey("cost").SourceKind(configapi.SourceKindClusterQueue).Obj(),
	}

	testCases := map[string]struct {
		clConfig              []configapi.ControllerMetricsCustomLabel
		reconcileBeforeUpdate bool
		wantOldCountersKept   bool
	}{
		"unbounded labels, reconcile before update": {
			clConfig:              unbounded,
			reconcileBeforeUpdate: true,
		},
		"unbounded labels, update before reconcile": {
			clConfig: unbounded,
		},
		"bounded labels, reconcile before update": {
			clConfig:              bounded,
			reconcileBeforeUpdate: true,
			wantOldCountersKept:   true,
		},
		"bounded labels, update before reconcile": {
			clConfig:            bounded,
			wantOldCountersKept: true,
		},
		"mixed labels": {
			clConfig: mixed,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cLabels := metrics.NewCustomLabels(tc.clConfig)
			t.Cleanup(func() {
				metrics.InitMetricVectors(nil)
			})

			cq := utiltestingapi.MakeClusterQueue("cq").
				Label("team", "alpha").
				Obj()
			updatedCQ := cq.DeepCopy()
			updatedCQ.Labels["team"] = "beta"

			cl := utiltesting.NewClientBuilder().
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				WithObjects(updatedCQ).WithStatusSubresource(updatedCQ).Build()
			cqCache := schdcache.New(cl, schdcache.WithCustomLabels(cLabels))
			qManager := qcache.NewManagerForUnitTests(cl, cqCache,
				qcache.WithCustomLabels(cLabels),
				qcache.WithPreemptionExpectations(preemptexpectations.New()),
			)
			r := NewClusterQueueReconciler(cl, qManager, cqCache, WithClusterQueueCustomLabels(cLabels))

			r.Create(event.TypedCreateEvent[*kueue.ClusterQueue]{Object: cq})
			lq := utiltestingapi.MakeLocalQueue("lq", "default").ClusterQueue(cq.Name).Obj()
			if err := qManager.AddLocalQueue(ctx, lq); err != nil {
				t.Fatalf("Adding localQueue to manager: %v", err)
			}
			wl := utiltestingapi.MakeWorkload("wl", "default").Queue(kueue.LocalQueueName(lq.Name)).Obj()
			if err := qManager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
				t.Fatalf("Adding workload to manager: %v", err)
			}

			// Verify initial metric with custom_team_cq=alpha
			initialAlpha := testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{
				"cluster_queue":  cq.Name,
				"custom_team_cq": "alpha",
			})
			if len(initialAlpha) == 0 {
				t.Fatal("Expected pending workload metric with custom_team_cq=alpha")
			}
			cqRef := kueue.ClusterQueueReference(cq.Name)
			metrics.AdmittedWorkload(cqRef, "", time.Second, cLabels.CQGet(cqRef), nil)
			metrics.ReportMultiKueueWorkloadDispatched(cqRef, "worker1", nil)
			metrics.ReportMultiKueueWorkloadAdmitted(cqRef, "worker1", nil)
			metrics.ReportMultiKueueWorkloadEvicted(cqRef, "worker1", kueue.WorkloadEvictedByPreemption, nil)

			req := ctrl.Request{Name: cq.Name}
			updateEvt := event.TypedUpdateEvent[*kueue.ClusterQueue]{ObjectOld: cq, ObjectNew: updatedCQ}

			if tc.reconcileBeforeUpdate {
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatalf("Reconcile error: %v", err)
				}
				if !r.Update(updateEvt) {
					t.Fatal("Update returned false")
				}
			} else {
				if !r.Update(updateEvt) {
					t.Fatal("Update returned false")
				}
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatalf("Reconcile error: %v", err)
				}
			}

			// Stale alpha series must be cleaned up
			gotAlpha := testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{
				"cluster_queue":  cq.Name,
				"custom_team_cq": "alpha",
			})
			if len(gotAlpha) != 0 {
				t.Errorf("Expected stale custom_team_cq=alpha series to be cleaned up, got %v", gotAlpha)
			}

			// New beta series must be present
			gotBeta := testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{
				"cluster_queue":  cq.Name,
				"custom_team_cq": "beta",
			})
			if len(gotBeta) == 0 {
				t.Errorf("Expected custom_team_cq=beta series to be reported")
			}

			// Counters and histograms keep their old series only for bounded labels
			alphaLabels := map[string]string{"cluster_queue": cq.Name, "custom_team_cq": "alpha"}
			wantSeries := 0
			if tc.wantOldCountersKept {
				wantSeries = 1
			}
			if got := testingmetrics.CollectFilteredGaugeVec(metrics.AdmittedWorkloadsTotal, alphaLabels); len(got) != wantSeries {
				t.Errorf("Unexpected admitted workloads counter with custom_team_cq=alpha: want %d series, got %v", wantSeries, got)
			} else if len(got) == 1 && got[0].Value != 1 {
				t.Errorf("Expected the kept admitted workloads counter with custom_team_cq=alpha to keep value 1, got %v", got)
			}
			if got := testingmetrics.CollectFilteredGaugeVec(metrics.AdmissionWaitTime, alphaLabels); len(got) != wantSeries {
				t.Errorf("Unexpected admission wait time histogram with custom_team_cq=alpha: want %d series, got %v", wantSeries, got)
			}

			// MultiKueue counters carry no custom labels, so the label update must keep them.
			multiKueueCounters := map[string]prometheus.Collector{
				"workloads_dispatched_total": metrics.MultiKueueWorkloadsDispatchedTotal,
				"workloads_admitted_total":   metrics.MultiKueueWorkloadsAdmittedTotal,
				"workloads_evicted_total":    metrics.MultiKueueWorkloadsEvictedTotal,
			}
			for name, counter := range multiKueueCounters {
				got := testingmetrics.CollectFilteredGaugeVec(counter, map[string]string{"cluster_queue": cq.Name})
				if len(got) != 1 || got[0].Value != 1 {
					t.Errorf("Expected %s to keep value 1 after the label update, got %v", name, got)
				}
			}
		})
	}
}

func TestClusterQueueUpdateAnnotationRequeue(t *testing.T) {
	const (
		cqName = kueue.ClusterQueueReference("cq")
		lqName = kueue.LocalQueueName("lq")
	)

	testCases := map[string]struct {
		deepIntegration         bool
		configurablePreemptions bool
		oldPreemptionConfig     string
		newPreemptionConfig     string
		oldAssignmentPlanner    string
		newAssignmentPlanner    string
		wantRequeued            bool
	}{
		"deepIntegration enabled: reschedule when adding annotation value": {
			deepIntegration:      true,
			oldAssignmentPlanner: "",
			newAssignmentPlanner: string(kueue.KubeSchedulerShallowIntegration),
			wantRequeued:         true,
		},
		"deepIntegration enabled: reschedule when removing annotation value": {
			deepIntegration:      true,
			oldAssignmentPlanner: string(kueue.KubeSchedulerShallowIntegration),
			newAssignmentPlanner: "",
			wantRequeued:         true,
		},
		"deepIntegration enabled: reschedule when changing annotation value": {
			deepIntegration:      true,
			oldAssignmentPlanner: string(kueue.KubeSchedulerShallowIntegration),
			newAssignmentPlanner: string(kueue.KubeSchedulerDeepIntegration),
			wantRequeued:         true,
		},
		"deepIntegration enabled: don't reschedule when annotation value stays the same": {
			deepIntegration:      true,
			oldAssignmentPlanner: string(kueue.KubeSchedulerShallowIntegration),
			newAssignmentPlanner: string(kueue.KubeSchedulerShallowIntegration),
			wantRequeued:         false,
		},
		"deepIntegration disabled: don't reschedule when adding annotation value": {
			deepIntegration:      false,
			oldAssignmentPlanner: "",
			newAssignmentPlanner: string(kueue.KubeSchedulerShallowIntegration),
			wantRequeued:         false,
		},
		"deepIntegration disabled: don't reschedule when removing annotation value": {
			deepIntegration:      false,
			oldAssignmentPlanner: string(kueue.KubeSchedulerShallowIntegration),
			newAssignmentPlanner: "",
			wantRequeued:         false,
		},
		"deepIntegration disabled: don't reschedule when changing annotation value": {
			deepIntegration:      false,
			oldAssignmentPlanner: string(kueue.KubeSchedulerShallowIntegration),
			newAssignmentPlanner: string(kueue.KubeSchedulerDeepIntegration),
			wantRequeued:         false,
		},
		"deepIntegration disabled: don't reschedule when annotation value stays the same": {
			deepIntegration:      false,
			oldAssignmentPlanner: string(kueue.KubeSchedulerShallowIntegration),
			newAssignmentPlanner: string(kueue.KubeSchedulerShallowIntegration),
			wantRequeued:         false,
		},
		"ConfigurablePreemptions enabled: add PreemptionConfig reference": {
			configurablePreemptions: true,
			newPreemptionConfig:     "policy-a",
			wantRequeued:            true,
		},
		"ConfigurablePreemptions enabled: change PreemptionConfig reference": {
			configurablePreemptions: true,
			oldPreemptionConfig:     "policy-a",
			newPreemptionConfig:     "policy-b",
			wantRequeued:            true,
		},
		"ConfigurablePreemptions enabled: remove PreemptionConfig reference": {
			configurablePreemptions: true,
			oldPreemptionConfig:     "policy-a",
			wantRequeued:            true,
		},
		"ConfigurablePreemptions enabled: PreemptionConfig reference unchanged": {
			configurablePreemptions: true,
			oldPreemptionConfig:     "policy-a",
			newPreemptionConfig:     "policy-a",
			wantRequeued:            false,
		},
		"ConfigurablePreemptions enabled: no PreemptionConfig reference before or after update": {
			configurablePreemptions: true,
			wantRequeued:            false,
		},
		"ConfigurablePreemptions disabled: add PreemptionConfig reference": {
			configurablePreemptions: false,
			newPreemptionConfig:     "policy-a",
			wantRequeued:            false,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, tc.deepIntegration)
			features.SetFeatureGateDuringTest(t, features.ConfigurablePreemptions, tc.configurablePreemptions)
			ctx, log := utiltesting.ContextWithLog(t)

			oldCQ := utiltestingapi.MakeClusterQueue(string(cqName))
			newCQ := utiltestingapi.MakeClusterQueue(string(cqName))
			if tc.oldAssignmentPlanner != "" {
				oldCQ.Annotation(kueue.PreferredAssignmentPlannerAnnotation, tc.oldAssignmentPlanner)
			}
			if tc.newAssignmentPlanner != "" {
				newCQ.Annotation(kueue.PreferredAssignmentPlannerAnnotation, tc.newAssignmentPlanner)
			}
			if tc.oldPreemptionConfig != "" {
				oldCQ.Annotation(kueuealpha.PreemptionConfigNameAnnotation, tc.oldPreemptionConfig)
			}
			if tc.newPreemptionConfig != "" {
				newCQ.Annotation(kueuealpha.PreemptionConfigNameAnnotation, tc.newPreemptionConfig)
			}
			wl := utiltestingapi.MakeWorkload("wl", "default").Queue(lqName).Obj()
			wlKey := workload.Key(wl)

			cl := utiltesting.NewClientBuilder().
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				WithObjects(utiltesting.MakeNamespace("default"), wl).
				Build()
			cqCache := schdcache.New(cl)
			qManager, requeuer := qcache.NewManagerForUnitTestsWithRequeuer(cl, cqCache,
				qcache.WithPreemptionExpectations(preemptexpectations.New()),
			)
			r := NewClusterQueueReconciler(cl, qManager, cqCache)

			r.Create(event.TypedCreateEvent[*kueue.ClusterQueue]{Object: oldCQ.Obj()})
			// Drain any requeue notifications generated during initial setup.
			requeuer.ProcessRequeues(ctx)
			lq := utiltestingapi.MakeLocalQueue(string(lqName), "default").ClusterQueue(string(cqName)).Obj()
			if err := qManager.AddLocalQueue(ctx, lq); err != nil {
				t.Fatalf("Adding localQueue to manager: %v", err)
			}
			if err := qManager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
				t.Fatalf("Adding workload to manager: %v", err)
			}
			heads := qManager.Heads(ctx)
			if len(heads) != 1 {
				t.Fatalf("Expected 1 head workload, got %d", len(heads))
			}
			if !qManager.RequeueWorkload(ctx, &heads[0].Info, qcache.RequeueReasonGeneric, "") {
				t.Fatal("Expected RequeueWorkload to move workload to inadmissible queue")
			}

			wantInCQ := map[kueue.ClusterQueueReference][]workload.Reference{
				cqName: {wlKey},
			}
			if diff := cmp.Diff(wantInCQ, qManager.DumpInadmissible()); diff != "" {
				t.Fatalf("Precondition: expected workload in inadmissible queue (-want,+got):\n%s", diff)
			}

			r.Update(event.TypedUpdateEvent[*kueue.ClusterQueue]{ObjectOld: oldCQ.Obj(), ObjectNew: newCQ.Obj()})
			requeuer.ProcessRequeues(ctx)

			var wantActive, wantInadmissible map[kueue.ClusterQueueReference][]workload.Reference
			if tc.wantRequeued {
				wantActive = wantInCQ
			} else {
				wantInadmissible = wantInCQ
			}
			if diff := cmp.Diff(wantActive, qManager.Dump(), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected active queue contents after Update (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(wantInadmissible, qManager.DumpInadmissible(), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected inadmissible queue contents after Update (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestRecordClusterQueueLendableUnusedQuotaMetrics(t *testing.T) {
	testCases := map[string]struct {
		addFlavor    bool
		stopPolicy   kueue.StopPolicy
		lendingLimit string
		noCohort     bool
		deleted      bool
		usage        string
		wantLendable float64
	}{
		"active no lending limit": {
			addFlavor:    true,
			usage:        "4",
			wantLendable: 6,
		},
		"active lending limit below nominal": {
			addFlavor:    true,
			lendingLimit: "6",
			usage:        "4",
			wantLendable: 6,
		},
		"active usage exceeds local quota": {
			addFlavor:    true,
			lendingLimit: "6",
			usage:        "6",
			wantLendable: 4,
		},
		"active lending limit zero": {
			addFlavor:    true,
			lendingLimit: "0",
			usage:        "1",
			wantLendable: 0,
		},
		"active fully utilized": {
			addFlavor:    true,
			lendingLimit: "6",
			usage:        "10",
			wantLendable: 0,
		},
		"active borrowing queue": {
			addFlavor:    true,
			lendingLimit: "6",
			usage:        "12",
			wantLendable: 0,
		},
		"active cluster queue without cohort reports zero": {
			addFlavor:    true,
			noCohort:     true,
			usage:        "4",
			wantLendable: 0,
		},
		"stopped cluster queue reports zero": {
			addFlavor:    true,
			stopPolicy:   kueue.Hold,
			lendingLimit: "6",
			usage:        "1",
			wantLendable: 0,
		},
		"pending cluster queue reports zero": {
			addFlavor:    false,
			usage:        "1",
			wantLendable: 0,
		},
		"terminating cluster queue reports zero": {
			addFlavor:    true,
			deleted:      true,
			usage:        "4",
			wantLendable: 0,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)

			cqBuilder := utiltestingapi.MakeClusterQueue("lendable-cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor").Resource(corev1.ResourceCPU, "10", "", tc.lendingLimit).Obj()).
				Finalizers(kueue.ResourceInUseFinalizerName)
			if !tc.noCohort {
				cqBuilder = cqBuilder.Cohort("cohort")
			}
			if tc.stopPolicy != "" {
				cqBuilder = cqBuilder.StopPolicy(tc.stopPolicy)
			}
			cq := cqBuilder.Obj()

			cl := utiltesting.NewClientBuilder().WithObjects(cq).WithStatusSubresource(cq).Build()
			cqCache := schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cqCache)
			if tc.addFlavor {
				cqCache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("flavor").Obj())
			}

			t.Cleanup(func() {
				metrics.ClearClusterQueueResourceMetrics(cq.Name)
			})

			if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Unexpected error adding queue: %v", err)
			}
			if err := qManager.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Inserting clusterQueue in manager: %v", err)
			}

			if tc.usage != "0" {
				wl := workloadForReservation("lendable-cq", []kueue.FlavorUsage{{
					Name: "flavor",
					Resources: []kueue.ResourceUsage{{
						Name:  corev1.ResourceCPU,
						Total: resource.MustParse(tc.usage),
					}},
				}})
				cqCache.AddOrUpdateWorkload(ctx, log, wl)
			}

			cqCache.RecordClusterQueueResourceMetrics(log, kueue.ClusterQueueReference(cq.Name))
			if tc.deleted {
				r := NewClusterQueueReconciler(cl, qManager, cqCache, WithReportResourceMetrics(true))
				if err := cl.Delete(ctx, cq); err != nil {
					t.Fatalf("Failed to delete ClusterQueue: %v", err)
				}
				if _, err := r.Reconcile(ctx, ctrl.Request{Name: cq.Name}); err != nil {
					t.Fatalf("Reconcile failed: %v", err)
				}
			}
			got := testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueLendableUnusedQuota, map[string]string{"cluster_queue": cq.Name})
			if len(got) != 1 {
				t.Fatalf("expected 1 lendable metric, got %d", len(got))
			}
			if diff := cmp.Diff(tc.wantLendable, got[0].Value); diff != "" {
				t.Fatalf("unexpected lendable value (-want,+got):\n%s", diff)
			}
		})
	}
}
