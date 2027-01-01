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
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utilslices "sigs.k8s.io/kueue/pkg/util/slices"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingleaderworkerset "sigs.k8s.io/kueue/pkg/util/testingjobs/leaderworkerset"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var errFake = errors.New("fake error")

func TestWlReconcile(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	earlier := now.Add(-time.Second)
	muchEarlier := now.Add(-time.Hour)
	fakeClock := testingclock.NewFakeClock(now)

	objCheckOpts := cmp.Options{
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
		cmpopts.IgnoreFields(kueue.AdmissionCheckState{}, "LastTransitionTime"),
		cmpopts.IgnoreFields(kueue.PreemptionGateState{}, "LastTransitionTime"),
		cmpopts.SortSlices(func(a, b metav1.Condition) bool { return a.Type < b.Type }),
	}

	baseWorkloadBuilder := utiltestingapi.MakeWorkload("wl1", TestNamespace)
	baseAdmittedManagerWorkloadBuilder := baseWorkloadBuilder.Clone().
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:    "ac1",
			State:   kueue.CheckStateReady,
			Message: `The workload was admitted on "worker1"`,
		}).
		ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
		ClusterName("worker1")
	baseAdmittedWorkerWorkloadBuilder := baseWorkloadBuilder.Clone().
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
		Label(kueue.MultiKueueOriginLabel, defaultOrigin).
		Condition(metav1.Condition{
			Type:   kueue.WorkloadAdmitted,
			Status: metav1.ConditionTrue,
			Reason: "Admitted",
		})
	baseJobBuilder := testingjob.MakeJob("job1", TestNamespace).Suspend(false)
	baseJobManagedByKueueBuilder := baseJobBuilder.Clone().ManagedBy(kueue.MultiKueueControllerName)
	// The fake client leaves the Workload UID empty unless explicitly set.
	const firstAttempt = "/0"
	const secondAttempt = "/1"
	workerDeactivatedWorkloadWithoutAttemptBuilder := baseWorkloadBuilder.Clone().
		Label(kueue.MultiKueueOriginLabel, defaultOrigin).
		Active(false).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadEvicted,
			Status:  metav1.ConditionTrue,
			Reason:  "DeactivatedDueToAdmissionCheck",
			Message: "The workload is deactivated due to Admission check(s): [prov-req], were rejected",
		})
	workerDeactivatedWorkloadBuilder := workerDeactivatedWorkloadWithoutAttemptBuilder.Clone().
		Annotation(dispatchAttemptAnnotation, firstAttempt)
	deactivatedAdmittedWorkerWorkload := baseWorkloadBuilder.Clone().
		Label(kueue.MultiKueueOriginLabel, defaultOrigin).
		Annotation(dispatchAttemptAnnotation, firstAttempt).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), earlier).
		AdmittedAt(true, earlier).
		Active(false).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadDeactivationTarget,
			Status:  metav1.ConditionTrue,
			Reason:  kueue.WorkloadEvictedByAdmissionCheck,
			Message: "Admission check(s): [prov-req], were rejected",
		})
	admittedWorkerWorkload := baseWorkloadBuilder.Clone().
		Label(kueue.MultiKueueOriginLabel, defaultOrigin).
		Annotation(dispatchAttemptAnnotation, firstAttempt).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
		AdmittedAt(true, now)
	pendingManagerWorkload := baseWorkloadBuilder.Clone().
		AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
		ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), earlier)
	pendingWorkerWorkload := baseWorkloadBuilder.Clone().
		Label(kueue.MultiKueueOriginLabel, defaultOrigin).
		Annotation(dispatchAttemptAnnotation, firstAttempt)

	cases := map[string]struct {
		featureGates map[featuregate.Feature]bool

		reconcileFor             string
		managersWorkloads        []kueue.Workload
		managersJobs             []batchv1.Job
		managersDeletedWorkloads []*kueue.Workload
		worker1Workloads         []kueue.Workload
		worker1Jobs              []batchv1.Job
		worker1Reconnecting      bool
		worker1DisconnectedSince *time.Time
		worker1OnUpdateError     error
		// worker1DropsPriorityBoost makes worker1 behave as a cluster whose Workload CRD
		// does not have the priorityBoost field.
		worker1DropsPriorityBoost bool
		worker1RemovedFromConfig  bool
		// worker1NotInClustersReconciler keeps the MultiKueueCluster of worker1 but not its
		// client in the clusters reconciler, as after a restart before the cluster is reconciled.
		worker1NotInClustersReconciler bool
		dispatcherName                 *string

		// second worker
		useSecondWorker          bool
		worker2Reconnecting      bool
		worker2DisconnectedSince *time.Time
		worker2OnDeleteError     error
		worker2OnGetError        error
		worker2OnCreateError     error
		worker2Workloads         []kueue.Workload
		worker2Jobs              []batchv1.Job

		wantError             error
		wantResult            *reconcile.Result
		wantEvents            []utiltesting.EventRecord
		wantManagersWorkloads []kueue.Workload
		wantManagersJobs      []batchv1.Job
		wantWorker1Workloads  []kueue.Workload
		wantWorker1Jobs       []batchv1.Job

		// second worker
		wantWorker2Workloads []kueue.Workload
		wantWorker2Jobs      []batchv1.Job
	}{
		"deleted regular workload is removed from the cache": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobBuilder.DeepCopy()},
			managersDeletedWorkloads: []*kueue.Workload{
				baseWorkloadBuilder.Clone().
					DeletionTimestamp(now).
					Finalizers(kueue.ResourceInUseFinalizerName).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobBuilder.DeepCopy()},
		},
		"deleted MultiKueue workload is deleted from cache - the worker will be deleted by GC": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersDeletedWorkloads: []*kueue.Workload{
				baseWorkloadBuilder.Clone().
					DeletionTimestamp(now).
					Finalizers(kueue.ResourceInUseFinalizerName).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStateRejected}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"missing workload": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "missing workload",
		},
		"missing workload (in deleted workload cache)": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersDeletedWorkloads: []*kueue.Workload{
				baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"missing workload (in deleted workload cache), reconnecting worker, GC handles cleanup": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersDeletedWorkloads: []*kueue.Workload{
				baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			useSecondWorker:          true,
			worker2Reconnecting:      true,
			worker2DisconnectedSince: new(now),
			worker2OnGetError:        errFake,
		},
		"missing workload (in deleted workload cache), no remote objects": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersDeletedWorkloads: []*kueue.Workload{
				baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
		},
		"unmanaged wl (no ac) is ignored": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.DeepCopy(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.DeepCopy(),
			},
		},
		"unmanaged wl (no parent) is rejected": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStateRejected, Message: `No multikueue adapter found, Previously: "Pending"`}).
					Obj(),
			},
		},
		"unmanaged wl (owned by pod) is rejected": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "uid1").
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "uid1").
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStateRejected, Message: `No multikueue adapter found for owner kind "/v1, Kind=Pod", Previously: "Pending"`}).
					Obj(),
			},
		},
		"unmanaged wl (job not managed by multikueue) is rejected": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStateRejected, Message: `The owner is not managed by Kueue: Expecting spec.managedBy to be "kueue.x-k8s.io/multikueue" not "", Previously: "Pending"`}).
					Obj(),
			},
		},
		"failing to read from a worker": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					Obj(),
			},
			useSecondWorker:   true,
			worker2OnGetError: errFake,

			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					Obj(),
			},
			wantError: errFake,
		},
		"reconnecting clients are skipped": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					Obj(),
			},
			useSecondWorker:          true,
			worker2Reconnecting:      true,
			worker2DisconnectedSince: new(now),
			worker2OnGetError:        errFake,

			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					Obj(),
			},
			wantResult: &reconcile.Result{RequeueAfter: defaultWorkerLostTimeout},
			wantError:  nil,
		},
		"wl without reservation, reconnecting worker with remote workload, requeues for cleanup": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					Obj(),
			},
			useSecondWorker:          true,
			worker2Reconnecting:      true,
			worker2DisconnectedSince: new(now),
			worker2OnGetError:        errFake,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},

			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantResult: &reconcile.Result{RequeueAfter: defaultWorkerLostTimeout},
			wantError:  nil,
		},
		"wl without reservation, clears the workload objects": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					Obj(),
			},
		},
		"wl with reservation, creates remote workloads, worker2 fails": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			useSecondWorker:      true,
			worker2OnCreateError: errFake,

			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					Obj(),
			},
			wantError: errFake,
		},
		"wl with reservation, creates missing workloads": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			useSecondWorker: true,

			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},

			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					Obj(),
			},
		},
		"wl with reservation keeps the remote workload deactivated by a worker": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*workerDeactivatedWorkloadBuilder.DeepCopy(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*workerDeactivatedWorkloadBuilder.DeepCopy(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"wl with reservation is rejected when all worker clusters deactivated the remote workload": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*workerDeactivatedWorkloadBuilder.DeepCopy(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRejected,
						Message: `The workload was deactivated on all worker clusters: worker1 (DeactivatedDueToAdmissionCheck): The workload is deactivated due to Admission check(s): [prov-req], were rejected, Previously: "Pending"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*workerDeactivatedWorkloadBuilder.DeepCopy(),
			},
		},
		"elastic wl is rejected when its assigned worker deactivated it despite another worker's admission": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadIdentifierAnnotations: false,
				features.ElasticJobsViaWorkloadSlices:  true,
			},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{*workerDeactivatedWorkloadBuilder.DeepCopy()},
			useSecondWorker:  true,
			worker2Workloads: []kueue.Workload{*admittedWorkerWorkload.DeepCopy()},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRejected,
						Message: `The workload was deactivated on all worker clusters: worker1 (DeactivatedDueToAdmissionCheck): The workload is deactivated due to Admission check(s): [prov-req], were rejected, Previously: "Pending"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{*workerDeactivatedWorkloadBuilder.DeepCopy()},
			wantWorker2Workloads: []kueue.Workload{*admittedWorkerWorkload.DeepCopy()},
		},
		"wl with reservation is not rejected while a worker cluster that did not deactivate the remote workload is unreachable": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					Obj(),
			},
			worker1Workloads:         []kueue.Workload{*workerDeactivatedWorkloadBuilder.DeepCopy()},
			useSecondWorker:          true,
			worker2Reconnecting:      true,
			worker2DisconnectedSince: new(now),
			wantManagersJobs:         []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{*workerDeactivatedWorkloadBuilder.DeepCopy()},
		},
		"wl with reservation is not rejected while the incremental dispatcher has not nominated every worker cluster": {
			featureGates:   map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor:   "wl1",
			dispatcherName: new(config.MultiKueueDispatcherModeIncremental),
			managersJobs:   []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{*workerDeactivatedWorkloadBuilder.DeepCopy()},
			useSecondWorker:  true,
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{*workerDeactivatedWorkloadBuilder.DeepCopy()},
		},
		"wl evicted on the manager while it still holds quota, nominates no workers": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					EvictedAt(now).
					Obj(),
			},
			useSecondWorker: true,

			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					EvictedAt(now).
					Obj(),
			},
		},
		"wl evicted on the manager is not rejected when the remote workload is deactivated": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					EvictedAt(now).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Active(false).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadDeactivationTarget,
						Status: metav1.ConditionTrue,
						Reason: kueue.WorkloadEvictedOnManagerCluster,
					}).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					EvictedAt(now).
					Obj(),
			},
		},
		"wl that reserved quota again recreates the remote workload deactivated by its earlier eviction on the manager": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					Active(false).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  "DeactivatedDueToEvictedOnManagerCluster",
						Message: "The workload is deactivated due to Evicted on manager: Preempted",
					}).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					Obj(),
			},
		},
		"wl that reserved quota again recreates the remote workload that its earlier eviction on the manager is deactivating": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					Active(false).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadDeactivationTarget,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedOnManagerCluster,
						Message: "Evicted on manager: Preempted",
					}).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					Obj(),
			},
		},
		"wl with two releases and one eviction recreates a deactivated remote from the second attempt": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					QuotaReleaseCount(2).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadDeactivated,
						UnderlyingCause: kueue.WorkloadEvictedByAdmissionCheck,
						Count:           1,
					}).
					NominatedClusterNames("worker1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*workerDeactivatedWorkloadWithoutAttemptBuilder.Clone().
					Annotation(dispatchAttemptAnnotation, secondAttempt).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					QuotaReleaseCount(2).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadDeactivated,
						UnderlyingCause: kueue.WorkloadEvictedByAdmissionCheck,
						Count:           1,
					}).
					NominatedClusterNames("worker1").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, "/2").
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					Obj(),
			},
		},
		"wl that reserved quota again in the same second recreates a deactivated remote workload from an earlier attempt": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					QuotaReleaseCount(1).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadDeactivated,
						UnderlyingCause: kueue.WorkloadEvictedByAdmissionCheck,
						Count:           1,
					}).
					NominatedClusterNames("worker1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*workerDeactivatedWorkloadWithoutAttemptBuilder.Clone().
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					QuotaReleaseCount(1).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadDeactivated,
						UnderlyingCause: kueue.WorkloadEvictedByAdmissionCheck,
						Count:           1,
					}).
					NominatedClusterNames("worker1").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, secondAttempt).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					Obj(),
			},
		},
		"wl that reserved quota again without eviction recreates a deactivated remote workload from an earlier attempt": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					QuotaReleaseCount(1).
					NominatedClusterNames("worker1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*workerDeactivatedWorkloadWithoutAttemptBuilder.Clone().
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					QuotaReleaseCount(1).
					NominatedClusterNames("worker1").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, secondAttempt).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					Obj(),
			},
		},
		"wl with reservation recreates a deactivated remote workload without an attempt annotation": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*workerDeactivatedWorkloadWithoutAttemptBuilder.DeepCopy(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					Obj(),
			},
		},
		"wl with reservation recreates a stale deactivated remote workload even when another worker deactivated the current attempt": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					QuotaReleaseCount(1).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadDeactivated,
						UnderlyingCause: kueue.WorkloadEvictedByAdmissionCheck,
						Count:           1,
					}).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*workerDeactivatedWorkloadWithoutAttemptBuilder.Clone().
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*workerDeactivatedWorkloadWithoutAttemptBuilder.Clone().
					Annotation(dispatchAttemptAnnotation, secondAttempt).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					QuotaReleaseCount(1).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadDeactivated,
						UnderlyingCause: kueue.WorkloadEvictedByAdmissionCheck,
						Count:           1,
					}).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, secondAttempt).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*workerDeactivatedWorkloadWithoutAttemptBuilder.Clone().
					Annotation(dispatchAttemptAnnotation, secondAttempt).
					Obj(),
			},
		},
		"ready wl keeps its deactivated admitted worker despite a later active admission": {
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), earlier).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs:     []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{*deactivatedAdmittedWorkerWorkload.DeepCopy()},
			useSecondWorker:  true,
			worker2Workloads: []kueue.Workload{*admittedWorkerWorkload.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), earlier).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs:     []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{*deactivatedAdmittedWorkerWorkload.DeepCopy()},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"pending wl prefers the active admitted worker over an earlier deactivated admission": {
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), earlier).
					Obj(),
			},
			managersJobs:     []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{*deactivatedAdmittedWorkerWorkload.DeepCopy()},
			useSecondWorker:  true,
			worker2Workloads: []kueue.Workload{*admittedWorkerWorkload.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker2"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), earlier).
					ClusterName("worker2").
					Obj(),
			},
			wantManagersJobs:     []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker2Workloads: []kueue.Workload{*admittedWorkerWorkload.DeepCopy()},
			wantWorker2Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkloadBuilder.DeepCopy()),
					EventType: "Normal",
					Reason:    "MultiKueue",
					Message:   `The workload was admitted on "worker2"`,
				},
			},
			wantResult: &reconcile.Result{RequeueAfter: defaultWorkerLostTimeout, Priority: new(handler.LowPriority)},
		},
		"pending wl waits for another worker instead of selecting a deactivated admission": {
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*pendingManagerWorkload.Clone().NominatedClusterNames("worker1", "worker2").Obj(),
			},
			managersJobs:     []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{*deactivatedAdmittedWorkerWorkload.DeepCopy()},
			useSecondWorker:  true,
			worker2Workloads: []kueue.Workload{*pendingWorkerWorkload.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*pendingManagerWorkload.Clone().NominatedClusterNames("worker1", "worker2").Obj(),
			},
			wantManagersJobs:     []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{*deactivatedAdmittedWorkerWorkload.DeepCopy()},
			wantWorker2Workloads: []kueue.Workload{*pendingWorkerWorkload.DeepCopy()},
		},
		"pending wl ignores a stale inactive admission retained by a priority update": {
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*pendingManagerWorkload.Clone().QuotaReleaseCount(1).NominatedClusterNames("worker1", "worker2").Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*deactivatedAdmittedWorkerWorkload.Clone().WorkloadPriorityClassRef("old").Priority(100).Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*pendingWorkerWorkload.Clone().Annotation(dispatchAttemptAnnotation, secondAttempt).Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*pendingManagerWorkload.Clone().QuotaReleaseCount(1).NominatedClusterNames("worker1", "worker2").Obj(),
			},
			wantManagersJobs:     []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{*deactivatedAdmittedWorkerWorkload.DeepCopy()},
			wantWorker2Workloads: []kueue.Workload{
				*pendingWorkerWorkload.Clone().Annotation(dispatchAttemptAnnotation, secondAttempt).Obj(),
			},
		},
		"pending elastic wl ignores another admission when the assigned worker is unreachable": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: true},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*pendingManagerWorkload.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs:             []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Reconnecting:      true,
			worker1DisconnectedSince: new(now),
			useSecondWorker:          true,
			worker2Workloads:         []kueue.Workload{*admittedWorkerWorkload.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*pendingManagerWorkload.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantError:        admissioncheck.ErrNoRemoteClientForNominatedCluster,
		},
		"pending wl waits for an unreachable worker instead of selecting a deactivated admission": {
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*pendingManagerWorkload.Clone().NominatedClusterNames("worker1").Obj(),
			},
			managersJobs:             []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads:         []kueue.Workload{*deactivatedAdmittedWorkerWorkload.DeepCopy()},
			useSecondWorker:          true,
			worker2Reconnecting:      true,
			worker2DisconnectedSince: new(now),
			wantManagersWorkloads: []kueue.Workload{
				*pendingManagerWorkload.Clone().NominatedClusterNames("worker1").Obj(),
			},
			wantManagersJobs:     []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{*deactivatedAdmittedWorkerWorkload.DeepCopy()},
		},
		"pending wl dispatches to a new worker instead of selecting a deactivated admission": {
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*pendingManagerWorkload.Clone().NominatedClusterNames("worker1").Obj(),
			},
			managersJobs:     []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{*deactivatedAdmittedWorkerWorkload.DeepCopy()},
			useSecondWorker:  true,
			wantManagersWorkloads: []kueue.Workload{
				*pendingManagerWorkload.Clone().NominatedClusterNames("worker1", "worker2").Obj(),
			},
			wantManagersJobs:     []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{*deactivatedAdmittedWorkerWorkload.DeepCopy()},
			wantWorker2Workloads: []kueue.Workload{
				*pendingWorkerWorkload.Clone().PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).Obj(),
			},
		},
		"pending wl keeps the admitted remote workload deactivated by its worker instead of rejecting it": {
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), earlier).
					Obj(),
			},
			managersJobs:     []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{*deactivatedAdmittedWorkerWorkload.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), earlier).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs:     []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{*deactivatedAdmittedWorkerWorkload.DeepCopy()},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkloadBuilder.DeepCopy()),
					EventType: "Normal",
					Reason:    "MultiKueue",
					Message:   `The workload was admitted on "worker1"`,
				},
			},
			wantResult: &reconcile.Result{RequeueAfter: defaultWorkerLostTimeout, Priority: new(handler.LowPriority)},
		},
		"manager wl evicted after worker rejection does not create a missing worker job": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Active(false).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  "DeactivatedDueToAdmissionCheck",
						Message: "The workload is deactivated due to Admission check(s): [ac1], were rejected",
					}).
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					Active(false).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  "DeactivatedDueToAdmissionCheck",
						Message: "The workload is deactivated due to Admission check(s): [prov-req], were rejected",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Active(false).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  "DeactivatedDueToAdmissionCheck",
						Message: "The workload is deactivated due to Admission check(s): [ac1], were rejected",
					}).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					Active(false).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  "DeactivatedDueToAdmissionCheck",
						Message: "The workload is deactivated due to Admission check(s): [prov-req], were rejected",
					}).
					Obj(),
			},
		},
		"remote wl with reservation but not admitted - other workers not deleted": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"wl with reservation, reports the quota reservation failures of the workers": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved,
						Message: "DeviceClass gpu.example.com is not mapped",
					}).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message: "insufficient quota for cpu",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStatePending,
						Message: "No worker cluster reserved quota: worker1 (DRAResourcesUnresolved): DeviceClass gpu.example.com is not mapped; worker2 (WaitingForQuota): insufficient quota for cpu",
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved,
						Message: "DeviceClass gpu.example.com is not mapped",
					}).
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message: "insufficient quota for cpu",
					}).
					Obj(),
			},
		},
		"wl with reservation, names the unreachable workers in the reported quota reservation failures": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved,
						Message: "DeviceClass gpu.example.com is not mapped",
					}).
					Obj(),
			},
			useSecondWorker:          true,
			worker2Reconnecting:      true,
			worker2DisconnectedSince: new(now),
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStatePending,
						Message: "No worker cluster reserved quota: worker1 (DRAResourcesUnresolved): DeviceClass gpu.example.com is not mapped; unreachable: worker2",
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved,
						Message: "DeviceClass gpu.example.com is not mapped",
					}).
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"wl with reservation, refreshes the reported quota reservation failures when the workers change their status": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStatePending,
						Message: "No worker cluster reserved quota: worker1 (DRAResourcesUnresolved): DeviceClass gpu.example.com is not mapped; worker2 (WaitingForQuota): insufficient quota for cpu",
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message: "insufficient quota for example.com/gpu",
					}).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStatePending,
						Message: "No worker cluster reserved quota: worker1 (WaitingForQuota): insufficient quota for example.com/gpu",
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message: "insufficient quota for example.com/gpu",
					}).
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"wl with reservation, clears the reported quota reservation failures when a worker reserves quota": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStatePending,
						Message: "No worker cluster reserved quota: worker1 (WaitingForQuota): insufficient quota for cpu",
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message: "insufficient quota for cpu",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message: "insufficient quota for cpu",
					}).
					Obj(),
			},
		},
		"wl with reservation, keeps an admission check message set on another transition when no worker reports a quota reservation failure": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStatePending,
						Message: "Reset to Pending after eviction. Previously: Retry",
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStatePending,
						Message: "Reset to Pending after eviction. Previously: Retry",
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"remote wl admitted - other workers deleted": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkloadBuilder.DeepCopy()),
					EventType: "Normal",
					Reason:    "MultiKueue",
					Message:   `The workload was admitted on "worker1"`,
				},
			},
			wantResult: &reconcile.Result{RequeueAfter: defaultWorkerLostTimeout, Priority: new(handler.LowPriority)},
		},
		"tolerations added to the local workload are copied to the admitted remote workload": {
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"remote workload is kept and the job is synced when the worker rejects the added tolerations": {
			reconcileFor:         "wl1",
			worker1OnUpdateError: apierrors.NewForbidden(kueue.Resource("workloads"), "wl1", errors.New("podSets are immutable")),
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"remote workload is deleted when tolerations are added to the local workload and AllowAddingPodTemplateTolerations is disabled": {
			featureGates: map[featuregate.Feature]bool{features.AllowAddingPodTemplateTolerations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRetry,
						Message: `Admitting remote no longer exists, Previously: "Ready"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
		},
		"priority boost is updated in place on the remote": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false, features.PriorityBoost: true},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Priority(100).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Priority(100).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Priority(100).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Priority(100).
					PriorityBoost(200).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"priority boost is updated in place on the remote with a Kubernetes PriorityClass": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false, features.PriorityBoost: true},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodPriorityClassRef("pc").Priority(100).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodPriorityClassRef("pc").Priority(100).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodPriorityClassRef("pc").Priority(100).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodPriorityClassRef("pc").Priority(100).
					PriorityBoost(200).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"remote is kept when the worker drops the priority boost": {
			featureGates:              map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false, features.PriorityBoost: true},
			reconcileFor:              "wl1",
			worker1DropsPriorityBoost: true,
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodPriorityClassRef("pc").Priority(100).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodPriorityClassRef("pc").Priority(100).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodPriorityClassRef("pc").Priority(100).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodPriorityClassRef("pc").Priority(100).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"priority boost is updated in place on the remote with a WorkloadPriorityClass": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false, features.PriorityBoost: true},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("wpc").Priority(100).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("wpc").Priority(100).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("wpc").Priority(100).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("wpc").Priority(100).
					PriorityBoost(200).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"priority boost is updated in place on the remote when the feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false, features.PriorityBoost: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Priority(100).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Priority(100).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Priority(100).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Priority(100).
					PriorityBoost(200).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"priority boost set on the remote is replaced with the value of the local workload": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false, features.PriorityBoost: true},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Priority(100).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Priority(100).
					PriorityBoost(50).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Priority(100).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Priority(100).
					PriorityBoost(200).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"remote with a different priority boost is deleted when it is out of sync in another field": {
			featureGates: map[featuregate.Feature]bool{features.AllowAddingPodTemplateTolerations: false, features.PriorityBoost: true},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRetry,
						Message: `Admitting remote no longer exists, Previously: "Ready"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
		},
		"priority boost change and added tolerations both update the remote workload": {
			featureGates: map[featuregate.Feature]bool{
				features.PriorityBoost:                 true,
				features.WorkloadIdentifierAnnotations: false,
			},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Obj()).
					PriorityBoost(50).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					PriorityBoost(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					PriorityBoost(200).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"elastic scale-down updates remote workload in place and preserves worker preemption gates": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices:  true,
				features.WorkloadIdentifierAnnotations: false,
			},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Obj()).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"elastic scale-down does not preserve worker preemption gates when MultiKueueOrchestratedPreemption is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices:     true,
				features.MultiKueueOrchestratedPreemption: false,
				features.WorkloadIdentifierAnnotations:    false,
			},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Obj()).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"elastic scale-down deletes remote workload when ElasticJobsViaWorkloadSlices is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices: false,
			},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRetry,
						Message: `Admitting remote no longer exists, Previously: "Ready"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
		},
		"elastic scale-up deletes remote workload": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices: true,
			},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRetry,
						Message: `Admitting remote no longer exists, Previously: "Ready"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
		},
		"priority change updates remote workload and preserves worker preemption gates": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("high").
					Priority(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("low").
					Priority(100).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("high").
					Priority(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("high").
					Priority(200).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"priority change and added tolerations both update the remote workload": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadIdentifierAnnotations: false,
			},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("high").
					Priority(200).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("low").
					Priority(100).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("high").
					Priority(200).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("high").
					Priority(200).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"update error on priority change is returned": {
			reconcileFor:         "wl1",
			worker1OnUpdateError: errFake,
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("high").
					Priority(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("low").
					Priority(100).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantError: errFake,
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("high").
					Priority(200).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					WorkloadPriorityClassRef("low").
					Priority(100).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
		},
		"non-Forbidden update error on added tolerations is returned": {
			reconcileFor:         "wl1",
			worker1OnUpdateError: errFake,
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantError: errFake,
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
		},
		"admitting remote is kept when another worker's remote is out of sync": {
			// Regression: an out-of-sync remote on a non-admitting worker is deleted, but the
			// workload is still admitted on its admitting worker. It must converge onto that
			// admitting remote, not retry as if the reservation were lost.
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PodSets(*utiltestingapi.MakePodSet("different-name", 1).Obj()). // out of sync vs. the manager spec
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"missing ClusterName is set on a Ready admission check without emitting an event": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"worker-lost grace applies when the admitting worker is unreachable even if another worker's remote is out of sync": {
			// Regression: an out-of-sync deletion on a reachable, non-admitting worker must not
			// turn a transient reconnect of the admitting worker into an immediate eviction. The
			// real cause is worker-lost, so the grace applies and the workload stays admitted.
			featureGates:             map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor:             "wl1",
			worker1Reconnecting:      true,
			worker1DisconnectedSince: new(now),
			managersJobs:             []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:               "ac1",
						State:              kueue.CheckStateReady,
						LastTransitionTime: metav1.NewTime(now.Add(-defaultWorkerLostTimeout * 3 / 2)),
						Message:            `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PodSets(*utiltestingapi.MakePodSet("different-name", 1).Obj()). // out of sync vs. the manager spec
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantResult: &reconcile.Result{RequeueAfter: defaultWorkerLostTimeout},
		},
		"handle workload evicted on manager cluster": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					EvictedAt(now).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().Active(1).Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Active(0).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  "DeactivatedDueToEvictedOnManagerCluster",
						Message: "Evicted on manager: Evicted by test",
					}).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.DeepCopy(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					EvictedAt(now).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().Active(0).Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  "DeactivatedDueToEvictedOnManagerCluster",
						Message: "Evicted on manager: Evicted by test",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.DeepCopy(),
			},
		},
		"handle workload evicted on worker cluster": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().Active(1).Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Active(1).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  "DeactivatedDueToEvictedOnWorkerCluster",
						Message: "Evicted on worker: Evicted by test",
					}).
					EvictedAt(now).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.DeepCopy(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRetry,
						Message: `Workload evicted on worker cluster: "worker1", resetting for re-admission. Previously: "Ready"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().Active(1).Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  "ByTest",
						Message: "Evicted by test",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Active(1).
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.DeepCopy(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkloadBuilder.DeepCopy()),
					EventType: "Normal",
					Reason:    "MultiKueue",
					Message:   `Workload evicted on worker cluster: "worker1", resetting for re-admission. Previously: "Ready"`,
				},
			},
		},
		"remote wl finished OutOfSync: reset admission check to Retry instead of finishing the local workload": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().Active(1).Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonOutOfSync,
						Message: "The prebuilt workload is out of sync with its user job",
					}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRetry,
						Message: `Remote workload on worker cluster "worker1" is out of sync with its user job, resetting for re-dispatch, Previously: "Ready"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().Active(1).Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonOutOfSync,
						Message: "The prebuilt workload is out of sync with its user job",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkloadBuilder.DeepCopy()),
					EventType: "Warning",
					Reason:    "MultiKueue",
					Message:   `Remote workload on worker cluster "worker1" is out of sync with its user job, resetting for re-dispatch, Previously: "Ready"`,
				},
			},
		},
		"remote wl finished OutOfSync but admission check already Retry: intercept without finishing (idempotent re-reconcile)": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRetry,
						Message: `Remote workload on worker cluster "worker1" is out of sync with its user job, resetting for re-dispatch, Previously: "Ready"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().Active(1).Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonOutOfSync,
						Message: "The prebuilt workload is out of sync with its user job",
					}).
					Obj(),
			},
			// Local workload is unchanged: still Retry, not finished. The re-reconcile
			// must not fall through to workload.Finish.
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRetry,
						Message: `Remote workload on worker cluster "worker1" is out of sync with its user job, resetting for re-dispatch, Previously: "Ready"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().Active(1).Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonOutOfSync,
						Message: "The prebuilt workload is out of sync with its user job",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"remote wl is finished, but the remote controller object must be owned before SyncJob": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},

			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},

			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "other-origin").
					Condition(batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}).
					Obj(),
			},

			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "ByTest", Message: "by test"}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "ByTest", Message: "by test"}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "other-origin").
					Condition(batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}).
					Obj(),
			},
			wantError: jobframework.ErrRemoteObjectNotOwnedByMultiKueue,
		},

		"remote wl is finished, the local workload and Job are marked completed ": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},

			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},

			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}).
					Obj(),
			},

			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "ByTest", Message: "by test"}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "ByTest", Message: `by test`}).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().
					Condition(batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}).
					Obj(),
			},

			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "ByTest", Message: "by test"}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}).
					Obj(),
			},
		},
		"the local Job is marked finished, the remote objects are removed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStatePending,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "ByTest", Message: `by test`}).
					Obj(),
			},

			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().
					Condition(batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}).
					Obj(),
			},

			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}).
					Obj(),
			},

			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "ByTest", Message: "by test"}).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStatePending,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "ByTest", Message: `by test`}).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().
					Condition(batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}).
					Obj(),
			},
		},
		"orphaned wl is not rejected before it is finished": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(constants.JobUIDLabel, "uid1").
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(constants.JobUIDLabel, "uid1").
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"orphaned wl is rejected when the FinishOrphanedWorkloads feature is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadIdentifierAnnotations: false,
				features.FinishOrphanedWorkloads:       false,
			},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(constants.JobUIDLabel, "uid1").
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(constants.JobUIDLabel, "uid1").
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRejected,
						Message: `No multikueue adapter found, Previously: "Ready"`,
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"finished orphaned wl, the remote objects are removed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(constants.JobUIDLabel, "uid1").
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonOwnerNotFound,
						Message: "The workload's owner no longer exists",
					}).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantResult: &reconcile.Result{},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(constants.JobUIDLabel, "uid1").
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonOwnerNotFound,
						Message: "The workload's owner no longer exists",
					}).
					Obj(),
			},
		},
		"finished wl whose job is deleted, the remote objects are removed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonOwnerNotFound,
						Message: "The workload's owner no longer exists",
					}).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantResult: &reconcile.Result{},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonOwnerNotFound,
						Message: "The workload's owner no longer exists",
					}).
					Obj(),
			},
		},
		"deleted orphaned wl, the remote objects are removed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersDeletedWorkloads: []*kueue.Workload{
				baseWorkloadBuilder.Clone().
					Label(constants.JobUIDLabel, "uid1").
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantResult: &reconcile.Result{},
		},
		"finished wl whose owner kind has no adapter, the remote workload is removed and the admission check is not rejected": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "uid1").
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "ByTest", Message: "by test"}).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "uid2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantResult: &reconcile.Result{},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "uid1").
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "ByTest", Message: "by test"}).
					Obj(),
			},
		},
		"the local workload admission check stays Ready if the reservation was lost less than WorkerLostTimeout ago": {
			featureGates:             map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor:             "wl1",
			worker1Reconnecting:      true,
			worker1DisconnectedSince: new(now.Add(-defaultWorkerLostTimeout / 2)),
			managersJobs:             []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
		},
		"the local workload's admission check is set to Retry if the reservation was lost more than WorkerLostTimeout ago": {
			featureGates:             map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor:             "wl1",
			worker1Reconnecting:      true,
			worker1DisconnectedSince: new(now.Add(-defaultWorkerLostTimeout * 3 / 2)),
			managersJobs:             []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRetry,
						Message: `Admitting remote lost, Previously: "Ready"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
		},
		"the local workload is NOT evicted when the admitting cluster is only reconnecting, even if the admission check transition time is old": {
			// Regression test: a transient watch reconnect makes the admitting remote briefly
			// invisible. The workload must not be evicted; the grace is measured from when the
			// cluster connection dropped (worker1DisconnectedSince), not from the (old)
			// admission-check transition time.
			//
			// This also covers a manager restart during the outage: disconnectedSince is only
			// tracked in memory, so on restart the remote client is recreated already disconnected
			// with disconnectedSince set to ~now (its creation time; modeled here by
			// worker1DisconnectedSince=now). The grace therefore restarts from the restart instead
			// of evicting immediately, and it always runs to completion rather than requeuing
			// forever (worst case, when the restart lands just as the first grace is about to
			// fire, a genuinely lost worker waits up to 2x workerLostTimeout plus the manager
			// restart time) - the safe direction, with no mass eviction.
			featureGates:             map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor:             "wl1",
			worker1Reconnecting:      true,
			worker1DisconnectedSince: new(now),
			managersJobs:             []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:               "ac1",
						State:              kueue.CheckStateReady,
						LastTransitionTime: metav1.NewTime(now.Add(-defaultWorkerLostTimeout * 3 / 2)),
						Message:            `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantResult: &reconcile.Result{RequeueAfter: defaultWorkerLostTimeout},
		},
		"the local workload IS retried when the reservation stays lost past the WorkerLostTimeout": {
			// A genuinely lost worker (reservation missing longer than the grace) must be
			// retried: evict and requeue so the workload can be re-dispatched.
			featureGates:             map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor:             "wl1",
			worker1Reconnecting:      true,
			worker1DisconnectedSince: new(now.Add(-defaultWorkerLostTimeout * 3 / 2)),
			managersJobs:             []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRetry,
						Message: `Admitting remote lost, Previously: "Ready"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
		},
		"the local workload is retried immediately when the admitting cluster is reachable but its remote workload is gone": {
			// Case B: the admitting worker is connected (not reconnecting) yet its remote
			// Workload is absent — a genuine loss with nothing to wait for. Retry immediately,
			// without consuming the worker-lost grace, even though the loss was only just
			// observed (the fresh worker-lost annotation would still be within grace).
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRetry,
						Message: `Admitting remote no longer exists, Previously: "Ready"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
		},
		"a pending local workload is not dispatched to a cluster removed from the config": {
			featureGates:             map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor:             "wl1",
			worker1RemovedFromConfig: true,
			useSecondWorker:          true,
			managersJobs:             []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker2").
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					Obj(),
			},
		},
		"the local workload keeps running on its admitting cluster after the cluster is removed from the config": {
			featureGates:             map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor:             "wl1",
			worker1RemovedFromConfig: true,
			useSecondWorker:          true,
			managersJobs:             []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantResult: &reconcile.Result{RequeueAfter: defaultWorkerLostTimeout, Priority: new(handler.LowPriority)},
		},
		"the remote objects on an admitting cluster removed from the config are deleted when the local workload finishes": {
			featureGates:             map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor:             "wl1",
			worker1RemovedFromConfig: true,
			useSecondWorker:          true,
			managersJobs:             []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "ByTest", Message: "by test"}).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "ByTest", Message: "by test"}).
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Condition(batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "ByTest", Message: "by test"}).
					Obj(),
			},
		},
		"the local workload admission check stays Ready while its admitting cluster removed from the config is reconnecting": {
			featureGates:             map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor:             "wl1",
			worker1RemovedFromConfig: true,
			worker1Reconnecting:      true,
			worker1DisconnectedSince: new(now.Add(-defaultWorkerLostTimeout / 2)),
			useSecondWorker:          true,
			managersJobs:             []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantResult: &reconcile.Result{RequeueAfter: defaultWorkerLostTimeout / 2},
		},
		"the local workload admission check stays Ready when its admitting cluster removed from the config is not yet in the clusters reconciler": {
			featureGates:                   map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor:                   "wl1",
			worker1RemovedFromConfig:       true,
			worker1NotInClustersReconciler: true,
			useSecondWorker:                true,
			managersJobs:                   []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ClusterName("worker1").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantResult: &reconcile.Result{RequeueAfter: defaultWorkerLostTimeout},
		},
		"the local workload is retried immediately when its admitting cluster has no MultiKueueCluster": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker3"`,
					}).
					ClusterName("worker3").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRetry,
						Message: `Admitting remote no longer exists, Previously: "Ready"`,
					}).
					ClusterName("worker3").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
		},
		"the local workload is retried when the admission check is Ready but no admitting cluster is recorded": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRetry,
						Message: `Admission check is Ready but no admitting cluster is recorded; this is unexpected, please report it, Previously: "Ready"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
		},
		"worker reconnects after the local workload is requeued, remote objects are deleted": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			reconcileFor: "wl1",
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStatePending,
						Message: `Requeued`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					Obj(),
			},

			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStatePending,
						Message: `Requeued`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					Obj(),
			},

			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"elastic job finished local workload via replacement is ignored without reading the remote workloads": {
			reconcileFor: "wl1",

			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadFinished,
						Status: metav1.ConditionTrue,
						Reason: kueue.WorkloadSliceReplaced,
					}).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					QuotaReservedTime(now.Add(-time.Hour)). // one hour ago
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			useSecondWorker: true,
			// Reading the remote workloads would fail the reconcile.
			worker2OnGetError: errFake,

			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Condition(metav1.Condition{
						Type:   kueue.WorkloadFinished,
						Status: metav1.ConditionTrue,
						Reason: kueue.WorkloadSliceReplaced,
					}).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"deleted elastic job local workload finished via replacement deletes the remote objects": {
			reconcileFor: "wl1",
			managersDeletedWorkloads: []*kueue.Workload{
				baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadFinished,
						Status: metav1.ConditionTrue,
						Reason: kueue.WorkloadSliceReplaced,
					}).
					ClusterName("worker1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},

			wantResult:            &reconcile.Result{},
			wantManagersWorkloads: []kueue.Workload{},
			wantManagersJobs:      []batchv1.Job{},
			wantWorker1Workloads:  []kueue.Workload{},
			wantWorker1Jobs:       []batchv1.Job{},
		},
		"elastic job local workload without quota reservation": {
			reconcileFor: "wl1",

			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					QuotaReservedTime(now.Add(-time.Hour)). // one hour ago
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			useSecondWorker: true,

			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
		},
		"elastic job local scaled-up workload slice without quota reservation": {
			reconcileFor: "wl1",

			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "old-slice").
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					QuotaReservedTime(now.Add(-time.Hour)). // one hour ago
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			useSecondWorker: true,

			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "old-slice").
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"elastic job local workload out-of-sync other than scaled-down": {
			reconcileFor: "wl1",

			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					PodSets(*utiltestingapi.MakePodSet("different-name", 1).Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateReady,
						Message: `The workload was admitted on "worker1"`,
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					QuotaReservedTime(now.Add(-time.Hour)). // one hour ago
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			useSecondWorker: true,

			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					PodSets(*utiltestingapi.MakePodSet("different-name", 1).Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "ac1",
						State:   kueue.CheckStateRetry,
						Message: `Admitting remote no longer exists, Previously: "Ready"`,
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName("worker1").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
		},
		"creating remote workloads with preemption gates": {
			reconcileFor: "wl1",

			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},

			useSecondWorker: true,

			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(dispatchAttemptAnnotation, firstAttempt).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					Obj(),
			},
		},
		"opening preemption gate for first workload requiring preemption": {
			reconcileFor: "wl1",

			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},

			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionClosed,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadBlockedOnPreemptionGates,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.PreemptionGated,
						Message:            "Preemption gate closed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionClosed,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadBlockedOnPreemptionGates,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.PreemptionGated,
						Message:            "Preemption gate closed",
						LastTransitionTime: metav1.NewTime(earlier),
					}).
					Obj(),
			},

			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionClosed,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadBlockedOnPreemptionGates,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.PreemptionGated,
						Message:            "Preemption gate closed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(
						kueue.PreemptionGateState{
							Name:               constants.MultiKueuePreemptionGate,
							Position:           kueue.PreemptionGatePositionOpen,
							LastTransitionTime: metav1.NewTime(now),
						},
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadBlockedOnPreemptionGates,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.PreemptionGated,
						Message:            "Preemption gate closed",
						LastTransitionTime: metav1.NewTime(earlier),
					}).
					Obj(),
			},
		},
		"opening preemption gate for the second workload requiring preemption if timeout elapsed": {
			reconcileFor: "wl1",

			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},

			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionOpen,
						LastTransitionTime: metav1.NewTime(muchEarlier),
					}).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionClosed,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadBlockedOnPreemptionGates,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.PreemptionGated,
						Message:            "Preemption gate closed",
						LastTransitionTime: metav1.NewTime(earlier),
					}).
					Obj(),
			},

			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionOpen,
						LastTransitionTime: metav1.NewTime(muchEarlier),
					}).
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionOpen,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadBlockedOnPreemptionGates,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.PreemptionGated,
						Message:            "Preemption gate closed",
						LastTransitionTime: metav1.NewTime(earlier),
					}).
					Obj(),
			},
		},
		"not opening preemption gate for the second workload if timeout did not elapse": {
			reconcileFor: "wl1",

			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},

			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionOpen,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionClosed,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadBlockedOnPreemptionGates,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.PreemptionGated,
						Message:            "Preemption gate closed",
						LastTransitionTime: metav1.NewTime(earlier),
					}).
					Obj(),
			},

			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionOpen,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionClosed,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadBlockedOnPreemptionGates,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.PreemptionGated,
						Message:            "Preemption gate closed",
						LastTransitionTime: metav1.NewTime(earlier),
					}).
					Obj(),
			},
		},
		"not opening preemption gate for the second workload if timeout elapsed but it does not require preemption": {
			reconcileFor: "wl1",

			managersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},

			worker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionOpen,
						LastTransitionTime: metav1.NewTime(muchEarlier),
					}).
					Obj(),
			},
			useSecondWorker: true,
			worker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionClosed,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},

			wantManagersWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1", "worker2").
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorker1Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionOpen,
						LastTransitionTime: metav1.NewTime(muchEarlier),
					}).
					Obj(),
			},
			wantWorker2Workloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
					PreemptionGateStates(kueue.PreemptionGateState{
						Name:               constants.MultiKueuePreemptionGate,
						Position:           kueue.PreemptionGatePositionClosed,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
		},
		"admitted remote is kept when manager WaitForPodsReady differs from nil on remote": {
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseAdmittedManagerWorkloadBuilder.Clone().
					WaitForPodsReady(&kueue.WaitForPodsReady{
						TimeoutSeconds:         new(int64(3600)),
						RecoveryTimeoutSeconds: new(int64(3600)),
					}).
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseAdmittedWorkerWorkloadBuilder.Clone().Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseAdmittedManagerWorkloadBuilder.Clone().
					WaitForPodsReady(&kueue.WaitForPodsReady{
						TimeoutSeconds:         new(int64(3600)),
						RecoveryTimeoutSeconds: new(int64(3600)),
					}).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseAdmittedWorkerWorkloadBuilder.Clone().Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
		"admitted remote is kept when WaitForPodsReady differs between manager and remote": {
			reconcileFor: "wl1",
			managersWorkloads: []kueue.Workload{
				*baseAdmittedManagerWorkloadBuilder.Clone().
					WaitForPodsReady(&kueue.WaitForPodsReady{
						TimeoutSeconds:         new(int64(3600)),
						RecoveryTimeoutSeconds: new(int64(3600)),
					}).
					Obj(),
			},
			managersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			worker1Workloads: []kueue.Workload{
				*baseAdmittedWorkerWorkloadBuilder.Clone().
					WaitForPodsReady(&kueue.WaitForPodsReady{
						TimeoutSeconds:         new(int64(1800)),
						RecoveryTimeoutSeconds: new(int64(1800)),
					}).
					Obj(),
			},
			worker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantManagersWorkloads: []kueue.Workload{
				*baseAdmittedManagerWorkloadBuilder.Clone().
					WaitForPodsReady(&kueue.WaitForPodsReady{
						TimeoutSeconds:         new(int64(3600)),
						RecoveryTimeoutSeconds: new(int64(3600)),
					}).
					Obj(),
			},
			wantManagersJobs: []batchv1.Job{*baseJobManagedByKueueBuilder.DeepCopy()},
			wantWorker1Workloads: []kueue.Workload{
				*baseAdmittedWorkerWorkloadBuilder.Clone().
					WaitForPodsReady(&kueue.WaitForPodsReady{
						TimeoutSeconds:         new(int64(1800)),
						RecoveryTimeoutSeconds: new(int64(1800)),
					}).
					Obj(),
			},
			wantWorker1Jobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
		},
	}

	for name, tc := range cases {
		for _, useMergePatch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s when the WorkloadRequestUseMergePatch feature is %t", name, useMergePatch), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, useMergePatch)
				features.SetFeatureGatesDuringTest(t, tc.featureGates)

				ctx, _ := utiltesting.ContextWithLog(t)
				managerBuilder := getClientBuilder(ctx)
				managerBuilder = managerBuilder.WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				})

				var workerClusters []string
				if !tc.worker1RemovedFromConfig {
					workerClusters = append(workerClusters, "worker1")
				}
				if tc.useSecondWorker {
					workerClusters = append(workerClusters, "worker2")
				}
				managerBuilder = managerBuilder.WithLists(&kueue.WorkloadList{Items: tc.managersWorkloads}, &batchv1.JobList{Items: tc.managersJobs})
				managerBuilder = managerBuilder.WithStatusSubresource(utilslices.Map(tc.managersWorkloads, func(w *kueue.Workload) client.Object { return w })...)
				managerBuilder = managerBuilder.WithStatusSubresource(utilslices.Map(tc.managersJobs, func(w *batchv1.Job) client.Object { return w })...)
				managerBuilder = managerBuilder.WithObjects(
					utiltestingapi.MakeMultiKueueConfig("config1").Clusters(workerClusters...).Obj(),
					utiltestingapi.MakeAdmissionCheck("ac1").ControllerName(kueue.MultiKueueControllerName).
						Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
						Obj(),
					utiltestingapi.MakeMultiKueueCluster("worker1").Obj(),
				)
				if tc.useSecondWorker {
					managerBuilder = managerBuilder.WithObjects(utiltestingapi.MakeMultiKueueCluster("worker2").Obj())
				}

				managerClient := managerBuilder.Build()
				adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
				recorder := &utiltesting.EventRecorder{}
				cRec := newClustersReconciler(managerClient, TestNamespace, withAdapters(adapters), withEventRecorder(recorder))

				worker1Client := NewNeverCachingClient(getClientBuilder(ctx).
					WithLists(&kueue.WorkloadList{Items: tc.worker1Workloads}, &batchv1.JobList{Items: tc.worker1Jobs}).
					WithStatusSubresource(&kueue.Workload{}).
					WithInterceptorFuncs(interceptor.Funcs{
						Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
							if tc.worker1OnUpdateError != nil {
								return tc.worker1OnUpdateError
							}
							if wl, isWl := obj.(*kueue.Workload); isWl && tc.worker1DropsPriorityBoost {
								wl.Spec.PriorityBoost = nil
							}
							return c.Update(ctx, obj, opts...)
						},
						SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
					}).
					Build())

				w1remoteClient := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, "", adapters)
				w1remoteClient.client = worker1Client
				w1remoteClient.connState.connected = !tc.worker1Reconnecting
				w1remoteClient.connState.disconnectedSince = tc.worker1DisconnectedSince
				if !tc.worker1NotInClustersReconciler {
					cRec.remoteClients["worker1"] = w1remoteClient
				}

				var worker2Client SelectivelyCachingClient
				if tc.useSecondWorker {
					worker2Builder := getClientBuilder(ctx)
					worker2Builder = worker2Builder.WithLists(&kueue.WorkloadList{Items: tc.worker2Workloads}, &batchv1.JobList{Items: tc.worker2Jobs})
					worker2Builder = worker2Builder.WithStatusSubresource(&kueue.Workload{})
					worker2Builder = worker2Builder.WithInterceptorFuncs(interceptor.Funcs{
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if tc.worker2OnGetError != nil {
								return tc.worker2OnGetError
							}
							return c.Get(ctx, key, obj, opts...)
						},
						Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
							if tc.worker2OnCreateError != nil {
								return tc.worker2OnCreateError
							}
							return c.Create(ctx, obj, opts...)
						},
						Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
							if tc.worker2OnDeleteError != nil {
								return tc.worker2OnDeleteError
							}
							return c.Delete(ctx, obj, opts...)
						},
					})
					worker2Client = NewNeverCachingClient(worker2Builder.Build())
					w2remoteClient := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, "", adapters)
					w2remoteClient.client = worker2Client
					w2remoteClient.connState.connected = !tc.worker2Reconnecting
					w2remoteClient.connState.disconnectedSince = tc.worker2DisconnectedSince
					cRec.remoteClients["worker2"] = w2remoteClient
				}

				helper, _ := admissioncheck.NewMultiKueueStoreHelper(managerClient)
				mkDispatcherName := ptr.Deref(tc.dispatcherName, config.MultiKueueDispatcherModeAllAtOnce)
				reconciler := newWlReconciler(managerClient, helper, cRec, defaultOrigin, recorder, defaultWorkerLostTimeout, time.Second, adapters, mkDispatcherName, nil, WithClock(t, fakeClock))

				for _, val := range tc.managersDeletedWorkloads {
					reconciler.Delete(event.DeleteEvent{
						Object: val,
					})
				}

				gotResult, gotErr := reconciler.Reconcile(ctx, reconcile.Request{Name: tc.reconcileFor, Namespace: TestNamespace})
				if diff := cmp.Diff(tc.wantError, gotErr, cmpopts.EquateErrors()); diff != "" {
					t.Errorf("unexpected error (-want/+got):\n%s", diff)
				}
				if tc.wantResult != nil {
					if diff := cmp.Diff(*tc.wantResult, gotResult); diff != "" {
						t.Errorf("unexpected result (-want/+got):\n%s", diff)
					}
				}

				if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents); diff != "" {
					t.Errorf("unexpected events (-want/+got):\n%s", diff)
				}

				// The fake client with patch.Apply cannot reset the Admission field (patch.Merge can).
				// However, other important Status fields (e.g. Conditions) still reflect the change,
				// so we deliberately ignore the Admission field here.
				if features.Enabled(features.WorkloadRequestUseMergePatch) {
					objCheckOpts = append(objCheckOpts, cmpopts.IgnoreFields(kueue.WorkloadStatus{}, "Admission", "ClusterName"))
				}

				gotManagersWorkloads := &kueue.WorkloadList{}
				if err := managerClient.List(ctx, gotManagersWorkloads); err != nil {
					t.Errorf("unexpected list manager's workloads error: %s", err)
				} else {
					// ensure deterministic comparison
					for i := range gotManagersWorkloads.Items {
						slices.Sort(gotManagersWorkloads.Items[i].Status.NominatedClusterNames)
					}
					for i := range tc.wantManagersWorkloads {
						slices.Sort(tc.wantManagersWorkloads[i].Status.NominatedClusterNames)
					}
					if diff := cmp.Diff(tc.wantManagersWorkloads, gotManagersWorkloads.Items, objCheckOpts...); diff != "" {
						t.Errorf("unexpected manager's workloads (-want/+got):\n%s", diff)
					}
				}

				gotWorker1Workloads := &kueue.WorkloadList{}
				if err := worker1Client.List(ctx, gotWorker1Workloads); err != nil {
					t.Errorf("unexpected list worker's workloads error: %s", err)
				} else {
					if diff := cmp.Diff(tc.wantWorker1Workloads, gotWorker1Workloads.Items, objCheckOpts...); diff != "" {
						t.Errorf("unexpected worker's workloads (-want/+got):\n%s", diff)
					}
				}

				gotManagersJobs := &batchv1.JobList{}
				if err := managerClient.List(ctx, gotManagersJobs); err != nil {
					t.Errorf("unexpected list manager's jobs error %s", err)
				} else {
					if diff := cmp.Diff(tc.wantManagersJobs, gotManagersJobs.Items, objCheckOpts...); diff != "" {
						t.Errorf("unexpected manager's jobs (-want/+got):\n%s", diff)
					}
				}

				gotWorker1Jobs := &batchv1.JobList{}
				if err := worker1Client.List(ctx, gotWorker1Jobs); err != nil {
					t.Error("unexpected list worker's jobs error")
				} else {
					if diff := cmp.Diff(tc.wantWorker1Jobs, gotWorker1Jobs.Items, objCheckOpts...); diff != "" {
						t.Errorf("unexpected worker's jobs (-want/+got):\n%s", diff)
					}
				}

				if tc.useSecondWorker {
					gotWorker2Workloads := &kueue.WorkloadList{}
					if err := worker2Client.List(ctx, gotWorker2Workloads); err != nil {
						t.Errorf("unexpected list worker2 workloads error: %s", err)
					} else {
						if diff := cmp.Diff(tc.wantWorker2Workloads, gotWorker2Workloads.Items, objCheckOpts...); diff != "" {
							t.Errorf("unexpected worker2 workloads (-want/+got):\n%s", diff)
						}
					}

					gotWorker2Jobs := &batchv1.JobList{}
					if err := worker2Client.List(ctx, gotWorker2Jobs); err != nil {
						t.Errorf("unexpected list worker2 jobs error: %s", err)
					} else {
						if diff := cmp.Diff(tc.wantWorker2Jobs, gotWorker2Jobs.Items, objCheckOpts...); diff != "" {
							t.Errorf("unexpected worker2 jobs (-want/+got):\n%s", diff)
						}
					}
				}

				if l := reconciler.deletedWlCache.Len(); l > 0 {
					t.Errorf("unexpected deletedWlCache len %d expecting 0", l)
				}
			})
		}
	}
}

func TestOrphanedRemoteWorkloadCleanedAfterReconnect(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)

	features.SetFeatureGateDuringTest(t, features.WorkloadIdentifierAnnotations, false)

	ctx, _ := utiltesting.ContextWithLog(t)

	baseWorkloadBuilder := utiltestingapi.MakeWorkload("wl1", TestNamespace)
	baseJobBuilder := testingjob.MakeJob("job1", TestNamespace).Suspend(false).ManagedBy(kueue.MultiKueueControllerName)

	managerWl := *baseWorkloadBuilder.Clone().
		AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
		ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
		Obj()
	remoteWl := *baseWorkloadBuilder.Clone().
		Label(kueue.MultiKueueOriginLabel, defaultOrigin).
		Obj()

	managerBuilder := getClientBuilder(ctx).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
		}).
		WithLists(&kueue.WorkloadList{Items: []kueue.Workload{managerWl}}, &batchv1.JobList{Items: []batchv1.Job{*baseJobBuilder.DeepCopy()}}).
		WithStatusSubresource(&managerWl).
		WithObjects(
			utiltestingapi.MakeMultiKueueConfig("config1").Clusters("worker1", "worker2").Obj(),
			utiltestingapi.MakeAdmissionCheck("ac1").ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
		)
	managerClient := managerBuilder.Build()

	adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
	cRec := newClustersReconciler(managerClient, TestNamespace, withAdapters(adapters))

	w1remoteClient := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, "", adapters)
	w1remoteClient.client = NewNeverCachingClient(getClientBuilder(ctx).
		WithStatusSubresource(&kueue.Workload{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
		}).
		Build())
	w1remoteClient.connState.markConnected()
	cRec.remoteClients["worker1"] = w1remoteClient

	worker2Client := NewNeverCachingClient(getClientBuilder(ctx).
		WithLists(&kueue.WorkloadList{Items: []kueue.Workload{remoteWl}}).
		WithStatusSubresource(&kueue.Workload{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
		}).
		Build())
	w2remoteClient := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, "", adapters)
	w2remoteClient.client = worker2Client
	cRec.remoteClients["worker2"] = w2remoteClient

	helper, _ := admissioncheck.NewMultiKueueStoreHelper(managerClient)
	recorder := &utiltesting.EventRecorder{}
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

	// Step 1: worker2 is reconnecting — reconcile should requeue and NOT delete worker2's workload.
	result, err := reconciler.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error on first reconcile: %v", err)
	}
	if result.RequeueAfter != defaultWorkerLostTimeout {
		t.Fatalf("expected RequeueAfter=%v, got %v", defaultWorkerLostTimeout, result.RequeueAfter)
	}

	wl2 := &kueue.Workload{}
	if err := worker2Client.Get(ctx, req.NamespacedName, wl2); err != nil {
		t.Fatalf("worker2 workload should still exist after first reconcile, got error: %v", err)
	}

	// Step 2: worker2 finishes reconnecting — reconcile should clean up the orphaned workload.
	w2remoteClient.connState.markConnected()

	result, err = reconciler.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error on second reconcile: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Fatalf("expected no RequeueAfter on second reconcile, got %v", result.RequeueAfter)
	}

	err = worker2Client.Get(ctx, req.NamespacedName, wl2)
	if client.IgnoreNotFound(err) != nil {
		t.Fatalf("unexpected error checking worker2 workload: %v", err)
	}
	if err == nil {
		t.Fatal("worker2 workload should have been deleted after second reconcile")
	}
}

type localStatusResettingAdapter struct {
	jobframework.MultiKueueAdapter
	resetKeys []types.NamespacedName
	resetErr  error
}

var _ jobframework.MultiKueueLocalStatusResetter = (*localStatusResettingAdapter)(nil)

func (a *localStatusResettingAdapter) ResetLocalStatus(_ context.Context, _ client.Client, key types.NamespacedName) error {
	a.resetKeys = append(a.resetKeys, key)
	return a.resetErr
}

func TestWlReconcileResetsLocalStatus(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)
	resetErr := errors.New("reset error")

	baseWorkloadBuilder := utiltestingapi.MakeWorkload("wl1", TestNamespace).
		AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
		ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1")
	baseJob := testingjob.MakeJob("job1", TestNamespace).Suspend(false).ManagedBy(kueue.MultiKueueControllerName).Obj()
	admission := utiltestingapi.MakeAdmission("q1").Obj()
	admittedRemoteWorkload := *utiltestingapi.MakeWorkload("wl1", TestNamespace).
		ReserveQuotaAt(admission, now).
		Label(kueue.MultiKueueOriginLabel, defaultOrigin).
		Condition(metav1.Condition{
			Type:   kueue.WorkloadAdmitted,
			Status: metav1.ConditionTrue,
			Reason: "Admitted",
		}).
		Obj()
	preemptionGatedRemoteWorkload := *utiltestingapi.MakeWorkload("wl1", TestNamespace).
		Label(kueue.MultiKueueOriginLabel, defaultOrigin).
		PreemptionGates(kueue.PreemptionGate{Name: constants.MultiKueuePreemptionGate}).
		PreemptionGateStates(kueue.PreemptionGateState{
			Name:               constants.MultiKueuePreemptionGate,
			Position:           kueue.PreemptionGatePositionClosed,
			LastTransitionTime: metav1.NewTime(now),
		}).
		Condition(metav1.Condition{
			Type:               kueue.WorkloadBlockedOnPreemptionGates,
			Status:             metav1.ConditionTrue,
			Reason:             kueue.PreemptionGated,
			Message:            "Preemption gate closed",
			LastTransitionTime: metav1.NewTime(now),
		}).
		Obj()

	cases := map[string]struct {
		featureGates     map[featuregate.Feature]bool
		managersWorkload kueue.Workload
		worker1Workloads []kueue.Workload
		resetErr         error
		// worker1OnStatusUpdateError fails the status updates on worker1.
		worker1OnStatusUpdateError error
		worker1Disconnected        bool

		wantResetKeys    []types.NamespacedName
		wantRequeueAfter time.Duration
		wantError        error
		// wantErrors lists errors that the returned error must all match.
		wantErrors          []error
		wantWorker1Workload bool
	}{
		"wl without reservation resets the local status": {
			managersWorkload: *baseWorkloadBuilder.Clone().Obj(),
			wantResetKeys:    []types.NamespacedName{{Name: "job1", Namespace: TestNamespace}},
		},
		"finished wl does not reset the local status": {
			managersWorkload: *baseWorkloadBuilder.Clone().Finished().Obj(),
		},
		"reset error for wl without reservation is returned": {
			managersWorkload: *baseWorkloadBuilder.Clone().Obj(),
			resetErr:         resetErr,
			wantResetKeys:    []types.NamespacedName{{Name: "job1", Namespace: TestNamespace}},
			wantError:        resetErr,
		},
		"wl with reservation not admitted by any remote resets the local status": {
			managersWorkload:    *baseWorkloadBuilder.Clone().ReserveQuotaAt(admission, now).Obj(),
			wantResetKeys:       []types.NamespacedName{{Name: "job1", Namespace: TestNamespace}},
			wantWorker1Workload: true,
		},
		"wl with reservation and a remote that is not admitted resets the local status": {
			managersWorkload: *baseWorkloadBuilder.Clone().ReserveQuotaAt(admission, now).Obj(),
			worker1Workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					ReserveQuotaAt(admission, now).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Obj(),
			},
			wantResetKeys:       []types.NamespacedName{{Name: "job1", Namespace: TestNamespace}},
			wantWorker1Workload: true,
		},
		"wl with reservation admitted by a remote does not reset the local status": {
			managersWorkload:    *baseWorkloadBuilder.Clone().ReserveQuotaAt(admission, now).Obj(),
			worker1Workloads:    []kueue.Workload{*admittedRemoteWorkload.DeepCopy()},
			wantRequeueAfter:    defaultWorkerLostTimeout,
			wantWorker1Workload: true,
		},
		"wl with a Ready admission check and no visible admitted remote does not reset the local status": {
			managersWorkload: *utiltestingapi.MakeWorkload("wl1", TestNamespace).
				AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStateReady}).
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
				ReserveQuotaAt(admission, now).
				ClusterName("worker1").
				Obj(),
		},
		"evicted wl with reservation resets the local status when every worker is available": {
			managersWorkload: *baseWorkloadBuilder.Clone().ReserveQuotaAt(admission, now).
				Condition(metav1.Condition{Type: kueue.WorkloadEvicted, Status: metav1.ConditionTrue, Reason: kueue.WorkloadEvictedByPreemption}).
				Obj(),
			wantResetKeys: []types.NamespacedName{{Name: "job1", Namespace: TestNamespace}},
		},
		"evicted wl with reservation does not reset the local status while a worker is unavailable": {
			managersWorkload: *baseWorkloadBuilder.Clone().ReserveQuotaAt(admission, now).
				Condition(metav1.Condition{Type: kueue.WorkloadEvicted, Status: metav1.ConditionTrue, Reason: kueue.WorkloadEvictedByPreemption}).
				Obj(),
			worker1Disconnected: true,
			wantRequeueAfter:    defaultWorkerLostTimeout,
		},
		"wl with reservation that is not evicted yet does not reset the local status while a worker is unavailable": {
			managersWorkload:    *baseWorkloadBuilder.Clone().ReserveQuotaAt(admission, now).ClusterName("worker1").Obj(),
			worker1Disconnected: true,
		},
		"wl without reservation resets the local status while a worker is unavailable": {
			managersWorkload:    *baseWorkloadBuilder.Clone().Obj(),
			worker1Disconnected: true,
			wantResetKeys:       []types.NamespacedName{{Name: "job1", Namespace: TestNamespace}},
			wantRequeueAfter:    defaultWorkerLostTimeout,
		},
		"elastic wl with reservation on the cluster of the slice it replaces does not reset the local status": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: true},
			managersWorkload: *baseWorkloadBuilder.Clone().
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ReserveQuotaAt(admission, now).
				ClusterName("worker1").
				Obj(),
			wantWorker1Workload: true,
		},
		"evicted elastic wl with reservation does not reset the local status": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: true},
			managersWorkload: *baseWorkloadBuilder.Clone().
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ReserveQuotaAt(admission, now).
				Condition(metav1.Condition{Type: kueue.WorkloadEvicted, Status: metav1.ConditionTrue, Reason: kueue.WorkloadDeactivated}).
				Obj(),
		},
		"evicted elastic wl with reservation is not deferred while a worker is unavailable": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: true},
			managersWorkload: *baseWorkloadBuilder.Clone().
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ReserveQuotaAt(admission, now).
				Condition(metav1.Condition{Type: kueue.WorkloadEvicted, Status: metav1.ConditionTrue, Reason: kueue.WorkloadDeactivated}).
				Obj(),
			worker1Disconnected: true,
		},
		"elastic wl without reservation does not reset the local status": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: true},
			managersWorkload: *baseWorkloadBuilder.Clone().
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
		},
		"reset error for wl with reservation does not block the nomination and is returned": {
			managersWorkload:    *baseWorkloadBuilder.Clone().ReserveQuotaAt(admission, now).Obj(),
			resetErr:            resetErr,
			wantResetKeys:       []types.NamespacedName{{Name: "job1", Namespace: TestNamespace}},
			wantError:           resetErr,
			wantWorker1Workload: true,
		},
		"reset error for wl with reservation is returned when the nomination is skipped": {
			managersWorkload: *baseWorkloadBuilder.Clone().ReserveQuotaAt(admission, now).ClusterName("worker1").Obj(),
			resetErr:         resetErr,
			wantResetKeys:    []types.NamespacedName{{Name: "job1", Namespace: TestNamespace}},
			wantError:        resetErr,
		},
		"reset error for wl with reservation is returned with the error of opening the preemption gate of a remote": {
			managersWorkload:           *baseWorkloadBuilder.Clone().ReserveQuotaAt(admission, now).Obj(),
			worker1Workloads:           []kueue.Workload{*preemptionGatedRemoteWorkload.DeepCopy()},
			worker1OnStatusUpdateError: errFake,
			resetErr:                   resetErr,
			wantResetKeys:              []types.NamespacedName{{Name: "job1", Namespace: TestNamespace}},
			wantErrors:                 []error{resetErr, errFake},
			wantWorker1Workload:        true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.WorkloadIdentifierAnnotations, false)
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)

			managerClient := getClientBuilder(ctx).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				}).
				WithLists(&kueue.WorkloadList{Items: []kueue.Workload{tc.managersWorkload}}, &batchv1.JobList{Items: []batchv1.Job{*baseJob.DeepCopy()}}).
				WithStatusSubresource(&tc.managersWorkload).
				WithObjects(
					utiltestingapi.MakeMultiKueueConfig("config1").Clusters("worker1").Obj(),
					utiltestingapi.MakeAdmissionCheck("ac1").ControllerName(kueue.MultiKueueControllerName).
						Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
						Obj(),
				).
				Build()

			jobAdapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
			adapter := &localStatusResettingAdapter{resetErr: tc.resetErr}
			adapters := make(map[string]jobframework.MultiKueueAdapter, len(jobAdapters))
			for key, jobAdapter := range jobAdapters {
				adapter.MultiKueueAdapter = jobAdapter
				adapters[key] = adapter
			}
			cRec := newClustersReconciler(managerClient, TestNamespace, withAdapters(adapters))

			w1remoteClient := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, "", adapters)
			w1remoteClient.client = NewNeverCachingClient(getClientBuilder(ctx).
				WithLists(&kueue.WorkloadList{Items: tc.worker1Workloads}).
				WithStatusSubresource(&kueue.Workload{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						if tc.worker1OnStatusUpdateError != nil {
							return tc.worker1OnStatusUpdateError
						}
						return c.SubResource(subResourceName).Update(ctx, obj, opts...)
					},
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				}).
				Build())
			if !tc.worker1Disconnected {
				w1remoteClient.connState.markConnected()
			}
			cRec.remoteClients["worker1"] = w1remoteClient

			helper, _ := admissioncheck.NewMultiKueueStoreHelper(managerClient)
			reconciler := newWlReconciler(
				managerClient,
				helper,
				cRec,
				defaultOrigin,
				&utiltesting.EventRecorder{},
				defaultWorkerLostTimeout,
				time.Second,
				adapters,
				config.MultiKueueDispatcherModeAllAtOnce,
				nil,
				WithClock(t, fakeClock),
			)

			gotResult, gotErr := reconciler.Reconcile(ctx, reconcile.Request{Name: "wl1", Namespace: TestNamespace})
			if gotResult.RequeueAfter != tc.wantRequeueAfter {
				t.Errorf("unexpected RequeueAfter, want %v, got %v", tc.wantRequeueAfter, gotResult.RequeueAfter)
			}
			if len(tc.wantErrors) > 0 {
				for _, want := range tc.wantErrors {
					if !errors.Is(gotErr, want) {
						t.Errorf("unexpected error: got %v, want it to match %v", gotErr, want)
					}
				}
			} else if diff := cmp.Diff(tc.wantError, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantResetKeys, adapter.resetKeys); diff != "" {
				t.Errorf("unexpected reset keys (-want/+got):\n%s", diff)
			}
			err := w1remoteClient.client.Get(ctx, types.NamespacedName{Name: "wl1", Namespace: TestNamespace}, &kueue.Workload{})
			if gotWorker1Workload := err == nil; gotWorker1Workload != tc.wantWorker1Workload {
				t.Errorf("unexpected worker1 workload presence, want %t, got error %v", tc.wantWorker1Workload, err)
			}
		})
	}
}

func TestRemoveObjectsOnPreviousClusters(t *testing.T) {
	cases := map[string]struct {
		configClusters []string
		// evictedFrom lists the clusters the workload is evicted from, in order.
		// The workload is reconciled after each eviction.
		evictedFrom []string
		// foundByGC lists the clusters where the garbage collector found remote objects that
		// the workload no longer uses, in order. The workload is reconciled after each one.
		foundByGC           []string
		worker1Disconnected bool
		// sameWorkerCluster makes worker1 and worker2 two MultiKueueClusters of one worker cluster.
		sameWorkerCluster bool
		// worker2Disconnected leaves worker2 disconnected.
		worker2Disconnected bool
		// finished marks the manager's workload as finished.
		finished bool
		// missing leaves the manager's workload out of the manager cluster.
		missing bool
		// deleted delivers the delete event of the manager's workload after the reconciles.
		deleted bool
		// clusterName is the cluster the manager's workload is admitted on. An evicted workload
		// has none, unless the reconcile read it before the eviction.
		clusterName string

		wantWorker1Objects       bool
		wantPreviousClusterNames sets.Set[string]
		wantRequeueAfter         time.Duration
	}{
		"remote objects on a cluster removed from the config are deleted after the eviction": {
			configClusters: []string{"worker2"},
			evictedFrom:    []string{"worker1"},
		},
		"remote objects on a cluster in the config are left to the regular flow": {
			configClusters: []string{"worker1", "worker2"},
			evictedFrom:    []string{"worker1"},
		},
		"remote objects on a disconnected cluster removed from the config are kept for a later retry": {
			configClusters:           []string{"worker2"},
			evictedFrom:              []string{"worker1"},
			worker1Disconnected:      true,
			wantWorker1Objects:       true,
			wantPreviousClusterNames: sets.New("worker1"),
			wantRequeueAfter:         defaultWorkerLostTimeout,
		},
		"a later eviction from a cluster in the config keeps the pending cleanup on a disconnected cluster": {
			configClusters:           []string{"worker2"},
			evictedFrom:              []string{"worker1", "worker2"},
			worker1Disconnected:      true,
			wantWorker1Objects:       true,
			wantPreviousClusterNames: sets.New("worker1"),
			wantRequeueAfter:         defaultWorkerLostTimeout,
		},
		"the pending cleanup of a deleted workload is dropped": {
			configClusters:      []string{"worker2"},
			evictedFrom:         []string{"worker1"},
			worker1Disconnected: true,
			deleted:             true,
			wantWorker1Objects:  true,
			wantRequeueAfter:    defaultWorkerLostTimeout,
		},
		"a previous cluster without a MultiKueueCluster is forgotten": {
			configClusters:     []string{"worker2"},
			evictedFrom:        []string{"worker3"},
			wantWorker1Objects: true,
		},
		"a reconcile that read the workload before the eviction keeps the pending cleanup": {
			configClusters:           []string{"worker2"},
			evictedFrom:              []string{"worker1"},
			clusterName:              "worker1",
			wantWorker1Objects:       true,
			wantPreviousClusterNames: sets.New("worker1"),
		},
		"remote objects found by the garbage collector on a cluster removed from the config are deleted": {
			configClusters: []string{"worker2"},
			foundByGC:      []string{"worker1"},
		},
		"the pending cleanup found by the garbage collector for a missing workload is dropped": {
			configClusters:     []string{"worker2"},
			foundByGC:          []string{"worker1"},
			missing:            true,
			wantWorker1Objects: true,
		},
		"remote objects found by the garbage collector through another MultiKueueCluster of the worker cluster in use are kept": {
			configClusters:     []string{"worker2"},
			foundByGC:          []string{"worker1"},
			sameWorkerCluster:  true,
			clusterName:        "worker2",
			wantWorker1Objects: true,
		},
		"remote objects found by the garbage collector through another MultiKueueCluster are kept for a later retry while the cluster in use is disconnected": {
			configClusters:           []string{"worker2"},
			foundByGC:                []string{"worker1"},
			sameWorkerCluster:        true,
			worker2Disconnected:      true,
			clusterName:              "worker2",
			wantWorker1Objects:       true,
			wantPreviousClusterNames: sets.New("worker1"),
			wantRequeueAfter:         defaultWorkerLostTimeout,
		},
		"remote objects found by the garbage collector through another MultiKueueCluster are deleted for a finished workload while the cluster it ran on is disconnected": {
			configClusters:      []string{"worker2"},
			foundByGC:           []string{"worker1"},
			sameWorkerCluster:   true,
			worker2Disconnected: true,
			clusterName:         "worker2",
			finished:            true,
			// The reconcile still waits for the disconnected worker2.
			wantRequeueAfter: defaultWorkerLostTimeout,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.WorkloadIdentifierAnnotations, false)
			ctx, _ := utiltesting.ContextWithLog(t)
			now := time.Now().Truncate(time.Second)
			fakeClock := testingclock.NewFakeClock(now)

			baseWorkloadBuilder := utiltestingapi.MakeWorkload("wl1", TestNamespace)
			managerWlBuilder := baseWorkloadBuilder.Clone().
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1")
			if tc.clusterName != "" {
				managerWlBuilder.
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStateReady}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					ClusterName(tc.clusterName)
				if tc.finished {
					managerWlBuilder.FinishedAt(now)
				}
			} else {
				managerWlBuilder.AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending})
			}
			managerWl := managerWlBuilder.Obj()
			remoteWl := baseWorkloadBuilder.Clone().
				UID("remote-wl1").
				Label(kueue.MultiKueueOriginLabel, defaultOrigin).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				Obj()
			remoteJob := testingjob.MakeJob("job1", TestNamespace).
				PrebuiltWorkloadLabel("wl1").
				Label(kueue.MultiKueueOriginLabel, defaultOrigin).
				Obj()

			managerObjects := []client.Object{
				testingjob.MakeJob("job1", TestNamespace).ManagedBy(kueue.MultiKueueControllerName).Obj(),
				utiltestingapi.MakeMultiKueueConfig("config1").Clusters(tc.configClusters...).Obj(),
				utiltestingapi.MakeAdmissionCheck("ac1").ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Obj(),
			}
			if !tc.missing {
				managerObjects = append(managerObjects, managerWl)
			}
			managerClient := getClientBuilder(ctx).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				}).
				WithObjects(managerObjects...).
				WithStatusSubresource(managerWl).
				Build()

			adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
			cRec := newClustersReconciler(managerClient, TestNamespace, withAdapters(adapters))

			worker1Client := NewNeverCachingClient(getClientBuilder(ctx).
				WithObjects(remoteWl, remoteJob).
				WithStatusSubresource(&kueue.Workload{}).
				Build())
			w1remoteClient := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, "worker1", adapters)
			w1remoteClient.client = worker1Client
			if !tc.worker1Disconnected {
				w1remoteClient.connState.markConnected()
			}
			cRec.remoteClients["worker1"] = w1remoteClient

			w2remoteClient := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, "worker2", adapters)
			w2remoteClient.client = NewNeverCachingClient(getClientBuilder(ctx).WithStatusSubresource(&kueue.Workload{}).Build())
			if tc.sameWorkerCluster {
				w2remoteClient.client = worker1Client
			}
			if !tc.worker2Disconnected {
				w2remoteClient.connState.markConnected()
			}
			cRec.remoteClients["worker2"] = w2remoteClient

			helper, _ := admissioncheck.NewMultiKueueStoreHelper(managerClient)
			reconciler := newWlReconciler(
				managerClient,
				helper,
				cRec,
				defaultOrigin,
				&utiltesting.EventRecorder{},
				defaultWorkerLostTimeout,
				time.Second,
				adapters,
				config.MultiKueueDispatcherModeAllAtOnce,
				nil,
				WithClock(t, fakeClock),
			)

			req := reconcile.Request{Name: "wl1", Namespace: TestNamespace}
			var gotResult reconcile.Result
			for _, clusterName := range tc.evictedFrom {
				// The eviction cleared the cluster name of the manager's workload.
				reconciler.Update(event.UpdateEvent{
					ObjectOld: baseWorkloadBuilder.Clone().ClusterName(clusterName).Obj(),
					ObjectNew: baseWorkloadBuilder.Clone().Obj(),
				})
				var err error
				gotResult, err = reconciler.Reconcile(ctx, req)
				if err != nil {
					t.Fatalf("unexpected reconcile error after the eviction from %q: %v", clusterName, err)
				}
			}
			queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer queue.ShutDown()
			for _, clusterName := range tc.foundByGC {
				reconciler.workloadEventHandler().GenericFunc(ctx, event.TypedGenericEvent[workloadEvent]{
					Object: workloadEvent{workload: managerWl, previousCluster: clusterName},
				}, queue)
				var err error
				gotResult, err = reconciler.Reconcile(ctx, req)
				if err != nil {
					t.Fatalf("unexpected reconcile error after the garbage collector found remote objects on %q: %v", clusterName, err)
				}
			}
			if tc.deleted {
				reconciler.Delete(event.DeleteEvent{Object: managerWl})
			}
			if gotResult.RequeueAfter != tc.wantRequeueAfter {
				t.Errorf("unexpected RequeueAfter: want %v, got %v", tc.wantRequeueAfter, gotResult.RequeueAfter)
			}

			gotWlErr := worker1Client.Get(ctx, client.ObjectKeyFromObject(remoteWl), &kueue.Workload{})
			gotJobErr := worker1Client.Get(ctx, client.ObjectKeyFromObject(remoteJob), &batchv1.Job{})
			if tc.wantWorker1Objects {
				if gotWlErr != nil || gotJobErr != nil {
					t.Errorf("expected worker1 objects to remain, got workload error %v, job error %v", gotWlErr, gotJobErr)
				}
			} else if !apierrors.IsNotFound(gotWlErr) || !apierrors.IsNotFound(gotJobErr) {
				t.Errorf("expected worker1 objects to be deleted, got workload error %v, job error %v", gotWlErr, gotJobErr)
			}
			gotPreviousClusterNames, _ := reconciler.previousClusterNames.Get(req.String())
			if diff := cmp.Diff(tc.wantPreviousClusterNames, gotPreviousClusterNames); diff != "" {
				t.Errorf("unexpected previousClusterNames (-want/+got):\n%s", diff)
			}
		})
	}
}

// A LeaderWorkerSet creates one Workload per group, but all of them share a single remote
// LeaderWorkerSet on the worker. Removing the remote objects of a group must keep that
// LeaderWorkerSet while another group is still on the worker, and delete it with the last group.
func TestRemoveRemoteObjectsOfLeaderWorkerSetGroups(t *testing.T) {
	lwsGVK := leaderworkersetv1.SchemeGroupVersion.WithKind("LeaderWorkerSet")
	now := time.Now().Truncate(time.Second)

	baseWorkloadBuilder := utiltestingapi.MakeWorkload("wl", TestNamespace).
		OwnerReference(lwsGVK, "lws1", "lws1-uid").
		Annotation(constants.JobOwnerGVKAnnotation, lwsGVK.String()).
		Annotation(constants.JobOwnerNameAnnotation, "lws1")
	admittedWorkloadBuilder := baseWorkloadBuilder.Clone().
		AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStateReady}).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
		ClusterName("worker1")
	remoteWorkloadBuilder := baseWorkloadBuilder.Clone().
		Label(kueue.MultiKueueOriginLabel, defaultOrigin).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
		AdmittedAt(true, now)

	cases := map[string]struct {
		managerWorkloads []kueue.Workload
		// deletedWorkloads were just deleted from the manager.
		deletedWorkloads []kueue.Workload
		// worker1Workloads all share the remote LeaderWorkerSet on worker1.
		worker1Workloads []kueue.Workload
		// reconcile names the Workloads to reconcile, in order.
		reconcile []string
		// evictedFromRemovedWorker1 names a Workload evicted from worker1 after worker1 was removed
		// from the config.
		evictedFromRemovedWorker1 string

		wantWorker1Workloads      []string
		wantRemoteLeaderWorkerSet bool
		// wantEnqueuedWorkloads are reconciled again to sync the remote LeaderWorkerSet.
		wantEnqueuedWorkloads []string
	}{
		"a finished group keeps the remote LeaderWorkerSet of a running group": {
			managerWorkloads: []kueue.Workload{
				*admittedWorkloadBuilder.Clone().Name("wl0").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Obj(),
				*admittedWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Finished().
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*remoteWorkloadBuilder.Clone().Name("wl0").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Obj(),
				*remoteWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Obj(),
			},
			reconcile:                 []string{"wl1"},
			wantWorker1Workloads:      []string{"wl0"},
			wantRemoteLeaderWorkerSet: true,
		},
		"a finished group keeps the remote LeaderWorkerSet of a group nominated to the worker": {
			managerWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().Name("wl0").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					NominatedClusterNames("worker1").
					Obj(),
				*admittedWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Finished().
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*remoteWorkloadBuilder.Clone().Name("wl0").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Obj(),
				*remoteWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Obj(),
			},
			reconcile:                 []string{"wl1"},
			wantWorker1Workloads:      []string{"wl0"},
			wantRemoteLeaderWorkerSet: true,
		},
		"a preempted group keeps the remote LeaderWorkerSet of a running group": {
			managerWorkloads: []kueue.Workload{
				*admittedWorkloadBuilder.Clone().Name("wl0").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Obj(),
				*baseWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					EvictedAt(now).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*remoteWorkloadBuilder.Clone().Name("wl0").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Obj(),
				*remoteWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Obj(),
			},
			reconcile:                 []string{"wl1"},
			wantWorker1Workloads:      []string{"wl0"},
			wantRemoteLeaderWorkerSet: true,
		},
		"a group removed by a scale down keeps the remote LeaderWorkerSet of a running group": {
			managerWorkloads: []kueue.Workload{
				*admittedWorkloadBuilder.Clone().Name("wl0").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Obj(),
			},
			deletedWorkloads: []kueue.Workload{
				*admittedWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*remoteWorkloadBuilder.Clone().Name("wl0").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Obj(),
				*remoteWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Obj(),
			},
			reconcile:                 []string{"wl1"},
			wantWorker1Workloads:      []string{"wl0"},
			wantRemoteLeaderWorkerSet: true,
			wantEnqueuedWorkloads:     []string{"wl0"},
		},
		"the last finished group deletes the remote LeaderWorkerSet": {
			managerWorkloads: []kueue.Workload{
				*admittedWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Finished().
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*remoteWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Obj(),
			},
			reconcile: []string{"wl1"},
		},
		"the last of the deleted groups deletes the remote LeaderWorkerSet": {
			deletedWorkloads: []kueue.Workload{
				*admittedWorkloadBuilder.Clone().Name("wl0").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Obj(),
				*admittedWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*remoteWorkloadBuilder.Clone().Name("wl0").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Obj(),
				*remoteWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Obj(),
			},
			reconcile: []string{"wl0", "wl1"},
		},
		"a group evicted from a worker removed from the config keeps the remote LeaderWorkerSet of a running group": {
			managerWorkloads: []kueue.Workload{
				*admittedWorkloadBuilder.Clone().Name("wl0").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Obj(),
				*baseWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					EvictedAt(now).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*remoteWorkloadBuilder.Clone().Name("wl0").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Obj(),
				*remoteWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Obj(),
			},
			evictedFromRemovedWorker1: "wl1",
			reconcile:                 []string{"wl1"},
			wantWorker1Workloads:      []string{"wl0"},
			wantRemoteLeaderWorkerSet: true,
		},
		"the last group evicted from a worker removed from the config deletes the remote LeaderWorkerSet": {
			managerWorkloads: []kueue.Workload{
				*baseWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					EvictedAt(now).
					Obj(),
			},
			worker1Workloads: []kueue.Workload{
				*remoteWorkloadBuilder.Clone().Name("wl1").
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Obj(),
			},
			evictedFromRemovedWorker1: "wl1",
			reconcile:                 []string{"wl1"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.WorkloadIdentifierAnnotations, false)
			ctx, _ := utiltesting.ContextWithLog(t)

			configClusters := []string{"worker1"}
			if tc.evictedFromRemovedWorker1 != "" {
				configClusters = []string{"worker2"}
			}
			managerClient := getClientBuilder(ctx).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				}).
				WithLists(&kueue.WorkloadList{Items: tc.managerWorkloads}).
				WithStatusSubresource(utilslices.Map(tc.managerWorkloads, func(w *kueue.Workload) client.Object { return w })...).
				WithObjects(
					testingleaderworkerset.MakeLeaderWorkerSet("lws1", TestNamespace).UID("lws1-uid").Replicas(2).Obj(),
					utiltestingapi.MakeMultiKueueConfig("config1").Clusters(configClusters...).Obj(),
					utiltestingapi.MakeAdmissionCheck("ac1").ControllerName(kueue.MultiKueueControllerName).
						Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
						Obj(),
				).
				Build()

			adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("leaderworkerset.x-k8s.io/leaderworkerset"))
			cRec := newClustersReconciler(managerClient, TestNamespace, withAdapters(adapters))

			worker1Client := NewNeverCachingClient(getClientBuilder(ctx).
				WithLists(&kueue.WorkloadList{Items: tc.worker1Workloads}).
				WithObjects(testingleaderworkerset.MakeLeaderWorkerSet("lws1", TestNamespace).
					Label(kueue.MultiKueueOriginLabel, defaultOrigin).
					Annotation(kueue.MultiKueueOriginUIDAnnotation, "lws1-uid").
					Replicas(2).
					Obj()).
				WithStatusSubresource(&kueue.Workload{}).
				Build())
			w1remoteClient := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, "worker1", adapters)
			w1remoteClient.client = worker1Client
			w1remoteClient.connState.markConnected()
			cRec.remoteClients["worker1"] = w1remoteClient

			helper, _ := admissioncheck.NewMultiKueueStoreHelper(managerClient)
			reconciler := newWlReconciler(
				managerClient,
				helper,
				cRec,
				defaultOrigin,
				&utiltesting.EventRecorder{},
				defaultWorkerLostTimeout,
				time.Second,
				adapters,
				config.MultiKueueDispatcherModeAllAtOnce,
				nil,
			)
			for i := range tc.deletedWorkloads {
				reconciler.Delete(event.DeleteEvent{Object: &tc.deletedWorkloads[i]})
			}
			if tc.evictedFromRemovedWorker1 != "" {
				evicted := utiltestingapi.MakeWorkload(tc.evictedFromRemovedWorker1, TestNamespace)
				reconciler.Update(event.UpdateEvent{
					ObjectOld: evicted.Clone().ClusterName("worker1").Obj(),
					ObjectNew: evicted.Clone().Obj(),
				})
			}

			for _, wlName := range tc.reconcile {
				if _, err := reconciler.Reconcile(ctx, reconcile.Request{Name: wlName, Namespace: TestNamespace}); err != nil {
					t.Fatalf("unexpected reconcile error for %q: %v", wlName, err)
				}
			}

			gotWorker1Workloads := &kueue.WorkloadList{}
			if err := worker1Client.List(ctx, gotWorker1Workloads); err != nil {
				t.Fatalf("unexpected list worker1 workloads error: %v", err)
			}
			gotNames := utilslices.Map(gotWorker1Workloads.Items, func(w *kueue.Workload) string { return w.Name })
			if diff := cmp.Diff(tc.wantWorker1Workloads, gotNames, cmpopts.EquateEmpty(), cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
				t.Errorf("unexpected worker1 workloads (-want/+got):\n%s", diff)
			}

			err := worker1Client.Get(ctx, types.NamespacedName{Name: "lws1", Namespace: TestNamespace}, &leaderworkersetv1.LeaderWorkerSet{})
			if client.IgnoreNotFound(err) != nil {
				t.Fatalf("unexpected get remote LeaderWorkerSet error: %v", err)
			}
			if gotRemoteLeaderWorkerSet := err == nil; gotRemoteLeaderWorkerSet != tc.wantRemoteLeaderWorkerSet {
				t.Errorf("unexpected remote LeaderWorkerSet presence: want %v, got %v", tc.wantRemoteLeaderWorkerSet, gotRemoteLeaderWorkerSet)
			}

			var gotEnqueuedWorkloads []string
			for len(cRec.wlUpdateCh) > 0 {
				gotEnqueuedWorkloads = append(gotEnqueuedWorkloads, (<-cRec.wlUpdateCh).Object.workload.GetName())
			}
			if diff := cmp.Diff(tc.wantEnqueuedWorkloads, gotEnqueuedWorkloads, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("unexpected enqueued workloads (-want/+got):\n%s", diff)
			}
		})
	}
}

// setupAdmittedMetricTest builds a reconciler with a manager workload whose
// admission check starts in acState and a worker1 remote workload that is
// already admitted, so reconciliation reaches the admitted-metric code path.
func setupAdmittedMetricTest(ctx context.Context, t *testing.T, acState kueue.CheckState) *wlReconciler {
	t.Helper()

	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)

	baseWorkloadBuilder := utiltestingapi.MakeWorkload("wl1", TestNamespace)
	baseJobBuilder := testingjob.MakeJob("job1", TestNamespace).Suspend(false).ManagedBy(kueue.MultiKueueControllerName)

	managerWl := *baseWorkloadBuilder.Clone().
		AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: acState}).
		ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid1").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
		Obj()
	remoteWl := *baseWorkloadBuilder.Clone().
		Label(kueue.MultiKueueOriginLabel, defaultOrigin).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
		Condition(metav1.Condition{
			Type:   kueue.WorkloadAdmitted,
			Status: metav1.ConditionTrue,
			Reason: "Admitted",
		}).
		Obj()

	managerClient := getClientBuilder(ctx).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
		}).
		WithLists(&kueue.WorkloadList{Items: []kueue.Workload{managerWl}}, &batchv1.JobList{Items: []batchv1.Job{*baseJobBuilder.DeepCopy()}}).
		WithStatusSubresource(&managerWl).
		WithObjects(
			utiltestingapi.MakeMultiKueueConfig("config1").Clusters("worker1").Obj(),
			utiltestingapi.MakeAdmissionCheck("ac1").ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
		).
		Build()

	adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
	cRec := newClustersReconciler(managerClient, TestNamespace, withAdapters(adapters))

	w1remoteClient := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, "", adapters)
	w1remoteClient.client = NewNeverCachingClient(getClientBuilder(ctx).
		WithLists(&kueue.WorkloadList{Items: []kueue.Workload{remoteWl}}).
		WithStatusSubresource(&kueue.Workload{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
		}).
		Build())
	w1remoteClient.connState.markConnected()
	cRec.remoteClients["worker1"] = w1remoteClient

	helper, _ := admissioncheck.NewMultiKueueStoreHelper(managerClient)
	recorder := &utiltesting.EventRecorder{}
	return newWlReconciler(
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
}

func admittedMetricValue(t *testing.T) float64 {
	t.Helper()
	return testutil.ToFloat64(metrics.MultiKueueWorkloadsAdmittedTotal.WithLabelValues("q1", "worker1", roletracker.RoleStandalone))
}

// A worker that rejects the tolerations added to the remote LeaderWorkerSet must
// not keep the Workload of a finished group from finishing on the manager.
func TestFinishLeaderWorkerSetGroupWhenWorkerFailsToAddTolerations(t *testing.T) {
	lwsGVK := leaderworkersetv1.SchemeGroupVersion.WithKind("LeaderWorkerSet")
	now := time.Now().Truncate(time.Second)
	toleration := corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}
	errTolerationsRejected := apierrors.NewForbidden(
		lwsGVK.GroupVersion().WithResource("leaderworkersets").GroupResource(),
		"lws1",
		errors.New("existing tolerations cannot be removed or changed"),
	)
	errWorkerUnavailable := apierrors.NewServiceUnavailable("worker unavailable")

	cases := map[string]struct {
		worker1PatchError error
		wantError         error
		wantFinished      bool
	}{
		"the Workload finishes when the worker rejects the tolerations": {
			worker1PatchError: errTolerationsRejected,
			wantFinished:      true,
		},
		"the Workload does not finish when the worker cannot add the tolerations": {
			worker1PatchError: errWorkerUnavailable,
			wantError:         errWorkerUnavailable,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
				features.WorkloadIdentifierAnnotations: false,
			})
			ctx, _ := utiltesting.ContextWithLog(t)

			managerWorkload := utiltestingapi.MakeWorkload("wl0", TestNamespace).
				OwnerReference(lwsGVK, "lws1", "lws1-uid").
				Annotation(constants.JobOwnerGVKAnnotation, lwsGVK.String()).
				Annotation(constants.JobOwnerNameAnnotation, "lws1").
				Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
				AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStateReady}).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				ClusterName("worker1").
				Obj()
			managerClient := getClientBuilder(ctx).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				}).
				WithObjects(managerWorkload).
				WithStatusSubresource(managerWorkload).
				WithObjects(
					testingleaderworkerset.MakeLeaderWorkerSet("lws1", TestNamespace).
						UID("lws1-uid").
						Replicas(1).
						WorkerTemplateSpecToleration(toleration).
						Obj(),
					utiltestingapi.MakeMultiKueueConfig("config1").Clusters("worker1").Obj(),
					utiltestingapi.MakeAdmissionCheck("ac1").ControllerName(kueue.MultiKueueControllerName).
						Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
						Obj(),
				).
				Build()

			adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("leaderworkerset.x-k8s.io/leaderworkerset"))
			cRec := newClustersReconciler(managerClient, TestNamespace, withAdapters(adapters))

			worker1Client := NewNeverCachingClient(getClientBuilder(ctx).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if lws, ok := obj.(*leaderworkersetv1.LeaderWorkerSet); ok && len(lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Tolerations) > 0 {
							return tc.worker1PatchError
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				WithObjects(
					utiltestingapi.MakeWorkload("wl0", TestNamespace).
						OwnerReference(lwsGVK, "lws1", "lws1-uid").
						Annotation(constants.JobOwnerGVKAnnotation, lwsGVK.String()).
						Annotation(constants.JobOwnerNameAnnotation, "lws1").
						Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
						Label(kueue.MultiKueueOriginLabel, defaultOrigin).
						ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
						AdmittedAt(true, now).
						Finished().
						Obj(),
					testingleaderworkerset.MakeLeaderWorkerSet("lws1", TestNamespace).
						Label(kueue.MultiKueueOriginLabel, defaultOrigin).
						Annotation(kueue.MultiKueueOriginUIDAnnotation, "lws1-uid").
						Replicas(1).
						Obj(),
				).
				WithStatusSubresource(&kueue.Workload{}).
				Build())
			w1remoteClient := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, "worker1", adapters)
			w1remoteClient.client = worker1Client
			w1remoteClient.connState.markConnected()
			cRec.remoteClients["worker1"] = w1remoteClient

			helper, _ := admissioncheck.NewMultiKueueStoreHelper(managerClient)
			reconciler := newWlReconciler(
				managerClient,
				helper,
				cRec,
				defaultOrigin,
				&utiltesting.EventRecorder{},
				defaultWorkerLostTimeout,
				time.Second,
				adapters,
				config.MultiKueueDispatcherModeAllAtOnce,
				nil,
			)

			_, gotErr := reconciler.Reconcile(ctx, reconcile.Request{Name: "wl0", Namespace: TestNamespace})
			if diff := cmp.Diff(tc.wantError, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected reconcile error (-want/+got):\n%s", diff)
			}

			gotWorkload := &kueue.Workload{}
			if err := managerClient.Get(ctx, client.ObjectKeyFromObject(managerWorkload), gotWorkload); err != nil {
				t.Fatalf("unexpected get manager workload error: %v", err)
			}
			if gotFinished := apimeta.IsStatusConditionTrue(gotWorkload.Status.Conditions, kueue.WorkloadFinished); gotFinished != tc.wantFinished {
				t.Errorf("unexpected Finished condition of the manager workload: want %v, got %v", tc.wantFinished, gotFinished)
			}
		})
	}
}

// A LeaderWorkerSet group can only run on the worker of the other groups. When that
// worker deactivates its remote Workload, the group is rejected even though the other
// workers have no remote Workload for it.
func TestRejectLeaderWorkerSetGroupDeactivatedOnItsWorker(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.WorkloadIdentifierAnnotations, false)
	ctx, _ := utiltesting.ContextWithLog(t)
	lwsGVK := leaderworkersetv1.SchemeGroupVersion.WithKind("LeaderWorkerSet")
	now := time.Now().Truncate(time.Second)

	baseWorkloadBuilder := utiltestingapi.MakeWorkload("wl", TestNamespace).
		OwnerReference(lwsGVK, "lws1", "lws1-uid").
		Annotation(constants.JobOwnerGVKAnnotation, lwsGVK.String()).
		Annotation(constants.JobOwnerNameAnnotation, "lws1")
	admittedGroup := baseWorkloadBuilder.Clone().Name("wl0").
		Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
		AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStateReady}).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
		ClusterName("worker1").
		Obj()
	pendingGroup := baseWorkloadBuilder.Clone().Name("wl1").UID("wl-uid-1").
		Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
		AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
		NominatedClusterNames("worker1").
		Obj()
	managerClient := getClientBuilder(ctx).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
		}).
		WithObjects(admittedGroup, pendingGroup).
		WithStatusSubresource(admittedGroup, pendingGroup).
		WithObjects(
			testingleaderworkerset.MakeLeaderWorkerSet("lws1", TestNamespace).UID("lws1-uid").Replicas(2).Obj(),
			utiltestingapi.MakeMultiKueueConfig("config1").Clusters("worker1", "worker2").Obj(),
			utiltestingapi.MakeAdmissionCheck("ac1").ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
		).
		Build()

	adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("leaderworkerset.x-k8s.io/leaderworkerset"))
	cRec := newClustersReconciler(managerClient, TestNamespace, withAdapters(adapters))
	workerObjects := map[string][]client.Object{
		"worker1": {
			baseWorkloadBuilder.Clone().Name("wl1").
				Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
				Annotation(dispatchAttemptAnnotation, "wl-uid-1/0").
				Label(kueue.MultiKueueOriginLabel, defaultOrigin).
				Active(false).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  "DeactivatedDueToAdmissionCheck",
					Message: "The workload is deactivated due to Admission check(s): [prov-req], were rejected",
				}).
				Obj(),
		},
		"worker2": nil,
	}
	for name, objects := range workerObjects {
		remoteClient := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, name, adapters)
		remoteClient.client = NewNeverCachingClient(getClientBuilder(ctx).
			WithObjects(objects...).
			WithStatusSubresource(&kueue.Workload{}).
			Build())
		remoteClient.connState.markConnected()
		cRec.remoteClients[name] = remoteClient
	}

	helper, _ := admissioncheck.NewMultiKueueStoreHelper(managerClient)
	reconciler := newWlReconciler(
		managerClient,
		helper,
		cRec,
		defaultOrigin,
		&utiltesting.EventRecorder{},
		defaultWorkerLostTimeout,
		time.Second,
		adapters,
		config.MultiKueueDispatcherModeAllAtOnce,
		nil,
	)

	if _, err := reconciler.Reconcile(ctx, reconcile.Request{Name: "wl1", Namespace: TestNamespace}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	gotWorkload := &kueue.Workload{}
	if err := managerClient.Get(ctx, client.ObjectKeyFromObject(pendingGroup), gotWorkload); err != nil {
		t.Fatalf("unexpected get manager workload error: %v", err)
	}
	wantCheck := kueue.AdmissionCheckState{
		Name:    "ac1",
		State:   kueue.CheckStateRejected,
		Message: `The workload was deactivated on all worker clusters: worker1 (DeactivatedDueToAdmissionCheck): The workload is deactivated due to Admission check(s): [prov-req], were rejected, Previously: "Pending"`,
	}
	if diff := cmp.Diff(wantCheck, *admissioncheck.FindAdmissionCheck(gotWorkload.Status.AdmissionChecks, "ac1"),
		cmpopts.IgnoreFields(kueue.AdmissionCheckState{}, "LastTransitionTime")); diff != "" {
		t.Errorf("unexpected admission check (-want/+got):\n%s", diff)
	}
}

func TestWlReconcileSameSecondHoldReReservation(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.WorkloadIdentifierAnnotations, false)

	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)
	req := reconcile.Request{Name: "wl1", Namespace: TestNamespace}
	const attempt1 = "wl-uid-1/0"
	const attempt2 = "wl-uid-1/1"

	setup := func(t *testing.T, uid types.UID) (context.Context, func() *wlReconciler, client.Client, client.Client) {
		t.Helper()
		ctx, _ := utiltesting.ContextWithLog(t)

		localWl := utiltestingapi.MakeWorkload("wl1", TestNamespace).
			UID(uid).
			AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
			ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "job-uid-1").
			NominatedClusterNames("worker1").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
			Obj()
		managerJob := testingjob.MakeJob("job1", TestNamespace).
			Suspend(false).
			ManagedBy(kueue.MultiKueueControllerName).
			Obj()
		managerClient := getClientBuilder(ctx).
			WithObjects(
				managerJob,
				localWl,
				utiltestingapi.MakeMultiKueueConfig("config1").Clusters("worker1").Obj(),
				utiltestingapi.MakeAdmissionCheck("ac1").ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Obj(),
			).
			WithStatusSubresource(&kueue.Workload{}, &batchv1.Job{}).
			Build()

		adapters, _ := jobs.NewIntegrationManager().GetMultiKueueAdapters(sets.New("batch/job"))
		cRec := newClustersReconciler(managerClient, TestNamespace, withAdapters(adapters))
		worker1Wl := utiltestingapi.MakeWorkload("wl1", TestNamespace).
			Label(kueue.MultiKueueOriginLabel, defaultOrigin).
			Annotation(dispatchAttemptAnnotation, attempt1).
			Active(false).
			Condition(metav1.Condition{
				Type:    kueue.WorkloadEvicted,
				Status:  metav1.ConditionTrue,
				Reason:  "DeactivatedDueToAdmissionCheck",
				Message: "The workload is deactivated due to Admission check(s): [prov-req], were rejected",
			}).
			Obj()
		workerClient := getClientBuilder(ctx).
			WithStatusSubresource(&kueue.Workload{}, &batchv1.Job{}).
			WithObjects(worker1Wl).
			Build()
		remoteClient := newRemoteClient(managerClient, nil, nil, nil, defaultOrigin, "worker1", adapters)
		remoteClient.client = NewNeverCachingClient(workerClient)
		remoteClient.connState.markConnected()
		cRec.remoteClients["worker1"] = remoteClient

		helper, err := admissioncheck.NewMultiKueueStoreHelper(managerClient)
		if err != nil {
			t.Fatalf("unexpected error creating store helper: %v", err)
		}
		newReconciler := func() *wlReconciler {
			return newWlReconciler(managerClient, helper, cRec, defaultOrigin, &utiltesting.EventRecorder{},
				defaultWorkerLostTimeout, time.Second, adapters, config.MultiKueueDispatcherModeAllAtOnce,
				nil, WithClock(t, fakeClock))
		}
		return ctx, newReconciler, managerClient, workerClient
	}

	for _, useMergePatch := range []bool{false, true} {
		t.Run(fmt.Sprintf("same-second Hold re-reservation survives restart with merge patch %t", useMergePatch), func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, useMergePatch)
			ctx, newReconciler, managerClient, workerClient := setup(t, "wl-uid-1")
			reconciler := newReconciler()

			// Persist both transitions before MultiKueue observes either update.
			local := &kueue.Workload{}
			if err := managerClient.Get(ctx, req.NamespacedName, local); err != nil {
				t.Fatal(err)
			}
			if err := workloadpatching.PatchAdmissionStatus(ctx, managerClient, local, fakeClock, func(wl *kueue.Workload) (bool, error) {
				return workload.UnsetQuotaReservationWithCondition(wl, kueue.WorkloadQuotaReservedReasonSuspended, "LocalQueue lq is stopped", now), nil
			}); err != nil {
				t.Fatalf("releasing quota: %v", err)
			}
			if err := managerClient.Get(ctx, req.NamespacedName, local); err != nil {
				t.Fatal(err)
			}
			if err := workloadpatching.PatchAdmissionStatus(ctx, managerClient, local, fakeClock, func(wl *kueue.Workload) (bool, error) {
				return workload.SetQuotaReservation(wl, utiltestingapi.MakeAdmission("q1").Obj(), fakeClock), nil
			}); err != nil {
				t.Fatalf("reserving quota again: %v", err)
			}

			if _, err := reconciler.Reconcile(ctx, req); err != nil {
				t.Fatalf("unexpected reconcile error after Hold re-reservation: %v", err)
			}

			gotLocal := &kueue.Workload{}
			if err := managerClient.Get(ctx, req.NamespacedName, gotLocal); err != nil {
				t.Fatalf("getting manager workload: %v", err)
			}
			if ac := admissioncheck.FindAdmissionCheck(gotLocal.Status.AdmissionChecks, "ac1"); ac == nil || ac.State != kueue.CheckStatePending {
				t.Fatalf("expected admission check to stay Pending after stale remote recreation, got %+v", ac)
			}

			gotRemote := &kueue.Workload{}
			if err := workerClient.Get(ctx, req.NamespacedName, gotRemote); err != nil {
				t.Fatalf("getting worker1 workload: %v", err)
			}
			if !workload.IsActive(gotRemote) {
				t.Fatalf("expected recreated remote workload to be active")
			}
			if got := gotRemote.Annotations[dispatchAttemptAnnotation]; got != attempt2 {
				t.Fatalf("expected recreated remote attempt annotation %q, got %q", attempt2, got)
			}

			// The worker rejects the new attempt just before the manager restarts.
			gotRemote.Spec.Active = new(false)
			if err := workerClient.Update(ctx, gotRemote); err != nil {
				t.Fatalf("deactivating worker1 workload: %v", err)
			}
			apimeta.SetStatusCondition(&gotRemote.Status.Conditions, metav1.Condition{
				Type:    kueue.WorkloadEvicted,
				Status:  metav1.ConditionTrue,
				Reason:  "DeactivatedDueToAdmissionCheck",
				Message: "The workload is deactivated due to Admission check(s): [prov-req], were rejected",
			})
			if err := workerClient.Status().Update(ctx, gotRemote); err != nil {
				t.Fatalf("updating worker1 workload status: %v", err)
			}

			reconciler = newReconciler()
			if _, err := reconciler.Reconcile(ctx, req); err != nil {
				t.Fatalf("unexpected reconcile error after attempt2 deactivation: %v", err)
			}
			if err := managerClient.Get(ctx, req.NamespacedName, gotLocal); err != nil {
				t.Fatalf("getting manager workload: %v", err)
			}
			if ac := admissioncheck.FindAdmissionCheck(gotLocal.Status.AdmissionChecks, "ac1"); ac == nil || ac.State != kueue.CheckStateRejected {
				t.Fatalf("expected admission check to be Rejected for current attempt deactivation, got %+v", ac)
			}

			if err := workerClient.Get(ctx, req.NamespacedName, gotRemote); err != nil {
				t.Fatal(err)
			}
			if workload.IsActive(gotRemote) || gotRemote.Annotations[dispatchAttemptAnnotation] != attempt2 || !workload.IsEvicted(gotRemote) {
				t.Errorf("expected the rejected remote for %q to be preserved after restart, got %+v", attempt2, gotRemote)
			}
		})
	}

	t.Run("same-second workload recreation under the same name gets a fresh attempt marker", func(t *testing.T) {
		const newAttempt = "wl-uid-2/0"
		ctx, newReconciler, managerClient, workerClient := setup(t, "wl-uid-2")
		reconciler := newReconciler()

		if _, err := reconciler.Reconcile(ctx, req); err != nil {
			t.Fatalf("unexpected reconcile error: %v", err)
		}

		gotLocal := &kueue.Workload{}
		if err := managerClient.Get(ctx, req.NamespacedName, gotLocal); err != nil {
			t.Fatalf("getting manager workload: %v", err)
		}
		if ac := admissioncheck.FindAdmissionCheck(gotLocal.Status.AdmissionChecks, "ac1"); ac == nil || ac.State != kueue.CheckStatePending {
			t.Fatalf("expected admission check to stay Pending, got %+v", ac)
		}

		gotRemote := &kueue.Workload{}
		if err := workerClient.Get(ctx, req.NamespacedName, gotRemote); err != nil {
			t.Fatalf("getting worker1 workload: %v", err)
		}
		if !workload.IsActive(gotRemote) {
			t.Fatalf("expected recreated remote workload to be active")
		}
		if got := gotRemote.Annotations[dispatchAttemptAnnotation]; got != newAttempt {
			t.Fatalf("expected recreated remote attempt annotation %q, got %q", newAttempt, got)
		}
	})
}

func TestMultiKueueWorkloadAdmittedMetricIncrementedOnceOnAdmission(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.WorkloadIdentifierAnnotations, false)
	metrics.MultiKueueWorkloadsAdmittedTotal.Reset()
	t.Cleanup(metrics.MultiKueueWorkloadsAdmittedTotal.Reset)

	ctx, _ := utiltesting.ContextWithLog(t)
	reconciler := setupAdmittedMetricTest(ctx, t, kueue.CheckStatePending)
	req := reconcile.Request{Name: "wl1", Namespace: TestNamespace}

	// First reconcile: the admission check transitions Pending -> Ready,
	// the counter must increment exactly once.
	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("unexpected error on first reconcile: %v", err)
	}
	if got := admittedMetricValue(t); got != 1 {
		t.Errorf("expected admitted metric to be 1 after admission, got %v", got)
	}

	// Second reconcile: the check is already Ready, the counter must not move.
	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("unexpected error on second reconcile: %v", err)
	}
	if got := admittedMetricValue(t); got != 1 {
		t.Errorf("expected admitted metric to stay 1 after a second reconcile, got %v", got)
	}
}

func TestMultiKueueWorkloadAdmittedMetricNotIncrementedOnRetryOrRejected(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.WorkloadIdentifierAnnotations, false)

	for _, state := range []kueue.CheckState{kueue.CheckStateRetry, kueue.CheckStateRejected} {
		t.Run(string(state), func(t *testing.T) {
			metrics.MultiKueueWorkloadsAdmittedTotal.Reset()
			t.Cleanup(metrics.MultiKueueWorkloadsAdmittedTotal.Reset)

			ctx, _ := utiltesting.ContextWithLog(t)
			reconciler := setupAdmittedMetricTest(ctx, t, state)
			req := reconcile.Request{Name: "wl1", Namespace: TestNamespace}

			// syncReservingRemoteState intentionally does not flip Retry/Rejected
			// to Ready, so no admission happens and the counter must stay 0 no
			// matter how many times the workload is reconciled.
			for i := range 2 {
				if _, err := reconciler.Reconcile(ctx, req); err != nil {
					t.Fatalf("unexpected error on reconcile %d: %v", i+1, err)
				}
				if got := admittedMetricValue(t); got != 0 {
					t.Errorf("expected admitted metric to stay 0 after reconcile %d, got %v", i+1, got)
				}
			}
		})
	}
}

// nominationRoundsObservations returns the number of observations and their sum
// for the workload of setupAdmittedMetricTest.
func nominationRoundsObservations(t *testing.T) (uint64, float64) {
	t.Helper()
	observer, err := metrics.MultiKueueWorkloadNominationRounds.GetMetricWithLabelValues("q1", config.MultiKueueDispatcherModeAllAtOnce, roletracker.RoleStandalone)
	if err != nil {
		t.Fatalf("getting the nomination rounds histogram: %v", err)
	}
	var m dto.Metric
	if err := observer.(prometheus.Metric).Write(&m); err != nil {
		t.Fatalf("writing the nomination rounds histogram: %v", err)
	}
	return m.GetHistogram().GetSampleCount(), m.GetHistogram().GetSampleSum()
}

func TestMultiKueueWorkloadNominationRoundsMetric(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.WorkloadIdentifierAnnotations, false)

	cases := map[string]struct {
		// nominations are the successive values of status.nominatedClusterNames
		// seen by update events before the workload is admitted.
		nominations [][]string
		// recreatedAt is the index in nominations from which the workload has a new
		// UID, as when it is deleted and created again under the same name and the
		// informer reports that as one update.
		recreatedAt int
		deleted     bool
		wantCount   uint64
		wantSum     float64
	}{
		"single round": {
			nominations: [][]string{nil, {"worker1"}},
			wantCount:   1,
			wantSum:     1,
		},
		"each change of the nominated clusters opens a round": {
			nominations: [][]string{nil, {"worker1"}, {"worker1", "worker2"}, {"worker1", "worker2", "worker3"}},
			wantCount:   1,
			wantSum:     3,
		},
		"reordering the same clusters does not open a round": {
			nominations: [][]string{nil, {"worker1", "worker2"}, {"worker2", "worker1"}},
			wantCount:   1,
			wantSum:     1,
		},
		"clearing the nominations does not open a round": {
			nominations: [][]string{nil, {"worker1"}, nil},
			wantCount:   1,
			wantSum:     1,
		},
		"no rounds are known, as after a manager restart": {
			wantCount: 0,
		},
		"rounds of a workload created again under the same name are dropped": {
			nominations: [][]string{nil, {"worker1"}, {"worker1", "worker2"}, {"worker1"}},
			recreatedAt: 3,
			wantCount:   1,
			wantSum:     1,
		},
		"rounds of a deleted workload are dropped": {
			nominations: [][]string{nil, {"worker1"}},
			deleted:     true,
			wantCount:   0,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			metrics.MultiKueueWorkloadNominationRounds.Reset()
			t.Cleanup(metrics.MultiKueueWorkloadNominationRounds.Reset)

			ctx, _ := utiltesting.ContextWithLog(t)
			reconciler := setupAdmittedMetricTest(ctx, t, kueue.CheckStatePending)
			wlBuilder := utiltestingapi.MakeWorkload("wl1", TestNamespace)
			uidAt := func(i int) types.UID {
				if tc.recreatedAt > 0 && i >= tc.recreatedAt {
					return "recreated"
				}
				return "original"
			}
			for i := 1; i < len(tc.nominations); i++ {
				reconciler.Update(event.UpdateEvent{
					ObjectOld: wlBuilder.Clone().UID(uidAt(i - 1)).NominatedClusterNames(tc.nominations[i-1]...).Obj(),
					ObjectNew: wlBuilder.Clone().UID(uidAt(i)).NominatedClusterNames(tc.nominations[i]...).Obj(),
				})
			}
			if tc.deleted {
				reconciler.Delete(event.DeleteEvent{Object: wlBuilder.Clone().Obj(), DeleteStateUnknown: true})
			}

			// The first reconcile admits the workload; the second one must not observe it again.
			req := reconcile.Request{Name: "wl1", Namespace: TestNamespace}
			for i := range 2 {
				if _, err := reconciler.Reconcile(ctx, req); err != nil {
					t.Fatalf("unexpected error on reconcile %d: %v", i+1, err)
				}
				gotCount, gotSum := nominationRoundsObservations(t)
				if gotCount != tc.wantCount || gotSum != tc.wantSum {
					t.Errorf("after reconcile %d: want %d observations with sum %v, got %d with sum %v", i+1, tc.wantCount, tc.wantSum, gotCount, gotSum)
				}
			}
			// The admission or the delete event drops the in-memory count, so nothing is left behind.
			if n := reconciler.nominationRounds.Len(); n != 0 {
				t.Errorf("want no tracked nomination rounds after the workload is admitted or deleted, got %d", n)
			}
		})
	}
}

func TestMultiKueueWorkloadNominationRoundsReadmission(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.WorkloadIdentifierAnnotations, false)
	metrics.MultiKueueWorkloadNominationRounds.Reset()
	t.Cleanup(metrics.MultiKueueWorkloadNominationRounds.Reset)

	ctx, _ := utiltesting.ContextWithLog(t)
	reconciler := setupAdmittedMetricTest(ctx, t, kueue.CheckStatePending)
	wlBuilder := utiltestingapi.MakeWorkload("wl1", TestNamespace)
	req := reconcile.Request{Name: "wl1", Namespace: TestNamespace}

	// Each admission follows one nomination round, so the second admission must
	// not report the round of the first one.
	for admission := uint64(1); admission <= 2; admission++ {
		if admission > 1 {
			wl := &kueue.Workload{}
			if err := reconciler.client.Get(ctx, client.ObjectKey{Name: "wl1", Namespace: TestNamespace}, wl); err != nil {
				t.Fatalf("getting the workload: %v", err)
			}
			wl.Status.AdmissionChecks[0].State = kueue.CheckStatePending
			if err := reconciler.client.Status().Update(ctx, wl); err != nil {
				t.Fatalf("resetting the admission check: %v", err)
			}
		}
		reconciler.Update(event.UpdateEvent{
			ObjectOld: wlBuilder.Clone().Obj(),
			ObjectNew: wlBuilder.Clone().NominatedClusterNames("worker1").Obj(),
		})

		// The first reconcile admits the workload; the second one must not observe it again.
		for i := range 2 {
			if _, err := reconciler.Reconcile(ctx, req); err != nil {
				t.Fatalf("admission %d: unexpected error on reconcile %d: %v", admission, i+1, err)
			}
			gotCount, gotSum := nominationRoundsObservations(t)
			if gotCount != admission || gotSum != float64(admission) {
				t.Errorf("admission %d, after reconcile %d: want %d observations with sum %d, got %d with sum %v", admission, i+1, admission, admission, gotCount, gotSum)
			}
		}
		if n := reconciler.nominationRounds.Len(); n != 0 {
			t.Errorf("admission %d: want no tracked nomination rounds after the admission, got %d", admission, n)
		}
	}
}

type createCall struct {
	cluster string
	obj     *kueue.Workload
}

func TestNominateAndSynchronizeWorkers_MoreCases(t *testing.T) {
	const externalMultiKueueDispatcherController = "external.com/mk-dispatcher"

	remoteNames := make([]string, 9)
	for i := range 9 {
		remoteNames[i] = fmt.Sprintf("remote%d", i+1)
	}
	remotes := make(map[string]*kueue.Workload, len(remoteNames))
	for _, name := range remoteNames {
		remotes[name] = nil // initially no workloads on remotes
	}
	now := time.Now()

	tests := map[string]struct {
		dispatcherMode            string
		remotes                   map[string]*kueue.Workload
		unavailableClusters       []string
		nominatedWorkers          []string
		localClusterName          *string
		cond                      *metav1.Condition
		createErr                 error
		wantCreated               []string
		wantErr                   bool
		wantNominatedClusterNames []string // if non-nil, asserts NominatedClusterNames after reconcile
	}{
		"AllClusters: clone to all remotes, nominates all": {
			dispatcherMode:            config.MultiKueueDispatcherModeAllAtOnce,
			remotes:                   map[string]*kueue.Workload{remoteNames[0]: nil, remoteNames[1]: nil},
			wantCreated:               []string{remoteNames[0], remoteNames[1]},
			wantNominatedClusterNames: []string{remoteNames[0], remoteNames[1]}, // stored sorted after patch
		},
		"AllClusters: workloads already created on remotes, do not create again": {
			dispatcherMode: config.MultiKueueDispatcherModeAllAtOnce,
			remotes:        map[string]*kueue.Workload{remoteNames[0]: {}, remoteNames[1]: {}},
			wantCreated:    nil,
		},
		"AllClusters: nominate all workers when called directly with ClusterName set": {
			dispatcherMode:            config.MultiKueueDispatcherModeAllAtOnce,
			remotes:                   map[string]*kueue.Workload{remoteNames[0]: nil, remoteNames[1]: nil},
			localClusterName:          new(remoteNames[0]),
			wantCreated:               []string{remoteNames[0], remoteNames[1]},
			wantNominatedClusterNames: []string{remoteNames[0], remoteNames[1]},
		},
		"AllClusters: same set in reversed order does not trigger unnecessary patch": {
			dispatcherMode:            config.MultiKueueDispatcherModeAllAtOnce,
			remotes:                   map[string]*kueue.Workload{remoteNames[0]: {}, remoteNames[1]: {}},
			nominatedWorkers:          []string{remoteNames[1], remoteNames[0]}, // reversed (not sorted)
			wantCreated:               nil,
			wantNominatedClusterNames: []string{remoteNames[1], remoteNames[0]}, // unchanged: set is equal, so no patch
		},
		"AllClusters: retry while no cluster is connected": {
			dispatcherMode:      config.MultiKueueDispatcherModeAllAtOnce,
			remotes:             map[string]*kueue.Workload{},
			unavailableClusters: []string{remoteNames[0]},
			wantCreated:         nil,
			wantErr:             true,
		},
		"AllClusters: nominate only the connected clusters when some are connected": {
			dispatcherMode:            config.MultiKueueDispatcherModeAllAtOnce,
			remotes:                   map[string]*kueue.Workload{remoteNames[1]: nil},
			unavailableClusters:       []string{remoteNames[0]},
			wantCreated:               []string{remoteNames[1]},
			wantNominatedClusterNames: []string{remoteNames[1]},
		},
		// Incremental dispatcher tests were moved to a separate file.
		"External controller: no nominated workers, nothing created": {
			dispatcherMode: externalMultiKueueDispatcherController,
			remotes:        remotes,
			wantCreated:    nil,
		},
		"External controller: nominate remote1 and remote6": {
			dispatcherMode:   externalMultiKueueDispatcherController,
			remotes:          remotes,
			nominatedWorkers: []string{remoteNames[0], remoteNames[5]},
			wantCreated:      []string{remoteNames[0], remoteNames[5]},
		},
		"External controller: nominate all remotes at once": {
			dispatcherMode:   externalMultiKueueDispatcherController,
			remotes:          remotes,
			nominatedWorkers: remoteNames,
			wantCreated:      remoteNames,
		},
		"External controller: nominated worker cluster not yet connected": {
			dispatcherMode:            externalMultiKueueDispatcherController,
			remotes:                   map[string]*kueue.Workload{remoteNames[0]: nil},
			nominatedWorkers:          []string{remoteNames[0], remoteNames[1]},
			wantCreated:               []string{remoteNames[0]},
			wantErr:                   true,
			wantNominatedClusterNames: []string{remoteNames[0], remoteNames[1]},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fakeClock := testingclock.NewFakeClock(now)

			local := &kueue.Workload{
				Name: "wl", Namespace: "ns",
				Status: kueue.WorkloadStatus{
					Conditions:            make([]metav1.Condition, 0, 1),
					NominatedClusterNames: tt.nominatedWorkers,
					ClusterName:           tt.localClusterName,
				},
			}

			var created []createCall
			makeFakeCreate := func(origin string) func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				return func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					created = append(created, createCall{
						cluster: origin,
						obj:     obj.(*kueue.Workload),
					})
					return c.Create(ctx, obj, opts...)
				}
			}
			objs := []client.Object{local}
			wlClientBuilder := utiltesting.NewClientBuilder().WithObjects(objs...).WithStatusSubresource(objs...)

			remoteClientBuilders := make(map[string]*fake.ClientBuilder, len(tt.remotes))
			for remote := range tt.remotes {
				remoteClientBuilders[remote] = utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
					Create: makeFakeCreate(remote),
				},
				)
			}
			remoteClients := make(map[string]*remoteClient, len(tt.remotes))
			for remote, builder := range remoteClientBuilders {
				rc := &remoteClient{client: NewNeverCachingClient(builder.Build()), origin: remote}
				rc.connState.markDisconnected(time.Now())
				remoteClients[remote] = rc
			}

			if tt.cond != nil {
				local.Status.Conditions = append(local.Status.Conditions, *tt.cond)
			}
			group := &wlGroup{
				local:               local,
				remotes:             tt.remotes,
				remoteClients:       remoteClients,
				unavailableClusters: tt.unavailableClusters,
				acName:              "ac1",
			}

			wlRec := &wlReconciler{
				clock:          fakeClock,
				dispatcherName: tt.dispatcherMode,
				client:         wlClientBuilder.Build(),
			}

			ctx, _ := utiltesting.ContextWithLog(t)
			err := wlRec.nominateAndSynchronizeWorkers(ctx, group)
			if (err != nil) != tt.wantErr {
				t.Errorf("expected error: %v, got: %v", tt.wantErr, err)
			}

			var gotCreated []string
			for _, c := range created {
				gotCreated = append(gotCreated, c.cluster)
			}
			if diff := cmp.Diff(tt.wantCreated, gotCreated, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
				t.Errorf("unexpected created remotes (-want/+got):\n%s", diff)
			}
			if tt.wantNominatedClusterNames != nil {
				if diff := cmp.Diff(tt.wantNominatedClusterNames, local.Status.NominatedClusterNames); diff != "" {
					t.Errorf("unexpected NominatedClusterNames (-want/+got):\n%s", diff)
				}
			}
		})
	}
}

func TestConfigHandlerUpdate(t *testing.T) {
	cases := map[string]struct {
		admissionChecks   []kueue.AdmissionCheck
		workloads         []kueue.Workload
		oldConfig         *kueue.MultiKueueConfig
		newConfig         *kueue.MultiKueueConfig
		expectedQueuedWLs []string
	}{
		"clusters unchanged - no workloads queued": {
			admissionChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
			},
			oldConfig:         utiltestingapi.MakeMultiKueueConfig("config1").Clusters("cluster1", "cluster2").Obj(),
			newConfig:         utiltestingapi.MakeMultiKueueConfig("config1").Clusters("cluster1", "cluster2").Obj(),
			expectedQueuedWLs: nil, // No workloads should be queued
		},
		"clusters changed - workloads queued": {
			admissionChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl2", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStateReady}).
					Obj(),
			},
			oldConfig:         utiltestingapi.MakeMultiKueueConfig("config1").Clusters("cluster1").Obj(),
			newConfig:         utiltestingapi.MakeMultiKueueConfig("config1").Clusters("cluster1", "cluster2").Obj(),
			expectedQueuedWLs: []string{"wl1", "wl2"}, // Both workloads should be queued
		},
		"multiple configs - only affected workloads queued": {
			admissionChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Obj(),
				*utiltestingapi.MakeAdmissionCheck("ac2").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "other-config").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl2", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac2", State: kueue.CheckStatePending}).
					Obj(),
			},
			oldConfig:         utiltestingapi.MakeMultiKueueConfig("config1").Clusters("cluster1").Obj(),
			newConfig:         utiltestingapi.MakeMultiKueueConfig("config1").Clusters("cluster1", "cluster2").Obj(),
			expectedQueuedWLs: []string{"wl1"}, // Only wl1 uses config1, wl2 uses other-config
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			clientBuilder := getClientBuilder(ctx)

			for i := range tc.admissionChecks {
				clientBuilder = clientBuilder.WithObjects(&tc.admissionChecks[i])
			}
			for i := range tc.workloads {
				clientBuilder = clientBuilder.WithObjects(&tc.workloads[i])
			}

			fakeClient := clientBuilder.Build()
			handler := configHandler(fakeClient)
			mockQ := &utiltesting.MockTypedRateLimitingInterface{}

			updateEvent := event.UpdateEvent{
				ObjectOld: tc.oldConfig,
				ObjectNew: tc.newConfig,
			}

			handler.Update(ctx, updateEvent, mockQ)

			var actualQueuedWLs []string
			for _, req := range mockQ.Items {
				actualQueuedWLs = append(actualQueuedWLs, req.Name)
			}

			if diff := cmp.Diff(tc.expectedQueuedWLs, actualQueuedWLs, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
				t.Errorf("unexpected queued workloads (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestAdmissionCheckHandlerCreate(t *testing.T) {
	cases := map[string]struct {
		admissionCheck    *kueue.AdmissionCheck
		isInInitialList   bool
		workloads         []kueue.Workload
		expectedQueuedWLs []string
		wantPriorities    []int
	}{
		"multikueue admission check - workloads queued": {
			admissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl2", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac2", State: kueue.CheckStatePending}).
					Obj(),
			},
			expectedQueuedWLs: []string{"wl1"},
			wantPriorities:    []int{0},
		},
		"multikueue admission check in the initial list - workloads queued at low priority": {
			admissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
			isInInitialList: true,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
			},
			expectedQueuedWLs: []string{"wl1"},
			wantPriorities:    []int{handler.LowPriority},
		},
		"non-multikueue admission check - ignored": {
			admissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName("test-controller").
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			clientBuilder := getClientBuilder(ctx)

			for i := range tc.workloads {
				clientBuilder = clientBuilder.WithObjects(&tc.workloads[i])
			}

			fakeClient := clientBuilder.Build()
			handler := admissionCheckHandler(fakeClient)
			mockQ := &utiltesting.MockPriorityQueue{}

			createEvent := event.CreateEvent{Object: tc.admissionCheck, IsInInitialList: tc.isInInitialList}
			handler.Create(ctx, createEvent, mockQ)

			var actualQueuedWLs []string
			for _, req := range mockQ.Items {
				actualQueuedWLs = append(actualQueuedWLs, req.Name)
			}

			if diff := cmp.Diff(tc.expectedQueuedWLs, actualQueuedWLs, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
				t.Errorf("unexpected queued workloads (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantPriorities, mockQ.Priorities); diff != "" {
				t.Errorf("unexpected priorities of the queued workloads (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestAdmissionCheckHandlerUpdate(t *testing.T) {
	cases := map[string]struct {
		admissionChecks   []kueue.AdmissionCheck
		workloads         []kueue.Workload
		oldAdmissionCheck *kueue.AdmissionCheck
		newAdmissionCheck *kueue.AdmissionCheck
		expectedQueuedWLs []string
	}{
		"config reference unchanged - no workloads queued": {
			admissionChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
			},
			oldAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
			newAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
		},
		"config reference changed - workloads queued": {
			admissionChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
			},
			oldAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
			newAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config2").
				Obj(),
			expectedQueuedWLs: []string{"wl1"},
		},
		"nil parameters to valid config reference - workloads queued": {
			admissionChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
			},
			oldAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Obj(),
			newAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
			expectedQueuedWLs: []string{"wl1"},
		},
		"valid config reference to nil parameters - workloads queued": {
			admissionChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
			},
			oldAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
			newAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Obj(),
			expectedQueuedWLs: []string{"wl1"},
		},
		"invalid config references unchanged - no workloads queued": {
			admissionChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters("other.group", "OtherKind", "config1").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
			},
			oldAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters("other.group", "OtherKind", "config1").
				Obj(),
			newAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters("other.group", "OtherKind", "config2").
				Obj(),
		},
		"unrelated admission check update - no workloads queued": {
			admissionChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
			},
			oldAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
			newAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Generation(1).
				Obj(),
		},
		"multiple workloads using the same admission check - all queued": {
			admissionChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl2", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStateReady}).
					Obj(),
			},
			oldAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
			newAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config2").
				Obj(),
			expectedQueuedWLs: []string{"wl1", "wl2"},
		},
		"multiple admission checks - only affected workloads queued": {
			admissionChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config2").
					Obj(),
				*utiltestingapi.MakeAdmissionCheck("ac2").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "other-config").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl2", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac2", State: kueue.CheckStatePending}).
					Obj(),
			},
			oldAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
			newAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName(kueue.MultiKueueControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config2").
				Obj(),
			expectedQueuedWLs: []string{"wl1"},
		},
		"non-multikueue admission check - ignored": {
			admissionChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName("test-controller").
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
					Obj(),
			},
			oldAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName("test-controller").
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
				Obj(),
			newAdmissionCheck: utiltestingapi.MakeAdmissionCheck("ac1").
				ControllerName("test-controller").
				Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config2").
				Obj(),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			clientBuilder := getClientBuilder(ctx)

			for i := range tc.admissionChecks {
				clientBuilder = clientBuilder.WithObjects(&tc.admissionChecks[i])
			}
			for i := range tc.workloads {
				clientBuilder = clientBuilder.WithObjects(&tc.workloads[i])
			}

			fakeClient := clientBuilder.Build()
			handler := admissionCheckHandler(fakeClient)
			mockQ := &utiltesting.MockTypedRateLimitingInterface{}

			updateEvent := event.UpdateEvent{
				ObjectOld: tc.oldAdmissionCheck,
				ObjectNew: tc.newAdmissionCheck,
			}

			handler.Update(ctx, updateEvent, mockQ)

			var actualQueuedWLs []string
			for _, req := range mockQ.Items {
				actualQueuedWLs = append(actualQueuedWLs, req.Name)
			}

			if diff := cmp.Diff(tc.expectedQueuedWLs, actualQueuedWLs, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
				t.Errorf("unexpected queued workloads (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestConfigHandlerDelete(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)

	admissionCheck := utiltestingapi.MakeAdmissionCheck("ac1").
		ControllerName(kueue.MultiKueueControllerName).
		Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
		Obj()

	workload := utiltestingapi.MakeWorkload("wl1", TestNamespace).
		AdmissionCheck(kueue.AdmissionCheckState{Name: "ac1", State: kueue.CheckStatePending}).
		Obj()

	clientBuilder := getClientBuilder(ctx)
	clientBuilder = clientBuilder.WithObjects(admissionCheck, workload)
	fakeClient := clientBuilder.Build()

	handler := configHandler(fakeClient)
	mockQ := &utiltesting.MockTypedRateLimitingInterface{}

	config := utiltestingapi.MakeMultiKueueConfig("config1").Clusters("cluster1").Obj()
	deleteEvent := event.DeleteEvent{
		Object: config,
	}

	handler.Delete(ctx, deleteEvent, mockQ)

	if len(mockQ.Items) != 1 {
		t.Errorf("expected 1 workload to be queued, got %d", len(mockQ.Items))
	}
	if mockQ.Items[0].Name != "wl1" {
		t.Errorf("expected workload wl1 to be queued, got %s", mockQ.Items[0].Name)
	}
}

func TestLocalJobHandlerUpdate(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lwsGVK := leaderworkersetv1.SchemeGroupVersion.WithKind("LeaderWorkerSet")
	baseWl := utiltestingapi.MakeWorkload("wl", TestNamespace).
		OwnerReference(lwsGVK, "lws1", "lws1-uid")

	cases := map[string]struct {
		workloads         []kueue.Workload
		oldGeneration     int64
		expectedQueuedWLs []string
	}{
		"spec unchanged - no workloads queued": {
			workloads: []kueue.Workload{
				*baseWl.Clone().Name("wl1").ClusterName("worker1").Obj(),
			},
			oldGeneration: 2,
		},
		"spec changed - one workload queued per worker": {
			workloads: []kueue.Workload{
				*baseWl.Clone().Name("wl1").ClusterName("worker1").Obj(),
				*baseWl.Clone().Name("wl2").ClusterName("worker1").Obj(),
				*baseWl.Clone().Name("wl3").ClusterName("worker2").Obj(),
			},
			oldGeneration:     1,
			expectedQueuedWLs: []string{"wl1", "wl3"},
		},
		"spec changed - workloads not on a worker are not queued": {
			workloads: []kueue.Workload{
				*baseWl.Clone().Name("wl1").Obj(),
			},
			oldGeneration: 1,
		},
		"spec changed - finished workloads are not queued": {
			workloads: []kueue.Workload{
				*baseWl.Clone().Name("wl1").ClusterName("worker1").Finished().Obj(),
				*baseWl.Clone().Name("wl2").ClusterName("worker1").Obj(),
			},
			oldGeneration:     1,
			expectedQueuedWLs: []string{"wl2"},
		},
		"spec changed - evicted workloads are not queued": {
			workloads: []kueue.Workload{
				*baseWl.Clone().Name("wl1").ClusterName("worker1").EvictedAt(now).Obj(),
				*baseWl.Clone().Name("wl2").ClusterName("worker1").Obj(),
			},
			oldGeneration:     1,
			expectedQueuedWLs: []string{"wl2"},
		},
		"spec changed - deleted workloads are not queued": {
			workloads: []kueue.Workload{
				*baseWl.Clone().Name("wl1").ClusterName("worker1").
					Finalizers(kueue.ResourceInUseFinalizerName).
					DeletionTimestamp(now).
					Obj(),
				*baseWl.Clone().Name("wl2").ClusterName("worker1").Obj(),
			},
			oldGeneration:     1,
			expectedQueuedWLs: []string{"wl2"},
		},
		"spec changed - workloads of other jobs are not queued": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", TestNamespace).
					OwnerReference(lwsGVK, "lws2", "lws2-uid").
					ClusterName("worker1").
					Obj(),
			},
			oldGeneration: 1,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			clientBuilder := getClientBuilder(ctx)
			if err := jobframework.SetupWorkloadOwnerIndex(ctx, utiltesting.AsIndexer(clientBuilder), lwsGVK); err != nil {
				t.Fatalf("Setting up the workload owner index: %v", err)
			}
			for i := range tc.workloads {
				clientBuilder = clientBuilder.WithObjects(&tc.workloads[i])
			}

			handler := &localJobHandler{client: clientBuilder.Build(), gvk: lwsGVK, eventsBatchPeriod: time.Second}
			mockQ := &utiltesting.MockTypedRateLimitingInterface{}

			oldLWS := testingleaderworkerset.MakeLeaderWorkerSet("lws1", TestNamespace).Obj()
			oldLWS.Generation = tc.oldGeneration
			newLWS := oldLWS.DeepCopy()
			newLWS.Generation = 2

			handler.Update(ctx, event.UpdateEvent{ObjectOld: oldLWS, ObjectNew: newLWS}, mockQ)

			var actualQueuedWLs []string
			for _, req := range mockQ.Items {
				actualQueuedWLs = append(actualQueuedWLs, req.Name)
			}

			if diff := cmp.Diff(tc.expectedQueuedWLs, actualQueuedWLs, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
				t.Errorf("unexpected queued workloads (-want/+got):\n%s", diff)
			}
		})
	}
}

type deferredSyncStubAdapter struct {
	deferred bool
	syncErr  error
}

var _ jobframework.MultiKueueAdapter = (*deferredSyncStubAdapter)(nil)

func (s *deferredSyncStubAdapter) SyncJob(_ context.Context, _, _ client.Client, _ types.NamespacedName, _, _ string) (bool, error) {
	return s.deferred, s.syncErr
}
func (s *deferredSyncStubAdapter) DeleteRemoteObject(_ context.Context, _, _ client.Client, _ types.NamespacedName) error {
	return nil
}
func (s *deferredSyncStubAdapter) IsJobManagedByKueue(_ context.Context, _ client.Client, _ types.NamespacedName) (bool, string, error) {
	return true, "", nil
}
func (s *deferredSyncStubAdapter) GVK() schema.GroupVersionKind {
	return batchv1.SchemeGroupVersion.WithKind("Job")
}

// TestReconcileGroup_SyncDeferred_ShortRequeue is a regression test for
// https://github.com/kubernetes-sigs/kueue/issues/11115.
//
// When the manager has just admitted a workload and the worker has just
// admitted its remote copy, the MultiKueue Job adapter's SyncJob may run
// while the local manager Job is still suspended. In that case SyncJob
// declines to propagate the remote Job's Status.Active and reports
// deferred=true. The caller (reconcileGroup step 6) must honor that signal
// and schedule a short re-reconcile — otherwise the next reconcile is
// workerLostTimeout away and the manager Job's Status.Active never catches
// up within any reasonable test or operator observation window.
func TestReconcileGroup_SyncDeferred_ShortRequeue(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	now := time.Now()
	fakeClock := testingclock.NewFakeClock(now)

	const (
		acName     = kueue.AdmissionCheckReference("ac1")
		workerName = "worker1"
	)

	// Local manager workload: admitted on worker1, AC=Ready, no Evicted condition.
	local := utiltestingapi.MakeWorkload("wl1", TestNamespace).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq1").Obj(), now).
		AdmittedAt(true, now).
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:               acName,
			State:              kueue.CheckStateReady,
			LastTransitionTime: metav1.NewTime(now),
		}).
		ClusterName(workerName).
		Obj()

	// Remote workload on worker1: WorkloadAdmitted=True.
	remote := utiltestingapi.MakeWorkload("wl1", TestNamespace).
		Condition(metav1.Condition{
			Type:               kueue.WorkloadAdmitted,
			Status:             metav1.ConditionTrue,
			Reason:             "Admitted",
			LastTransitionTime: metav1.NewTime(now),
		}).
		Obj()

	managerBuilder := getClientBuilder(ctx)
	managerBuilder = managerBuilder.WithObjects(local).WithStatusSubresource(local)
	managerClient := managerBuilder.Build()

	workerBuilder := getClientBuilder(ctx)
	workerBuilder = workerBuilder.WithObjects(remote).WithStatusSubresource(remote)
	workerClient := NewNeverCachingClient(workerBuilder.Build())

	group := &wlGroup{
		local:       local,
		localClient: managerClient,
		remotes:     map[string]*kueue.Workload{workerName: remote},
		remoteClients: map[string]*remoteClient{
			workerName: {client: workerClient, origin: defaultOrigin},
		},
		acName:        acName,
		jobAdapter:    &deferredSyncStubAdapter{deferred: true},
		controllerKey: types.NamespacedName{Name: "job1", Namespace: TestNamespace},
	}

	reconciler := &wlReconciler{
		client:            managerClient,
		clock:             fakeClock,
		origin:            defaultOrigin,
		workerLostTimeout: defaultWorkerLostTimeout,
		recorder:          &utiltesting.EventRecorder{},
		dispatcherName:    config.MultiKueueDispatcherModeAllAtOnce,
	}

	gotResult, gotErr := reconciler.reconcileGroup(ctx, group)
	if gotErr != nil {
		t.Fatalf("reconcileGroup returned unexpected error: %v", gotErr)
	}

	// Without the fix the requeue would be workerLostTimeout (5 minutes); with
	// the deferred sync it must be the short syncDeferredRequeueAfter.
	if gotResult.RequeueAfter != syncDeferredRequeueAfter {
		t.Fatalf("reconcileGroup result has RequeueAfter=%v; want %v (sync was deferred)",
			gotResult.RequeueAfter, syncDeferredRequeueAfter)
	}
}
