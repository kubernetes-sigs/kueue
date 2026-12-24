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

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/managedfields"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	clientgoapplyconfigurations "k8s.io/client-go/applyconfigurations"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/retry"
	"k8s.io/component-base/featuregate"
	"k8s.io/component-base/metrics/testutil"
	"k8s.io/klog/v2/ktesting"
	testingclock "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/scheduler/flavorassigner"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/limits"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	"sigs.k8s.io/kueue/pkg/util/limitrange"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/util/routine"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const (
	queueingTimeout = time.Second
)

var cmpDump = cmp.Options{
	cmpopts.SortSlices(func(a, b string) bool { return a < b }),
	// Queue dumps have no defined order: DumpInadmissible iterates a map, DumpActive
	// walks the heap. Sort so cases with several workloads per ClusterQueue are stable.
	cmpopts.SortSlices(func(a, b workload.Reference) bool { return a < b }),
}

// EquateEmpty only applies to slices and maps. Check the type without a
// reflected filter call for every scalar field in a Workload.
var cmpEquateEmpty = cmp.FilterPath(func(p cmp.Path) bool {
	t := p.Last().Type()
	return t != nil && (t.Kind() == reflect.Slice || t.Kind() == reflect.Map)
}, cmpopts.EquateEmpty())

// sortWorkloadConditions sorts caller-owned copies before comparison, avoiding
// a reflection-based SortSlices filter on every field of each Workload.
func sortWorkloadConditions(workloads []kueue.Workload) {
	for i := range workloads {
		slices.SortStableFunc(workloads[i].Status.Conditions, func(a, b metav1.Condition) int {
			return strings.Compare(a.Type, b.Type)
		})
	}
}

func newSchedulerClientBuilder() *fake.ClientBuilder {
	// The managed-fields tracker rebuilds its RESTMapper from the entire scheme
	// on writes. Register only the APIs these tests use, in a fresh scheme for
	// each client, to keep both mapper construction and test state isolated.
	scheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(resourcev1.AddToScheme(scheme))
	utilruntime.Must(kueue.AddToScheme(scheme))
	utilruntime.Must(kueuealpha.AddToScheme(scheme))
	return utiltesting.NewClientBuilderWithScheme(scheme).
		// These are the fake client's default converters. Reuse the read-only
		// client-go scheme instead of registering it again for each Build call.
		WithTypeConverters(clientgoapplyconfigurations.NewTypeConverter(clientgoscheme.Scheme), managedfields.NewDeducedTypeConverter())
}

// scheduleTestCase is the shared case definition for the core scheduling tests
// (TestSchedule, TestScheduleForFairSharing, TestScheduleConcurrentAdmission). Each
// test sets only the fields it needs; unused fields keep their zero value.
type scheduleTestCase struct {
	// Features
	featureGates map[featuregate.Feature]bool

	enableFairSharing bool
	// fairSharingStrategies are the preemption strategies of Fair Sharing, the
	// default ones if empty.
	fairSharingStrategies []config.PreemptionStrategy
	// refillBudget overrides the scheduler's refill budget when set; zero is
	// a valid override (refill enabled but inert).
	refillBudget *int

	workloads      []kueue.Workload
	objects        []client.Object
	admissionError error

	additionalResourceFlavors []kueue.ResourceFlavor
	topologies                []kueue.Topology
	nodes                     []corev1.Node

	// additional*Queues can hold any extra queues needed by the tc
	additionalClusterQueues []kueue.ClusterQueue
	additionalLocalQueues   []kueue.LocalQueue

	cohorts []kueue.Cohort

	// wantAssignments is a summary of all the admissions in the cache after this cycle.
	wantAssignments map[workload.Reference]kueue.Admission
	// wantWorkloads is the subset of workloads that got admitted in this cycle.
	wantWorkloads []kueue.Workload
	// workload version to compensate for the difference between use of Apply and Merge patch in FakeClient
	wantWorkloadUseMergePatch []kueue.Workload
	// wantLeft is the workload keys that are left in the queues after this cycle.
	wantLeft map[kueue.ClusterQueueReference][]workload.Reference
	// wantInadmissibleLeft is the workload keys that are left in the inadmissible state after this cycle.
	wantInadmissibleLeft map[kueue.ClusterQueueReference][]workload.Reference
	// wantEvents ignored if empty, the Message is ignored (it contains the duration)
	wantEvents []utiltesting.EventRecord
	// eventCmpOpts are the cmp options to compare recorded events.
	eventCmpOpts cmp.Options

	wantSkippedPreemptions map[string]int

	// wantPreemptionTargetRecomputations is a map of (cluster_queue, result) -> expected counter value
	// for the preemption_target_recomputations_total metric.
	wantPreemptionTargetRecomputations map[string]map[string]int
	// wantRefillStops is a map of (cluster_queue, reason) -> expected counter value
	// for the refill_stops_total metric.
	wantRefillStops map[string]map[string]int

	// recordedPreemptions are recorded in the PreemptionLimitTracker before the cycle.
	recordedPreemptions           []recordedPreemption
	wantClusterQueueRequeueDelays map[kueue.ClusterQueueReference]time.Duration
	wantCohortRequeueDelays       map[kueue.CohortReference]time.Duration
}

type recordedPreemption struct {
	at       time.Time
	consumed policy.ConsumedLimits
}

// scheduleTestConfig carries the per-suite fixtures and knobs shared by the core
// scheduling run procedure.
type scheduleTestConfig struct {
	queues          []kueue.LocalQueue
	clusterQueues   []kueue.ClusterQueue
	resourceFlavors []*kueue.ResourceFlavor
	fakeClock       *testingclock.FakeClock

	// schedulingTimeout overrides the scheduling context timeout. Defaults to queueingTimeout.
	schedulingTimeout time.Duration
	// unorderedWorkloads tolerates non-deterministic ordering of the resulting workload
	// list, as needed by concurrent admission where sibling order is not deterministic.
	unorderedWorkloads bool
}

func (s *Scheduler) scheduleIfReady(ctx context.Context) {
	if s.queues.HasReadyHeadsForTest() {
		s.schedule(ctx)
	}
}

// runScheduleTestCases runs the shared "build client → schedule → assert" procedure for
// the core scheduling tests, including the WorkloadRequestUseMergePatch on/off double run.
func runScheduleTestCases(t *testing.T, cfg scheduleTestConfig, cases map[string]scheduleTestCase) {
	t.Helper()

	scenarios := []map[featuregate.Feature]bool{
		{
			features.WorkloadRequestUseMergePatch:     false,
			features.UnadmittedWorkloadsObservability: false,
		},
		{
			features.WorkloadRequestUseMergePatch:     false,
			features.UnadmittedWorkloadsObservability: true,
		},
		{
			features.WorkloadRequestUseMergePatch:     true,
			features.UnadmittedWorkloadsObservability: false,
		},
		{
			features.WorkloadRequestUseMergePatch:     true,
			features.UnadmittedWorkloadsObservability: true,
		},
	}

	for name, tc := range cases {
		for _, scenario := range scenarios {
			t.Run(
				fmt.Sprintf("%s WorkloadRequestUseMergePatch:%t observability:%t", name, scenario[features.WorkloadRequestUseMergePatch], scenario[features.UnadmittedWorkloadsObservability]),
				func(t *testing.T) {
					features.SetFeatureGatesDuringTest(t, scenario)
					metrics.AdmissionCyclePreemptionSkips.Reset()
					metrics.PreemptionTargetRecomputationsTotal.Reset()
					metrics.RefillStopsTotal.Reset()
					if len(tc.featureGates) > 0 {
						features.SetFeatureGatesDuringTest(t, tc.featureGates)
					}

					ctx, log := utiltesting.ContextWithLog(t)

					var wantWorkloads []kueue.Workload
					if tc.wantWorkloads != nil {
						wantWorkloads = make([]kueue.Workload, len(tc.wantWorkloads))
						for i := range tc.wantWorkloads {
							wantWorkloads[i] = *tc.wantWorkloads[i].DeepCopy()
						}
						if !scenario[features.UnadmittedWorkloadsObservability] {
							utiltesting.AdjustWorkloadsForDisabledObservabilityInScheduler(wantWorkloads)
						}
					}

					var wantWorkloadUseMergePatch []kueue.Workload
					if tc.wantWorkloadUseMergePatch != nil {
						wantWorkloadUseMergePatch = make([]kueue.Workload, len(tc.wantWorkloadUseMergePatch))
						for i := range tc.wantWorkloadUseMergePatch {
							wantWorkloadUseMergePatch[i] = *tc.wantWorkloadUseMergePatch[i].DeepCopy()
						}
						if !scenario[features.UnadmittedWorkloadsObservability] {
							utiltesting.AdjustWorkloadsForDisabledObservabilityInScheduler(wantWorkloadUseMergePatch)
						}
					}

					allQueues := append(cfg.queues, tc.additionalLocalQueues...)
					allClusterQueues := append(cfg.clusterQueues, tc.additionalClusterQueues...)

					clientBuilder := newSchedulerClientBuilder().
						WithLists(&kueue.WorkloadList{Items: tc.workloads}, &kueue.LocalQueueList{Items: allQueues}).
						WithObjects(append(
							[]client.Object{
								utiltesting.MakeNamespaceWrapper("default").Obj(),
								utiltesting.MakeNamespaceWrapper("eng-alpha").Label("dep", "eng").Obj(),
								utiltesting.MakeNamespaceWrapper("eng-beta").Label("dep", "eng").Obj(),
								utiltesting.MakeNamespaceWrapper("eng-gamma").Label("dep", "eng").Obj(),
								utiltesting.MakeNamespaceWrapper("sales").Label("dep", "sales").Obj(),
								utiltesting.MakeNamespaceWrapper("lend").Label("dep", "lend").Obj(),
							}, tc.objects...,
						)...).
						WithStatusSubresource(&kueue.Workload{}).
						WithInterceptorFuncs(interceptor.Funcs{
							SubResourcePatch: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
								if _, ok := obj.(*kueue.Workload); ok && subResourceName == "status" && tc.admissionError != nil {
									return tc.admissionError
								}
								return client.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
							},
							SubResourceApply: func(ctx context.Context, client client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
								if subResourceName == "status" && tc.admissionError != nil {
									return tc.admissionError
								}
								return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, client, subResourceName, applyConf, opts...)
							},
						})

					cl := clientBuilder.Build()
					recorder := &utiltesting.EventRecorder{}
					cqCache := schdcache.New(cl)
					qManager, requeuer := qcache.NewManagerForUnitTestsWithRequeuer(cl, cqCache)
					// Workloads are loaded into queues or clusterQueues as we add them.
					for _, q := range allQueues {
						if err := qManager.AddLocalQueue(ctx, &q); err != nil {
							t.Fatalf("Inserting queue %s/%s in manager: %v", q.Namespace, q.Name, err)
						}
					}
					for i := range cfg.resourceFlavors {
						cqCache.AddOrUpdateResourceFlavor(log, cfg.resourceFlavors[i])
					}
					for i := range tc.additionalResourceFlavors {
						cqCache.AddOrUpdateResourceFlavor(log, &tc.additionalResourceFlavors[i])
					}
					for i := range tc.topologies {
						cqCache.AddOrUpdateTopology(log, &tc.topologies[i])
					}
					for _, obj := range tc.objects {
						if pc, ok := obj.(*kueuealpha.PreemptionConfig); ok {
							cqCache.AddOrUpdatePreemptionConfig(pc.DeepCopy())
						}
					}
					for i := range tc.nodes {
						cqCache.TASCache().SyncNode(&tc.nodes[i])
					}
					for _, cq := range allClusterQueues {
						if err := cqCache.AddClusterQueue(ctx, &cq); err != nil {
							t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
						}
						if err := qManager.AddClusterQueue(ctx, &cq); err != nil {
							t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
						}
						if err := cl.Create(ctx, &cq); err != nil {
							t.Errorf("couldn't create the cluster queue: %v", err)
						}
					}

					for _, cohort := range tc.cohorts {
						if err := cqCache.AddOrUpdateCohort(&cohort); err != nil {
							t.Fatalf("Inserting Cohort %s in cache: %v", cohort.Name, err)
						}
					}

					var fairSharing *config.FairSharing
					if tc.enableFairSharing {
						fairSharing = &config.FairSharing{PreemptionStrategies: tc.fairSharingStrategies}
					}
					schedulerOpts := []Option{
						WithFairSharing(fairSharing), WithClock(t, cfg.fakeClock), WithPreemptionExpectations(preemptexpectations.New()),
					}
					if tc.refillBudget != nil {
						schedulerOpts = append(schedulerOpts, WithRefillBudget(*tc.refillBudget))
					}
					var limitObjs []*kueuealpha.PreemptionLimit
					for _, obj := range tc.objects {
						if limit, ok := obj.(*kueuealpha.PreemptionLimit); ok {
							limitObjs = append(limitObjs, limit)
						}
					}
					if features.Enabled(features.ConfigurablePreemptionLimits) || len(limitObjs) > 0 || len(tc.recordedPreemptions) > 0 {
						// Sync any PreemptionLimits configured in the test so FG-off cases also
						// exercise the scheduler's feature-gate guards against a populated tracker.
						tracker := limits.NewPreemptionLimitTracker()
						for _, limit := range limitObjs {
							tracker.Sync(limit)
						}
						for _, rec := range tc.recordedPreemptions {
							tracker.Record(rec.at, rec.consumed)
						}
						schedulerOpts = append(schedulerOpts, WithPreemptionLimitTracker(tracker))
					}
					scheduler := New(qManager, cqCache, cl, recorder, schedulerOpts...)
					wg := sync.WaitGroup{}
					scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
						func() { wg.Add(1) },
						func() { wg.Done() },
					))

					schedulingTimeout := cfg.schedulingTimeout
					if schedulingTimeout == 0 {
						schedulingTimeout = queueingTimeout
					}
					ctx, cancel := context.WithTimeout(ctx, schedulingTimeout)
					go qManager.CleanUpOnContext(ctx)
					defer cancel()

					rawSnapshots := make(map[*kueue.Workload]*kueue.Workload)
					for _, cq := range allClusterQueues {
						for _, info := range qManager.PendingWorkloadsInfo(kueue.ClusterQueueReference(cq.Name)) {
							rawSnapshots[info.Obj] = info.Obj.DeepCopy()
						}
					}
					scheduler.scheduleIfReady(ctx)
					wg.Wait()
					for raw, original := range rawSnapshots {
						if diff := cmp.Diff(original, raw); diff != "" {
							t.Errorf("scheduling mutated the queued API object (-before,+after): %s", diff)
						}
					}

					// Verify assignments in cache.
					gotAssignments := make(map[workload.Reference]kueue.Admission)
					snapshot, err := cqCache.Snapshot(ctx)
					if err != nil {
						t.Fatalf("unexpected error while building snapshot: %v", err)
					}
					for cqName, c := range snapshot.ClusterQueues() {
						for name, w := range c.Workloads {
							switch {
							case !workload.HasQuotaReservation(w.Obj):
								t.Errorf("Workload %s is not admitted by a clusterQueue, but it is found as member of clusterQueue %s in the cache", name, cqName)
							case w.Obj.Status.Admission.ClusterQueue != cqName:
								t.Errorf("Workload %s is admitted by clusterQueue %s, but it is found as member of clusterQueue %s in the cache", name, w.Obj.Status.Admission.ClusterQueue, cqName)
							default:
								gotAssignments[name] = *w.Obj.Status.Admission
							}
						}
					}

					gotWorkloads := &kueue.WorkloadList{}
					err = cl.List(ctx, gotWorkloads)
					if err != nil {
						t.Fatalf("Unexpected list workloads error: %v", err)
					}

					sortWorkloadConditions(wantWorkloads)
					sortWorkloadConditions(wantWorkloadUseMergePatch)
					sortWorkloadConditions(gotWorkloads.Items)
					workloadCmpOpts := cmp.Options{
						cmpEquateEmpty,
						cmpopts.IgnoreFields(kueue.AdmissionCheckState{}, "LastTransitionTime"),
						cmpopts.IgnoreFields(kueue.Workload{}, "ObjectMeta.ResourceVersion", "ObjectMeta.CreationTimestamp"),
					}
					if cfg.unorderedWorkloads {
						workloadCmpOpts = append(workloadCmpOpts, cmpopts.SortSlices(func(a, b kueue.Workload) bool { return a.Name < b.Name }))
					}

					if features.Enabled(features.WorkloadRequestUseMergePatch) && wantWorkloadUseMergePatch != nil {
						if diff := cmp.Diff(wantWorkloadUseMergePatch, gotWorkloads.Items, workloadCmpOpts); diff != "" {
							t.Errorf("Unexpected workloads (-want,+got):\n%s", diff)
						}
					} else {
						if diff := cmp.Diff(wantWorkloads, gotWorkloads.Items, workloadCmpOpts); diff != "" {
							t.Errorf("Unexpected workloads (-want,+got):\n%s", diff)
						}
					}

					if len(gotAssignments) == 0 {
						gotAssignments = nil
					}
					if diff := cmp.Diff(tc.wantAssignments, gotAssignments); diff != "" {
						t.Errorf("Unexpected assigned clusterQueues in cache (-want,+got):\n%s", diff)
					}

					qDump := qManager.Dump()
					if diff := cmp.Diff(tc.wantLeft, qDump, cmpDump...); diff != "" {
						t.Errorf("Unexpected elements left in the queue (-want,+got):\n%s", diff)
					}
					qDumpInadmissible := qManager.DumpInadmissible()
					if diff := cmp.Diff(tc.wantInadmissibleLeft, qDumpInadmissible, cmpDump...); diff != "" {
						t.Errorf("Unexpected elements left in inadmissible workloads (-want,+got):\n%s", diff)
					}
					if diff := cmp.Diff(tc.wantClusterQueueRequeueDelays, requeuer.ClusterQueueDelays(), cmpopts.EquateEmpty()); diff != "" {
						t.Errorf("Unexpected ClusterQueue requeue delays (-want,+got):\n%s", diff)
					}
					if diff := cmp.Diff(tc.wantCohortRequeueDelays, requeuer.CohortDelays(), cmpopts.EquateEmpty()); diff != "" {
						t.Errorf("Unexpected Cohort requeue delays (-want,+got):\n%s", diff)
					}
					// Every workload the cycle popped owes the queue an exit; only the
					// admitted ones keep their claim, until the cache hands them over.
					for cqName, keys := range qManager.DumpInflight() {
						for _, key := range keys {
							if _, admitted := gotAssignments[key]; !admitted {
								t.Errorf("Workload %s left an inflight claim on clusterQueue %s without being admitted", key, cqName)
							}
						}
					}

					if len(tc.wantEvents) > 0 {
						wantEvents := make([]utiltesting.EventRecord, len(tc.wantEvents))
						copy(wantEvents, tc.wantEvents)
						if !scenario[features.UnadmittedWorkloadsObservability] {
							utiltesting.AdjustEventsForDisabledObservabilityInScheduler(wantEvents)
						}
						if diff := cmp.Diff(wantEvents, recorder.RecordedEvents, tc.eventCmpOpts...); diff != "" {
							t.Errorf("unexpected events (-want/+got):\n%s", diff)
						}
					}

					for cqName, want := range tc.wantSkippedPreemptions {
						lvs := []string{cqName, roletracker.RoleStandalone}
						val, err := testutil.GetGaugeMetricValue(metrics.AdmissionCyclePreemptionSkips.WithLabelValues(lvs...))
						if err != nil {
							t.Fatalf("Couldn't get value for metric admission_cycle_preemption_skips for %q: %v", cqName, err)
						}
						if want != int(val) {
							t.Errorf("Counted %d skips for %q, want %d", int(val), cqName, want)
						}
					}

					for cqName, resultWants := range tc.wantPreemptionTargetRecomputations {
						for result, want := range resultWants {
							lvs := []string{cqName, result, roletracker.RoleStandalone}
							val, err := testutil.GetCounterMetricValue(metrics.PreemptionTargetRecomputationsTotal.WithLabelValues(lvs...))
							if err != nil {
								t.Fatalf("Couldn't get value for metric preemption_target_recomputations_total for cq=%q result=%q: %v", cqName, result, err)
							}
							if want != int(val) {
								t.Errorf("preemption_target_recomputations_total: cq=%q result=%q: got %d, want %d", cqName, result, int(val), want)
							}
						}
					}

					if tc.wantRefillStops != nil {
						expectedSeries := 0
						for _, reasonWants := range tc.wantRefillStops {
							expectedSeries += len(reasonWants)
						}
						if gotSeries := promtestutil.CollectAndCount(metrics.RefillStopsTotal); gotSeries != expectedSeries {
							t.Errorf("refill_stops_total series count: got %d, want %d", gotSeries, expectedSeries)
						}
						for cqName, reasonWants := range tc.wantRefillStops {
							for reason, want := range reasonWants {
								lvs := []string{cqName, reason, roletracker.RoleStandalone}
								val, err := testutil.GetCounterMetricValue(metrics.RefillStopsTotal.WithLabelValues(lvs...))
								if err != nil {
									t.Fatalf("Couldn't get value for metric refill_stops_total for cq=%q reason=%q: %v", cqName, reason, err)
								}
								if want != int(val) {
									t.Errorf("refill_stops_total: cq=%q reason=%q: got %d, want %d", cqName, reason, int(val), want)
								}
							}
						}
					}
				},
			)
		}
	}
}

func TestSchedule(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)
	ignoreEventMessageCmpOpts := cmp.Options{cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")}

	resourceFlavors := []*kueue.ResourceFlavor{
		utiltestingapi.MakeResourceFlavor("default").Obj(),
		utiltestingapi.MakeResourceFlavor("on-demand").Obj(),
		utiltestingapi.MakeResourceFlavor("spot").Obj(),
		utiltestingapi.MakeResourceFlavor("model-a").Obj(),
		utiltestingapi.MakeResourceFlavor("spot-tainted").
			Taint(corev1.Taint{
				Key:    "key",
				Value:  "val",
				Effect: corev1.TaintEffectNoSchedule,
			}).Obj(),
		utiltestingapi.MakeResourceFlavor("spot-tainted-2").
			Taint(corev1.Taint{
				Key:    "key",
				Value:  "val2",
				Effect: corev1.TaintEffectNoSchedule,
			}).Obj(),
	}
	clusterQueues := []kueue.ClusterQueue{
		*utiltestingapi.MakeClusterQueue("sales").
			NamespaceSelector(&metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key:      "dep",
					Operator: metav1.LabelSelectorOpIn,
					Values:   []string{"sales"},
				}},
			}).
			QueueingStrategy(kueue.StrictFIFO).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "50", "0").Obj()).
			Obj(),
		*utiltestingapi.MakeClusterQueue("eng-alpha").
			Cohort("eng").
			NamespaceSelector(&metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key:      "dep",
					Operator: metav1.LabelSelectorOpIn,
					Values:   []string{"eng"},
				}},
			}).
			QueueingStrategy(kueue.StrictFIFO).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("on-demand").
					Resource(corev1.ResourceCPU, "50", "50").Obj(),
				*utiltestingapi.MakeFlavorQuotas("spot").
					Resource(corev1.ResourceCPU, "100", "0").Obj(),
			).
			Obj(),
		*utiltestingapi.MakeClusterQueue("eng-beta").
			Cohort("eng").
			NamespaceSelector(&metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key:      "dep",
					Operator: metav1.LabelSelectorOpIn,
					Values:   []string{"eng"},
				}},
			}).
			QueueingStrategy(kueue.StrictFIFO).
			Preemption(kueue.ClusterQueuePreemption{
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
			}).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("on-demand").
					Resource(corev1.ResourceCPU, "50", "10").Obj(),
				*utiltestingapi.MakeFlavorQuotas("spot").
					Resource(corev1.ResourceCPU, "0", "100").Obj(),
			).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("model-a").
					Resource("example.com/gpu", "20", "0").Obj(),
			).
			Obj(),
		*utiltestingapi.MakeClusterQueue("flavor-nonexistent-cq").
			QueueingStrategy(kueue.StrictFIFO).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("nonexistent-flavor").
				Resource(corev1.ResourceCPU, "50").Obj()).
			Obj(),
		*utiltestingapi.MakeClusterQueue("lend-a").
			Cohort("lend").
			NamespaceSelector(&metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key:      "dep",
					Operator: metav1.LabelSelectorOpIn,
					Values:   []string{"lend"},
				}},
			}).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "3", "", "2").Obj()).
			Obj(),
		*utiltestingapi.MakeClusterQueue("lend-b").
			Cohort("lend").
			NamespaceSelector(&metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key:      "dep",
					Operator: metav1.LabelSelectorOpIn,
					Values:   []string{"lend"},
				}},
			}).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "2", "", "2").Obj()).
			Obj(),
	}
	queues := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("main", "sales").ClusterQueue("sales").Obj(),
		*utiltestingapi.MakeLocalQueue("blocked", "sales").ClusterQueue("eng-alpha").Obj(),
		*utiltestingapi.MakeLocalQueue("main", "eng-alpha").ClusterQueue("eng-alpha").Obj(),
		*utiltestingapi.MakeLocalQueue("main", "eng-beta").ClusterQueue("eng-beta").Obj(),
		*utiltestingapi.MakeLocalQueue("flavor-nonexistent-queue", "sales").ClusterQueue("flavor-nonexistent-cq").Obj(),
		*utiltestingapi.MakeLocalQueue("cq-nonexistent-queue", "sales").ClusterQueue("nonexistent-cq").Obj(),
		*utiltestingapi.MakeLocalQueue("lend-a-queue", "lend").ClusterQueue("lend-a").Obj(),
		*utiltestingapi.MakeLocalQueue("lend-b-queue", "lend").ClusterQueue("lend-b").Obj(),
	}
	sliceLocalQueues := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("lq-a", "default").ClusterQueue("cq-a").Obj(),
		*utiltestingapi.MakeLocalQueue("lq-b", "default").ClusterQueue("cq-b").Obj(),
	}

	cases := map[string]scheduleTestCase{
		"use second flavor when the first has no preemption candidates; WhenCanPreempt: MayStopSearch": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("other-alpha").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					FlavorFungibility(kueue.FlavorFungibility{
						WhenCanPreempt: kueue.MayStopSearch,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "50", "50").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "100", "0").Obj(),
					).Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("other", "eng-alpha").ClusterQueue("other-alpha").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("admitted", "eng-alpha").
					Queue("other").
					Request(corev1.ResourceCPU, "50").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "50").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("other").
					Request(corev1.ResourceCPU, "20").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("admitted", "eng-alpha").
					Queue("other").
					Request(corev1.ResourceCPU, "50").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "50").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("other").
					Request(corev1.ResourceCPU, "20").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(
							utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "spot", "20").
								Obj()).
						Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/admitted": {
					ClusterQueue: "other-alpha",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("main").
							Assignment(corev1.ResourceCPU, "on-demand", "50").
							Obj(),
					},
				},
				"eng-alpha/new": {
					ClusterQueue: "other-alpha",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("main").Assignment(corev1.ResourceCPU, "spot", "20").Obj(),
					},
				},
			},
		},
		"workload fits in single clusterQueue, with check state ready": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 10).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "check",
						State: kueue.CheckStateReady,
					}).
					Generation(1).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo": {
					ClusterQueue: "sales",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "10000m").
							Count(10).
							Obj(),
					},
				},
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 10).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "check",
						State: kueue.CheckStateReady,
					}).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "10000m").
								Count(10).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload admitted in the same cycle as its quota reservation reports zero wait time since reservation": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "sales").
					Queue("main").
					Creation(now.Add(-10*time.Second)).
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo": {
					ClusterQueue: "sales",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "1000m").
							Obj(),
					},
				},
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "sales").
					Queue("main").
					Creation(now.Add(-10*time.Second)).
					Request(corev1.ResourceCPU, "1").
					Admission(utiltestingapi.MakeAdmission("sales").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "1000m").
							Obj()).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo", "QuotaReserved", corev1.EventTypeNormal).
					Message("Quota reserved in ClusterQueue sales, wait time since queued was 10s").
					Obj(),
				utiltesting.MakeEventRecord("sales", "foo", "Admitted", corev1.EventTypeNormal).
					Message("Admitted by ClusterQueue sales, wait time since reservation was 0s").
					Obj(),
			},
		},
		"skip workload with missing or deleted ClusterQueue (NoFit)": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("missing-cq-workload", "sales").
					Queue("non-existent-queue").
					PodSets(*utiltestingapi.MakePodSet("set", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("missing-cq-workload", "sales").
					Queue("non-existent-queue").
					PodSets(*utiltestingapi.MakePodSet("set", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			// Expect no panics and workload skipped.
			wantLeft:     nil,
			wantEvents:   nil,
			eventCmpOpts: ignoreEventMessageCmpOpts,
		},
		"flavors with mixed misconfiguration and insufficient quota": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("custom-cq").
					QueueingStrategy(kueue.StrictFIFO).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("spot-tainted").
							Resource(corev1.ResourceCPU, "20", "20").Obj(),
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "15", "15").Obj(),
					).Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("custom-q", "sales").ClusterQueue("custom-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("existing-on-demand-job", "sales").
					Queue("custom-q").
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("custom-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "10").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("new-job", "sales").
					Queue("custom-q").
					Request(corev1.ResourceCPU, "10").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("existing-on-demand-job", "sales").
					Queue("custom-q").
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("custom-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "10").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("new-job", "sales").
					Queue("custom-q").
					Request(corev1.ResourceCPU, "10").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor on-demand, 5 more needed, untolerated taint {key val NoSchedule <nil>} in flavor spot-tainted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("10"),
						},
					}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/existing-on-demand-job": {
					ClusterQueue: "custom-cq",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("main").
							Assignment(corev1.ResourceCPU, "on-demand", "10000m").
							Count(1).
							Obj(),
					},
				},
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"custom-cq": {"sales/new-job"},
			},
		},
		"flavors with mixed taint mismatch and exceeding limits": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("custom-cq2").
					QueueingStrategy(kueue.StrictFIFO).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("spot-tainted").
							Resource(corev1.ResourceCPU, "20", "20").Obj(),
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "5", "5").Obj(),
					).Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("custom-q2", "sales").ClusterQueue("custom-cq2").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new-job2", "sales").
					Queue("custom-q2").
					Request(corev1.ResourceCPU, "10").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new-job2", "sales").
					Queue("custom-q2").
					Request(corev1.ResourceCPU, "10").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient quota for cpu in flavor on-demand, previously considered podsets requests (0) + current podset request (10) > maximum capacity (5), untolerated taint {key val NoSchedule <nil>} in flavor spot-tainted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("10"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"custom-cq2": {"sales/new-job2"},
			},
		},
		"flavors are structurally incompatible": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("custom-cq3").
					QueueingStrategy(kueue.StrictFIFO).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("spot-tainted").
							Resource(corev1.ResourceCPU, "20", "20").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot-tainted-2").
							Resource(corev1.ResourceCPU, "5", "5").Obj(),
					).Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("custom-q3", "sales").ClusterQueue("custom-cq3").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new-job3", "sales").
					Queue("custom-q3").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new-job3", "sales").
					Queue("custom-q3").
					Request(corev1.ResourceCPU, "1").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonNoMatchingFlavor,
						Message:            "couldn't assign flavors to pod set main: untolerated taint {key val NoSchedule <nil>} in flavor spot-tainted, untolerated taint {key val2 NoSchedule <nil>} in flavor spot-tainted-2",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"custom-cq3": {"sales/new-job3"},
			},
		},
		"workload fits in single clusterQueue, with check state pending": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 10).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "check",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 10).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "check",
						State: kueue.CheckStatePending,
					}).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "10000m").
								Count(10).
								Obj()).
							Obj(),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonUnsatisfiedAdmissionChecks,
						Message:            "The workload has not all checks ready",
						LastTransitionTime: metav1.NewTime(now),
					}).Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo": {
					ClusterQueue: "sales",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "10000m").
							Count(10).
							Obj(),
					},
				},
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
			},
		},
		"error during admission": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 10).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 10).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			admissionError: errors.New("admission"),
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"sales": {"sales/foo"},
			},
		},
		"single clusterQueue full": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 11).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("assigned", "sales").
					PodSets(*utiltestingapi.MakePodSet("one", 40).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "40000m").Count(40).Obj()).Obj(), now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("assigned", "sales").
					PodSets(*utiltestingapi.MakePodSet("one", 40).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "AdmittedByTest",
						Message:            "Admitted by ClusterQueue sales",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "40").
								Count(40).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 11).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 1 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("11"),
						},
					}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/assigned": {
					ClusterQueue: "sales",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "40000m").
							Count(40).
							Obj(),
					},
				},
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"sales": {"sales/new"},
			},
		},
		"failed to match clusterQueue selector": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("blocked").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("blocked").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonMisconfigured,
						Message:            "workload namespace doesn't match ClusterQueue selector",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					}).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"eng-alpha": {"sales/new"},
			},
		},
		"admit in different cohorts": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 51 /* Will borrow */).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 51 /* Will borrow */).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-alpha").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "on-demand", "51").
								Count(51).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue sales",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "1").
								Count(1).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/new": {
					ClusterQueue: "sales",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "1000m").
							Obj(),
					},
				},
				"eng-alpha/new": {
					ClusterQueue: "eng-alpha",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "on-demand", "51000m").
							Count(51).
							Obj(),
					},
				},
			},
		},
		"admit in same cohort with no borrowing": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 40).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "eng-beta").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 40).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 40).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-alpha").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "on-demand", "40").
								Count(40).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "eng-beta").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 40).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-beta").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "on-demand", "40").
								Count(40).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/new": {
					ClusterQueue: "eng-alpha",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "on-demand", "40000m").
							Count(40).
							Obj(),
					},
				},
				"eng-beta/new": {
					ClusterQueue: "eng-beta",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "on-demand", "40000m").
							Count(40).
							Obj(),
					},
				},
			},
		},
		"assign multiple resources and flavors": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-beta").
					Queue("main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 10).
							Request(corev1.ResourceCPU, "6").
							Request("example.com/gpu", "1").
							Obj(),
						*utiltestingapi.MakePodSet("two", 40).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-beta").
					Queue("main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 10).
							Request(corev1.ResourceCPU, "6").
							Request("example.com/gpu", "1").
							Obj(),
						*utiltestingapi.MakePodSet("two", 40).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-beta").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "on-demand", "60000m").
									Assignment("example.com/gpu", "model-a", "10").
									Count(10).
									Obj(),
								utiltestingapi.MakePodSetAssignment("two").
									Assignment(corev1.ResourceCPU, "spot", "40000m").
									Count(40).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-beta/new": {
					ClusterQueue: "eng-beta",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "on-demand", "60000m").
							Assignment("example.com/gpu", "model-a", "10").
							Count(10).
							Obj(),
						utiltestingapi.MakePodSetAssignment("two").
							Assignment(corev1.ResourceCPU, "spot", "40000m").
							Count(40).
							Obj(),
					},
				},
			},
		},
		"cannot borrow if cohort was assigned and would result in overadmission": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 45).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "eng-beta").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 56).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 45).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-alpha").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "on-demand", "45").
									Count(45).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "eng-beta").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 56).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("56"),
						},
					}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/new": {
					ClusterQueue: "eng-alpha",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "on-demand", "45000m").
							Count(45).
							Obj(),
					},
				},
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"eng-beta": {"eng-beta/new"},
			},
		},
		"can borrow if cohort was assigned and will not result in overadmission": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 45).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "eng-beta").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 55).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 45).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-alpha").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "on-demand", "45").
								Count(45).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "eng-beta").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 55).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-beta").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "on-demand", "55").
								Count(55).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/new": {
					ClusterQueue: "eng-alpha",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "on-demand", "45000m").
							Count(45).
							Obj(),
					},
				},
				"eng-beta/new": {
					ClusterQueue: "eng-beta",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "on-demand", "55000m").
							Count(55).
							Obj(),
					},
				},
			},
		},
		"can borrow if needs reclaim from cohort in different flavor": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("can-reclaim", "eng-alpha").
					Queue("main").
					Request(corev1.ResourceCPU, "100").
					Obj(),
				*utiltestingapi.MakeWorkload("needs-to-borrow", "eng-beta").
					Queue("main").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("user-on-demand", "eng-beta").
					Request(corev1.ResourceCPU, "50").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "50000m").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("user-spot", "eng-beta").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "1000m").
							Obj()).
						Obj(), now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("can-reclaim", "eng-alpha").
					Queue("main").
					Request(corev1.ResourceCPU, "100").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor on-demand, 50 more needed, insufficient unused quota for cpu in flavor spot, 1 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("100"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("needs-to-borrow", "eng-beta").
					Queue("main").
					Request(corev1.ResourceCPU, "1").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-beta").
							PodSets(utiltestingapi.MakePodSetAssignment("main").
								Assignment(corev1.ResourceCPU, "on-demand", "1").
								Count(1).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("user-on-demand", "eng-beta").
					Request(corev1.ResourceCPU, "50").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "50000m").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("user-spot", "eng-beta").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "1000m").
							Obj()).
						Obj(), now).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"eng-alpha": {"eng-alpha/can-reclaim"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-beta/user-spot": *utiltestingapi.MakeAdmission("eng-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "spot", "1000m").
						Obj()).
					Obj(),
				"eng-beta/user-on-demand": *utiltestingapi.MakeAdmission("eng-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "50000m").
						Obj()).
					Obj(),
				"eng-beta/needs-to-borrow": *utiltestingapi.MakeAdmission("eng-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "1000m").
						Obj()).
					Obj(),
			},
		},
		"workload exceeds lending limit when borrow in cohort": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a", "lend").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("lend-b").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "2000m").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("b", "lend").
					Queue("lend-b-queue").
					Request(corev1.ResourceCPU, "3").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a", "lend").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("lend-b").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "2000m").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("b", "lend").
					Queue("lend-b-queue").
					Request(corev1.ResourceCPU, "3").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor default, 1 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"lend/a": *utiltestingapi.MakeAdmission("lend-b").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "2000m").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"lend-b": {"lend/b"},
			},
		},
		// Cohorts in UPPERCASE, ClusterQueues in lowercase.
		//
		//        ROOT
		//         |
		//       CHILD
		//      /     \
		// lender    borrower
		//
		// In (), we display nominal quota.
		// lender(10):   lendingLimit=3
		// borrower(5):  borrowingLimit=10, usage=5
		//
		// lender reserves 10-3=7 CPU and lends at most 3
		// to the cohort. borrower has used all 5 of its
		// nominal quota, so it must borrow to admit more.
		//
		// wl-pending requests 4 CPU, but only 3 are
		// lendable. We expect it to be inadmissible.
		"hierarchical cohort respects lending limit when borrowing": {
			cohorts: []kueue.Cohort{
				*utiltestingapi.MakeCohort("root").Obj(),
				*utiltestingapi.MakeCohort("child").Parent("root").Obj(),
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cq-lender").
					Cohort("child").
					NamespaceSelector(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{{
							Key:      "dep",
							Operator: metav1.LabelSelectorOpIn,
							Values:   []string{"eng"},
						}},
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("10").LendingLimit("3").Append().
							Obj(),
					).Obj(),
				*utiltestingapi.MakeClusterQueue("cq-borrower").
					Cohort("child").
					NamespaceSelector(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{{
							Key:      "dep",
							Operator: metav1.LabelSelectorOpIn,
							Values:   []string{"eng"},
						}},
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("5").BorrowingLimit("10").Append().
							Obj(),
					).Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq-lender", "eng-alpha").ClusterQueue("cq-lender").Obj(),
				*utiltestingapi.MakeLocalQueue("lq-borrower", "eng-alpha").ClusterQueue("cq-borrower").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-existing", "eng-alpha").
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq-borrower", "main").
						PodSets(utiltestingapi.MakePodSetAssignment("main").
							Assignment(corev1.ResourceCPU, "on-demand", "5").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-pending", "eng-alpha").
					Queue("lq-borrower").
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-existing", "eng-alpha").
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq-borrower", "main").
						PodSets(utiltestingapi.MakePodSetAssignment("main").
							Assignment(corev1.ResourceCPU, "on-demand", "5").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-pending", "eng-alpha").
					Queue("lq-borrower").
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor on-demand, 1 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/wl-existing": *utiltestingapi.MakeAdmission("cq-borrower", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Assignment(corev1.ResourceCPU, "on-demand", "5").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq-borrower": {"eng-alpha/wl-pending"},
			},
		},
		// Cohorts in UPPERCASE, ClusterQueues in lowercase.
		//
		//        ROOT
		//         |
		//       CHILD
		//      /     \
		// lender    borrower
		//
		// In (), we display nominal quota.
		// lender(10):   lendingLimit=5
		// borrower(5):  borrowingLimit=10, usage=5
		//
		// lender reserves 10-5=5 CPU and lends at most 5
		// to the cohort. borrower has used all 5 of its
		// nominal quota, so it must borrow to admit more.
		//
		// wl-borrowing requests 5 CPU, which exactly
		// matches the lendable amount. We expect it to
		// be admitted.
		"hierarchical cohort allows borrowing up to lending limit": {
			cohorts: []kueue.Cohort{
				*utiltestingapi.MakeCohort("root").Obj(),
				*utiltestingapi.MakeCohort("child").Parent("root").Obj(),
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cq-lender").
					Cohort("child").
					NamespaceSelector(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{{
							Key:      "dep",
							Operator: metav1.LabelSelectorOpIn,
							Values:   []string{"eng"},
						}},
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("10").LendingLimit("5").Append().
							Obj(),
					).Obj(),
				*utiltestingapi.MakeClusterQueue("cq-borrower").
					Cohort("child").
					NamespaceSelector(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{{
							Key:      "dep",
							Operator: metav1.LabelSelectorOpIn,
							Values:   []string{"eng"},
						}},
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("5").BorrowingLimit("10").Append().
							Obj(),
					).Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq-lender", "eng-alpha").ClusterQueue("cq-lender").Obj(),
				*utiltestingapi.MakeLocalQueue("lq-borrower", "eng-alpha").ClusterQueue("cq-borrower").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-existing", "eng-alpha").
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq-borrower", "main").
						PodSets(utiltestingapi.MakePodSetAssignment("main").
							Assignment(corev1.ResourceCPU, "on-demand", "5").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-borrowing", "eng-alpha").
					Queue("lq-borrower").
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-borrowing", "eng-alpha").
					Queue("lq-borrower").
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq-borrower",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq-borrower").
							PodSets(
								utiltestingapi.MakePodSetAssignment("main").
									Assignment(corev1.ResourceCPU, "on-demand", "5").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-existing", "eng-alpha").
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq-borrower", "main").
						PodSets(utiltestingapi.MakePodSetAssignment("main").
							Assignment(corev1.ResourceCPU, "on-demand", "5").
							Obj()).
						Obj(), now).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/wl-existing": *utiltestingapi.MakeAdmission("cq-borrower", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Assignment(corev1.ResourceCPU, "on-demand", "5").
						Obj()).
					Obj(),
				"eng-alpha/wl-borrowing": *utiltestingapi.MakeAdmission("cq-borrower", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Assignment(corev1.ResourceCPU, "on-demand", "5").
						Obj()).
					Obj(),
			},
		},
		"preempt workloads in ClusterQueue and cohort": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("preemptor", "eng-beta").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Queue("main").
					Request(corev1.ResourceCPU, "20").
					Obj(),
				*utiltestingapi.MakeWorkload("use-all-spot", "eng-alpha").
					Request(corev1.ResourceCPU, "100").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "100000m").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("low-1", "eng-beta").
					Priority(-1).
					Request(corev1.ResourceCPU, "30").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "30000m").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("low-2", "eng-beta").
					Priority(-2).
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "10000m").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("borrower", "eng-alpha").
					Request(corev1.ResourceCPU, "60").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "60000m").
							Obj()).
						Obj(), now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("borrower", "eng-alpha").
					Request(corev1.ResourceCPU, "60").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "60000m").
							Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to reclamation within the cohort; preemptor path: /eng/eng-beta; preemptee path: /eng/eng-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to reclamation within the cohort; preemptor path: /eng/eng-beta; preemptee path: /eng/eng-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("use-all-spot", "eng-alpha").
					Request(corev1.ResourceCPU, "100").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "100000m").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("low-1", "eng-beta").
					Priority(-1).
					Request(corev1.ResourceCPU, "30").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "30000m").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("low-2", "eng-beta").
					Priority(-2).
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "10000m").
							Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /eng/eng-beta; preemptee path: /eng/eng-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /eng/eng-beta; preemptee path: /eng/eng-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-beta").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Queue("main").
					Request(corev1.ResourceCPU, "20").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor on-demand, 20 more needed, insufficient unused quota for cpu in flavor spot, 20 more needed. Pending the preemption of 2 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("20"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				// Preemptor is not admitted in this cycle.
				"eng-beta": {"eng-beta/preemptor"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/use-all-spot": *utiltestingapi.MakeAdmission("eng-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "spot", "100").
						Obj()).
					Obj(),
				"eng-beta/low-1": *utiltestingapi.MakeAdmission("eng-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "30").
						Obj()).
					Obj(),
				// Removal from cache for the preempted workloads is deferred until we receive Workload updates
				"eng-beta/low-2": *utiltestingapi.MakeAdmission("eng-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "10").
						Obj()).
					Obj(),
				"eng-alpha/borrower": *utiltestingapi.MakeAdmission("eng-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "60").
						Obj()).
					Obj(),
			},
		},
		"multiple CQs need preemption": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("other-alpha").
					Cohort("other").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "50", "50").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("other-beta").
					Cohort("other").
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "50", "10").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("other", "eng-alpha").ClusterQueue("other-alpha").Obj(),
				*utiltestingapi.MakeLocalQueue("other", "eng-beta").ClusterQueue("other-beta").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("preemptor", "eng-beta").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(-1).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("pending", "eng-alpha").
					Priority(1).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("use-all", "eng-alpha").
					Request(corev1.ResourceCPU, "100").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "100").
							Obj()).
						Obj(), now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("pending", "eng-alpha").
					Priority(1).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor on-demand, 1 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("use-all", "eng-alpha").
					Request(corev1.ResourceCPU, "100").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "100").
							Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to reclamation within the cohort; preemptor path: /other/other-beta; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to reclamation within the cohort; preemptor path: /other/other-beta; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-beta").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(-1).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor on-demand, 1 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				// Preemptor is not admitted in this cycle.
				"other-beta": {"eng-beta/preemptor"},
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"other-alpha": {"eng-alpha/pending"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				// Removal from cache for the preempted workloads is deferred until we receive Workload updates
				"eng-alpha/use-all": *utiltestingapi.MakeAdmission("other-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "100").
						Obj()).
					Obj(),
			},
		},
		"preemption frees enough Pods when the ClusterQueue has pods quota": {
			// CPU quota is ample; the pods quota needs both lower-priority workloads to go.
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("pods-cq").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "100").
							Resource(corev1.ResourcePods, "7").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("pods-lq", "sales").ClusterQueue("pods-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					UID("wl-new").
					JobUID("job-new").
					Queue("pods-lq").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 7).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("low-4", "sales").
					Priority(-1).
					Queue("pods-lq").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("pods-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "4").
							Assignment(corev1.ResourcePods, "default", "4").
							Count(4).
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("low-3", "sales").
					Priority(-1).
					Queue("pods-lq").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("pods-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "3").
							Assignment(corev1.ResourcePods, "default", "3").
							Count(3).
							Obj()).
						Obj(), now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-3", "sales").
					Priority(-1).
					Queue("pods-lq").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("pods-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "3").
							Assignment(corev1.ResourcePods, "default", "3").
							Count(3).
							Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-new, JobUID: job-new) due to prioritization in the ClusterQueue; preemptor path: /pods-cq; preemptee path: /pods-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-new, JobUID: job-new) due to prioritization in the ClusterQueue; preemptor path: /pods-cq; preemptee path: /pods-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-4", "sales").
					Priority(-1).
					Queue("pods-lq").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("pods-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "4").
							Assignment(corev1.ResourcePods, "default", "4").
							Count(4).
							Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-new, JobUID: job-new) due to prioritization in the ClusterQueue; preemptor path: /pods-cq; preemptee path: /pods-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-new, JobUID: job-new) due to prioritization in the ClusterQueue; preemptor path: /pods-cq; preemptee path: /pods-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "sales").
					UID("wl-new").
					JobUID("job-new").
					Queue("pods-lq").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 7).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for pods in flavor default, 7 more needed. Pending the preemption of 2 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("7"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"pods-cq": {"sales/new"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/low-3": *utiltestingapi.MakeAdmission("pods-cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "3").
						Assignment(corev1.ResourcePods, "default", "3").
						Count(3).
						Obj()).
					Obj(),
				"sales/low-4": *utiltestingapi.MakeAdmission("pods-cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "4").
						Assignment(corev1.ResourcePods, "default", "4").
						Count(4).
						Obj()).
					Obj(),
			},
		},
		"cannot borrow resource not listed in clusterQueue": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("main").
					Request("example.com/gpu", "1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("main").
					Request("example.com/gpu", "1").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonNoMatchingFlavor,
						Message:            "couldn't assign flavors to pod set main: resource example.com/gpu unavailable in ClusterQueue",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"example.com/gpu": resource.MustParse("1"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"eng-alpha": {"eng-alpha/new"},
			},
		},
		"covered and uncovered resources": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("mixed-cq").
					QueueingStrategy(kueue.StrictFIFO).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "50").
							Resource(corev1.ResourceMemory, "50Gi").
							Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("mixed", "eng-alpha").ClusterQueue("mixed-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new-mixed", "eng-alpha").
					Queue("mixed").
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1Mi").
					Request("example.com/gpu", "1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new-mixed", "eng-alpha").
					Queue("mixed").
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1Mi").
					Request("example.com/gpu", "1").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonNoMatchingFlavor,
						Message:            "couldn't assign flavors to pod set main: resource example.com/gpu unavailable in ClusterQueue",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Mi"),
							"example.com/gpu":     resource.MustParse("1"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"mixed-cq": {"eng-alpha/new-mixed"},
			},
		},
		"not enough resources to borrow, fallback to next flavor; WhenCanPreempt: TryNextFlavor": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("existing", "eng-beta").
					PodSets(*utiltestingapi.MakePodSet("one", 45).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "45000m").Count(45).Obj()).Obj(), now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-alpha").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "spot", "60").
									Count(60).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("existing", "eng-beta").
					PodSets(*utiltestingapi.MakePodSet("one", 45).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "45000m").Count(45).Obj()).Obj(), now).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/new": {
					ClusterQueue: "eng-alpha",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "spot", "60000m").
							Count(60).
							Obj(),
					},
				},
				"eng-beta/existing": {
					ClusterQueue: "eng-beta",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "on-demand", "45000m").
							Count(45).
							Obj(),
					},
				},
			},
		},
		"workload should not fit in nonexistent clusterQueue": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "sales").
					Queue("cq-nonexistent-queue").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "sales").
					Queue("cq-nonexistent-queue").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
		},
		"workload should not fit in clusterQueue with nonexistent flavor": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "sales").
					Queue("flavor-nonexistent-queue").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "sales").
					Queue("flavor-nonexistent-queue").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"flavor-nonexistent-cq": {"sales/foo"},
			},
		},
		"no overadmission while borrowing": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-beta").
					Queue("main").
					Creation(now.Add(-2 * time.Second)).
					PodSets(*utiltestingapi.MakePodSet("one", 50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("new-alpha", "eng-alpha").
					Queue("main").
					Creation(now.Add(-time.Second)).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("new-gamma", "eng-gamma").
					Queue("main").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet("one", 50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("existing", "eng-gamma").
					PodSets(
						*utiltestingapi.MakePodSet("borrow-on-demand", 51).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("use-all-spot", 100).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-gamma").
						PodSets(
							utiltestingapi.MakePodSetAssignment("borrow-on-demand").
								Assignment(corev1.ResourceCPU, "on-demand", "51").
								Count(51).
								Obj(),
							utiltestingapi.MakePodSetAssignment("use-all-spot").
								Assignment(corev1.ResourceCPU, "spot", "100").
								Count(100).
								Obj(),
						).
						Obj(), now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new-alpha", "eng-alpha").
					Queue("main").
					Creation(now.Add(-time.Second)).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-alpha").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "on-demand", "1").
								Count(1).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "eng-beta").
					Queue("main").
					Creation(now.Add(-2 * time.Second)).
					PodSets(*utiltestingapi.MakePodSet("one", 50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-beta").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "on-demand", "50").
								Count(50).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("existing", "eng-gamma").
					PodSets(
						*utiltestingapi.MakePodSet("borrow-on-demand", 51).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("use-all-spot", 100).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-gamma").
						PodSets(
							utiltestingapi.MakePodSetAssignment("borrow-on-demand").
								Assignment(corev1.ResourceCPU, "on-demand", "51").
								Count(51).
								Obj(),
							utiltestingapi.MakePodSetAssignment("use-all-spot").
								Assignment(corev1.ResourceCPU, "spot", "100").
								Count(100).
								Obj(),
						).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("new-gamma", "eng-gamma").
					Queue("main").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet("one", 50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor on-demand, 41 more needed, insufficient unused quota for cpu in flavor spot, 50 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("50"),
						},
					}).
					Obj(),
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("eng-gamma").
					Cohort("eng").
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "50", "10").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "0", "100").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("main", "eng-gamma").ClusterQueue("eng-gamma").Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-gamma/existing": *utiltestingapi.MakeAdmission("eng-gamma").
					PodSets(
						utiltestingapi.MakePodSetAssignment("borrow-on-demand").
							Assignment(corev1.ResourceCPU, "on-demand", "51").
							Count(51).
							Obj(),
						utiltestingapi.MakePodSetAssignment("use-all-spot").
							Assignment(corev1.ResourceCPU, "spot", "100").
							Count(100).
							Obj(),
					).Obj(),
				"eng-beta/new":        *utiltestingapi.MakeAdmission("eng-beta").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "50").Count(50).Obj()).Obj(),
				"eng-alpha/new-alpha": *utiltestingapi.MakeAdmission("eng-alpha").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "1").Obj()).Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"eng-gamma": {"eng-gamma/new-gamma"},
			},
			wantSkippedPreemptions: map[string]int{
				"eng-alpha": 0,
				"eng-beta":  0,
				"eng-gamma": 0,
			},
		},
		"partial admission single variable pod set": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 50).
						SetMinimumCount(20).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 50).
						SetMinimumCount(20).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue sales",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "50").
									Count(25).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/new": {
					ClusterQueue: "sales",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "50000m").
							Count(25).
							Obj(),
					},
				},
			},
		},
		"partial admission single variable pod set, preempt first": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-beta").
					UID("wl-new").
					JobUID("job-new").
					Queue("main").
					Priority(4).
					PodSets(*utiltestingapi.MakePodSet("one", 20).
						SetMinimumCount(10).
						Request("example.com/gpu", "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("old", "eng-beta").
					Priority(-4).
					PodSets(*utiltestingapi.MakePodSet("one", 10).
						Request("example.com/gpu", "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment("example.com/gpu", "model-a", "10").Count(10).Obj()).Obj(), now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-beta").
					UID("wl-new").
					JobUID("job-new").
					Queue("main").
					Priority(4).
					PodSets(*utiltestingapi.MakePodSet("one", 20).
						SetMinimumCount(10).
						Request("example.com/gpu", "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for example.com/gpu in flavor model-a, 10 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							"example.com/gpu": resource.MustParse("20"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("old", "eng-beta").
					Priority(-4).
					PodSets(*utiltestingapi.MakePodSet("one", 10).
						Request("example.com/gpu", "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment("example.com/gpu", "model-a", "10").Count(10).Obj()).Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-new, JobUID: job-new) due to prioritization in the ClusterQueue; preemptor path: /eng/eng-beta; preemptee path: /eng/eng-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-new, JobUID: job-new) due to prioritization in the ClusterQueue; preemptor path: /eng/eng-beta; preemptee path: /eng/eng-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-beta/old": {
					ClusterQueue: "eng-beta",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment("example.com/gpu", "model-a", "10").
							Count(10).
							Obj(),
					},
				},
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"eng-beta": {"eng-beta/new"},
			},
		},
		"partial admission single variable pod set, preempt with partial admission": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-beta").
					UID("wl-new").
					JobUID("job-new").
					Queue("main").
					Priority(4).
					PodSets(*utiltestingapi.MakePodSet("one", 30).
						SetMinimumCount(10).
						Request("example.com/gpu", "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("old", "eng-beta").
					Priority(-4).
					PodSets(*utiltestingapi.MakePodSet("one", 10).
						Request("example.com/gpu", "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment("example.com/gpu", "model-a", "10").Count(10).Obj()).Obj(), now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "eng-beta").
					UID("wl-new").
					JobUID("job-new").
					Queue("main").
					Priority(4).
					PodSets(*utiltestingapi.MakePodSet("one", 30).
						SetMinimumCount(10).
						Request("example.com/gpu", "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for example.com/gpu in flavor model-a, 10 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							"example.com/gpu": resource.MustParse("30"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("old", "eng-beta").
					Priority(-4).
					PodSets(*utiltestingapi.MakePodSet("one", 10).
						Request("example.com/gpu", "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment("example.com/gpu", "model-a", "10").Count(10).Obj()).Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-new, JobUID: job-new) due to prioritization in the ClusterQueue; preemptor path: /eng/eng-beta; preemptee path: /eng/eng-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-new, JobUID: job-new) due to prioritization in the ClusterQueue; preemptor path: /eng/eng-beta; preemptee path: /eng/eng-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-beta/old": {
					ClusterQueue: "eng-beta",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment("example.com/gpu", "model-a", "10").
							Count(10).
							Obj(),
					},
				},
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"eng-beta": {"eng-beta/new"},
			},
		},
		"partial admission multiple variable pod sets": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 20).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("two", 30).
							SetMinimumCount(10).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("three", 15).
							SetMinimumCount(5).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 20).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("two", 30).
							SetMinimumCount(10).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("three", 15).
							SetMinimumCount(5).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue sales",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "20").
									Count(20).
									Obj(),
								utiltestingapi.MakePodSetAssignment("two").
									Assignment(corev1.ResourceCPU, "default", "25").
									Count(25).
									Obj(),
								utiltestingapi.MakePodSetAssignment("three").
									Assignment(corev1.ResourceCPU, "default", "5").
									Count(5).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/new": {
					ClusterQueue: "sales",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "20000m").
							Count(20).
							Obj(),
						utiltestingapi.MakePodSetAssignment("two").
							Assignment(corev1.ResourceCPU, "default", "25000m").
							Count(25).
							Obj(),
						utiltestingapi.MakePodSetAssignment("three").
							Assignment(corev1.ResourceCPU, "default", "5000m").
							Count(5).
							Obj(),
					},
				},
			},
		},
		"partial admission disabled, multiple variable pod sets": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 20).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("two", 30).
							SetMinimumCount(10).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("three", 15).
							SetMinimumCount(5).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 20).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("two", 30).
							SetMinimumCount(10).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("three", 15).
							SetMinimumCount(5).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message:            "couldn't assign flavors to pod set three: insufficient quota for cpu in flavor default, previously considered podsets requests (50) + current podset request (15) > maximum capacity (50)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(
						kueue.PodSetRequest{
							Name: "one",
							Resources: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("20"),
							},
						},
						kueue.PodSetRequest{
							Name: "two",
							Resources: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("30"),
							},
						},
						kueue.PodSetRequest{
							Name: "three",
							Resources: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("15"),
							},
						},
					).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"sales": {"sales/new"},
			},
			featureGates: map[featuregate.Feature]bool{features.PartialAdmission: false},
		},
		"two workloads can borrow different resources from the same flavor in the same cycle": {
			additionalClusterQueues: func() []kueue.ClusterQueue {
				preemption := kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}
				rg := *utiltestingapi.MakeFlavorQuotas("default").Resource("r1", "10", "10").Resource("r2", "10", "10").Obj()
				cq1 := *utiltestingapi.MakeClusterQueue("cq1").Cohort("co").Preemption(preemption).ResourceGroup(rg).Obj()
				cq2 := *utiltestingapi.MakeClusterQueue("cq2").Cohort("co").Preemption(preemption).ResourceGroup(rg).Obj()
				cq3 := *utiltestingapi.MakeClusterQueue("cq3").Cohort("co").Preemption(preemption).ResourceGroup(rg).Obj()
				return []kueue.ClusterQueue{cq1, cq2, cq3}
			}(),
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq1", "sales").ClusterQueue("cq1").Obj(),
				*utiltestingapi.MakeLocalQueue("lq2", "sales").ClusterQueue("cq2").Obj(),
				*utiltestingapi.MakeLocalQueue("lq3", "sales").ClusterQueue("cq3").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", "sales").Queue("lq1").Priority(-1).PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("r1", "16").Obj(),
				).Obj(),
				*utiltestingapi.MakeWorkload("wl2", "sales").Queue("lq2").Priority(-2).PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("r2", "16").Obj(),
				).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", "sales").Queue("lq1").Priority(-1).PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("r1", "16").Obj(),
				).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("main").
									Assignment("r1", "default", "16").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl2", "sales").Queue("lq2").Priority(-2).PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("r2", "16").Obj(),
				).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq2",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq2").
							PodSets(
								utiltestingapi.MakePodSetAssignment("main").
									Assignment("r2", "default", "16").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/wl1": *utiltestingapi.MakeAdmission("cq1").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("r1", "default", "16").
						Obj()).
					Obj(),
				"sales/wl2": *utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("r2", "default", "16").
						Obj()).
					Obj(),
			},
		},
		"two workloads can borrow the same resources from the same flavor in the same cycle if fits in the cohort quota": {
			additionalClusterQueues: func() []kueue.ClusterQueue {
				preemption := kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}
				rg := *utiltestingapi.MakeFlavorQuotas("default").Resource("r1", "10", "10").Resource("r2", "10", "10").Obj()
				cq1 := *utiltestingapi.MakeClusterQueue("cq1").Cohort("co").Preemption(preemption).ResourceGroup(rg).Obj()
				cq2 := *utiltestingapi.MakeClusterQueue("cq2").Cohort("co").Preemption(preemption).ResourceGroup(rg).Obj()
				cq3 := *utiltestingapi.MakeClusterQueue("cq3").Cohort("co").Preemption(preemption).ResourceGroup(rg).Obj()
				return []kueue.ClusterQueue{cq1, cq2, cq3}
			}(),
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq1", "sales").ClusterQueue("cq1").Obj(),
				*utiltestingapi.MakeLocalQueue("lq2", "sales").ClusterQueue("cq2").Obj(),
				*utiltestingapi.MakeLocalQueue("lq3", "sales").ClusterQueue("cq3").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", "sales").Queue("lq1").Priority(-1).PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("r1", "16").Obj(),
				).Obj(),
				*utiltestingapi.MakeWorkload("wl2", "sales").Queue("lq2").Priority(-2).PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("r1", "14").Obj(),
				).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", "sales").Queue("lq1").Priority(-1).PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("r1", "16").Obj(),
				).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("main").
									Assignment("r1", "default", "16").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl2", "sales").Queue("lq2").Priority(-2).PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("r1", "14").Obj(),
				).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq2",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq2").
							PodSets(
								utiltestingapi.MakePodSetAssignment("main").
									Assignment("r1", "default", "14").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/wl1": *utiltestingapi.MakeAdmission("cq1").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("r1", "default", "16").
						Obj()).
					Obj(),
				"sales/wl2": *utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("r1", "default", "14").
						Obj()).
					Obj(),
			},
		},
		"only one workload can borrow one resources from the same flavor in the same cycle if cohort quota cannot fit": {
			additionalClusterQueues: func() []kueue.ClusterQueue {
				preemption := kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}
				rg := *utiltestingapi.MakeFlavorQuotas("default").Resource("r1", "10", "10").Resource("r2", "10", "10").Obj()
				cq1 := *utiltestingapi.MakeClusterQueue("cq1").Cohort("co").Preemption(preemption).ResourceGroup(rg).Obj()
				cq2 := *utiltestingapi.MakeClusterQueue("cq2").Cohort("co").Preemption(preemption).ResourceGroup(rg).Obj()
				cq3 := *utiltestingapi.MakeClusterQueue("cq3").Cohort("co").Preemption(preemption).ResourceGroup(rg).Obj()
				return []kueue.ClusterQueue{cq1, cq2, cq3}
			}(),
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq1", "sales").ClusterQueue("cq1").Obj(),
				*utiltestingapi.MakeLocalQueue("lq2", "sales").ClusterQueue("cq2").Obj(),
				*utiltestingapi.MakeLocalQueue("lq3", "sales").ClusterQueue("cq3").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", "sales").Queue("lq1").Priority(-1).PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("r1", "16").Obj(),
				).Obj(),
				*utiltestingapi.MakeWorkload("wl2", "sales").Queue("lq2").Priority(-2).PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("r1", "16").Obj(),
				).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", "sales").Queue("lq1").Priority(-1).PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("r1", "16").Obj(),
				).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("main").
									Assignment("r1", "default", "16").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl2", "sales").Queue("lq2").Priority(-2).PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("r1", "16").Obj(),
				).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"r1": resource.MustParse("16"),
						},
					}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/wl1": *utiltestingapi.MakeAdmission("cq1").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("r1", "default", "16").
						Obj()).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq2": {"sales/wl2"},
			},
		},
		"preemption while borrowing, workload waiting for preemption should not block a borrowing workload in another CQ": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cq_shared").
					Cohort("preemption-while-borrowing").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4", "0").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("cq_a").
					Cohort("preemption-while-borrowing").
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
						BorrowWithinCohort: &kueue.BorrowWithinCohort{
							Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
						},
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "0", "3").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("cq_b").
					Cohort("preemption-while-borrowing").
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
						BorrowWithinCohort: &kueue.BorrowWithinCohort{
							Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
						},
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "0").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq_a", "eng-alpha").ClusterQueue("cq_a").Obj(),
				*utiltestingapi.MakeLocalQueue("lq_b", "eng-beta").ClusterQueue("cq_b").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a", "eng-alpha").
					Queue("lq_a").
					Creation(now.Add(time.Second)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b", "eng-beta").
					Queue("lq_b").
					Creation(now.Add(2 * time.Second)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("admitted_a", "eng-alpha").
					Queue("lq_a").
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "2").
							Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq_a").
						PodSets(
							utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2").
								Obj(),
						).
						Obj(), now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a", "eng-alpha").
					Queue("lq_a").
					Creation(now.Add(time.Second)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor default, 2 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("admitted_a", "eng-alpha").
					Queue("lq_a").
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "2").
							Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq_a").
						PodSets(
							utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2").
								Obj(),
						).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("b", "eng-beta").
					Queue("lq_b").
					Creation(now.Add(2 * time.Second)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq_b",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq_b").
							PodSets(
								utiltestingapi.MakePodSetAssignment("main").
									Assignment(corev1.ResourceCPU, "default", "1").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/admitted_a": {
					ClusterQueue: "cq_a",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "2").
							Obj(),
					},
				},
				"eng-beta/b": {
					ClusterQueue: "cq_b",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "1").
							Obj(),
					},
				},
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq_a": {"eng-alpha/a"},
			},
		},
		"minimal preemptions when target queue is exhausted": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("other-alpha").
					Cohort("other").
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("other-beta").
					Cohort("other").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("other-gamma").
					Cohort("other").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("other", "eng-alpha").ClusterQueue("other-alpha").Obj(),
				*utiltestingapi.MakeLocalQueue("other", "eng-beta").ClusterQueue("other-beta").Obj(),
				*utiltestingapi.MakeLocalQueue("other", "eng-gamma").ClusterQueue("other-gamma").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "eng-alpha").
					Priority(-2).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "eng-alpha").
					Priority(-2).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("a3", "eng-alpha").
					Priority(-1).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("b2", "eng-beta").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("b3", "eng-beta").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("incoming", "eng-alpha").
					UID("wl-incoming").
					JobUID("job-incoming").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "eng-alpha").
					Priority(-2).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-incoming, JobUID: job-incoming) due to prioritization in the ClusterQueue; preemptor path: /other/other-alpha; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-incoming, JobUID: job-incoming) due to prioritization in the ClusterQueue; preemptor path: /other/other-alpha; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "eng-alpha").
					Priority(-2).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-incoming, JobUID: job-incoming) due to prioritization in the ClusterQueue; preemptor path: /other/other-alpha; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-incoming, JobUID: job-incoming) due to prioritization in the ClusterQueue; preemptor path: /other/other-alpha; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a3", "eng-alpha").
					Priority(-1).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("incoming", "eng-alpha").
					UID("wl-incoming").
					JobUID("job-incoming").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor on-demand, 2 more needed. Pending the preemption of 2 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("b2", "eng-beta").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("b3", "eng-beta").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"other-alpha": {"eng-alpha/incoming"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/a1": *utiltestingapi.MakeAdmission("other-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "1").
						Obj()).
					Obj(),
				"eng-alpha/a2": *utiltestingapi.MakeAdmission("other-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "1").
						Obj()).
					Obj(),
				"eng-alpha/a3": *utiltestingapi.MakeAdmission("other-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "1").
						Obj()).
					Obj(),
				"eng-beta/b1": *utiltestingapi.MakeAdmission("other-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "1").
						Obj()).
					Obj(),
				"eng-beta/b2": *utiltestingapi.MakeAdmission("other-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "1").
						Obj()).
					Obj(),
				"eng-beta/b3": *utiltestingapi.MakeAdmission("other-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "1").
						Obj()).
					Obj(),
			},
		},
		"A workload can preempt within its ClusterQueue while borrowing": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("other-alpha").
					Cohort("other").
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("other-beta").
					Cohort("other").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("other", "eng-alpha").ClusterQueue("other-alpha").Obj(),
				*utiltestingapi.MakeLocalQueue("other", "eng-beta").ClusterQueue("other-beta").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "eng-alpha").
					Priority(-1).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					Priority(-1).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("incoming", "eng-alpha").
					Priority(1).
					Queue("other").
					Request(corev1.ResourceCPU, "3").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "eng-alpha").
					Priority(-1).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: UNKNOWN, JobUID: UNKNOWN) due to prioritization in the ClusterQueue; preemptor path: /other/other-alpha; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: UNKNOWN, JobUID: UNKNOWN) due to prioritization in the ClusterQueue; preemptor path: /other/other-alpha; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("incoming", "eng-alpha").
					Priority(1).
					Queue("other").
					Request(corev1.ResourceCPU, "3").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor on-demand, 1 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					Priority(-1).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"other-alpha": {"eng-alpha/incoming"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/a1": *utiltestingapi.MakeAdmission("other-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "1").
						Obj()).
					Obj(),
				"eng-beta/b1": *utiltestingapi.MakeAdmission("other-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "1").
						Obj()).
					Obj(),
			},
		},
		"multiple preemptions without borrowing": {
			// While requiring the same shared FlavorResource (Default, cpu),
			// multiple workloads are able to issue preemptions on workloads within
			// their own CQs in a single scheduling cycle.
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("other-alpha").
					Cohort("other").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("other-beta").
					Cohort("other").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("other", "eng-alpha").ClusterQueue("other-alpha").Obj(),
				*utiltestingapi.MakeLocalQueue("other", "eng-beta").ClusterQueue("other-beta").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "eng-alpha").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "2").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "2").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-alpha").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(100).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-beta").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(100).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "eng-alpha").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "2").
							Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /other/other-alpha; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /other/other-alpha; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-alpha").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(100).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor default, 2 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "2").
							Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /other/other-beta; preemptee path: /other/other-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /other/other-beta; preemptee path: /other/other-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-beta").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(100).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor default, 2 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"other-alpha": {"eng-alpha/preemptor"},
				"other-beta":  {"eng-beta/preemptor"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/a1": *utiltestingapi.MakeAdmission("other-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "2").
						Obj()).
					Obj(),
				"eng-beta/b1": *utiltestingapi.MakeAdmission("other-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "2").
						Obj()).
					Obj(),
			},
			wantSkippedPreemptions: map[string]int{
				"other-alpha": 0,
				"other-beta":  0,
			},
		},
		"multiple preemptions preemption possible after earlier workload fits": {
			// When one workload is assigned Fit,
			// and another Preempt, the Fit workload doesn't block
			// the preempting workload in the same cycle.
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("other-alpha").
					Cohort("other").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("other-beta").
					Cohort("other").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("other", "eng-alpha").ClusterQueue("other-alpha").Obj(),
				*utiltestingapi.MakeLocalQueue("other", "eng-beta").ClusterQueue("other-beta").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "2").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("fit", "eng-alpha").
					Priority(100).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-beta").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(99).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("fit", "eng-alpha").
					Priority(100).
					Queue("other").
					Request(corev1.ResourceCPU, "1").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("other-alpha").
							PodSets(
								utiltestingapi.MakePodSetAssignment("main").
									Assignment(corev1.ResourceCPU, "default", "1").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "2").
							Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /other/other-beta; preemptee path: /other/other-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /other/other-beta; preemptee path: /other/other-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-beta").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(99).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor default, 1 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"other-beta": {"eng-beta/preemptor"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/fit": *utiltestingapi.MakeAdmission("other-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(),
				"eng-beta/b1": *utiltestingapi.MakeAdmission("other-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "2").
						Obj()).
					Obj(),
			},
			wantSkippedPreemptions: map[string]int{
				"other-alpha": 0,
				"other-beta":  0,
			},
		},
		"multiple preemptions skip preemption when shared limited resource": {
			// The two preempting workloads, each requesting 3 CPU,
			// require capacity in the Cohort in addition to preemption. We make sure
			// that we don't do a wasteful preemption, as only one of the
			// workloads can fit even after two preemptions.
			//
			// Evicted workloads: request 4
			// Preempting workloads: request 6
			// Cohort has capacity 5
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("other-alpha").
					Cohort("other").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
						BorrowWithinCohort: &kueue.BorrowWithinCohort{
							Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
						},
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("other-beta").
					Cohort("other").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
						BorrowWithinCohort: &kueue.BorrowWithinCohort{
							Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
						},
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("resource-bank").
					Cohort("other").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("other", "eng-alpha").ClusterQueue("other-alpha").Obj(),
				*utiltestingapi.MakeLocalQueue("other", "eng-beta").ClusterQueue("other-beta").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "eng-alpha").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "2").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "2").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-alpha").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(100).
					Queue("other").
					Request(corev1.ResourceCPU, "3").
					Obj(),
				*utiltestingapi.MakeWorkload("pretending-preemptor", "eng-beta").
					Priority(99).
					Queue("other").
					Request(corev1.ResourceCPU, "3").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "eng-alpha").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "2").
							Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /other/other-alpha; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /other/other-alpha; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-alpha").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(100).
					Queue("other").
					Request(corev1.ResourceCPU, "3").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor default, 2 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					Priority(0).
					Queue("other").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "2").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("pretending-preemptor", "eng-beta").
					Priority(99).
					Queue("other").
					Request(corev1.ResourceCPU, "3").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"other-alpha": {"eng-alpha/preemptor"},
				"other-beta":  {"eng-beta/pretending-preemptor"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/a1": *utiltestingapi.MakeAdmission("other-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "2").
						Obj()).
					Obj(),
				"eng-beta/b1": *utiltestingapi.MakeAdmission("other-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "2").
						Obj()).
					Obj(),
			},
			wantSkippedPreemptions: map[string]int{
				"other-alpha": 0,
				"other-beta":  1,
			},
		},
		"not enough resources": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "100").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "100").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient quota for cpu in flavor default, previously considered podsets requests (0) + current podset request (100) > maximum capacity (50)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("100"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"sales": {"sales/new"},
			},
		},
		"container does not satisfy limitRange constraints": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "500m").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "500m").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonMisconfigured,
						Message:            `resources didn't satisfy LimitRange constraints: spec.podSets[0].template.spec.containers[0]: Invalid value: ["cpu"]: requests must not be above the limitRange max`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("500m"),
						},
					}).
					Obj(),
			},
			objects: []client.Object{
				utiltesting.MakeLimitRange("alpha", "sales").
					WithType(corev1.LimitTypeContainer).
					WithValue("Max", corev1.ResourceCPU, "300m").
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"sales": {"sales/new"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "new", kueue.WorkloadQuotaReservedReasonMisconfigured, corev1.EventTypeWarning).
					Message(fmt.Sprintf("%s: %s",
						workload.ErrLimitRangeConstraintsUnsatisfiedResources,
						field.Invalid(
							workload.PodSetsPath.Index(0).Child("template").Child("spec").Child("containers").Index(0),
							[]corev1.ResourceName{corev1.ResourceCPU},
							limitrange.RequestsMustNotBeAboveLimitRangeMaxMessage,
						).Error(),
					)).
					Obj(),
			},
		},
		"container resource requests exceed limits": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "200m").
						Limit(corev1.ResourceCPU, "100m").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "sales").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "200m").
						Limit(corev1.ResourceCPU, "100m").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonMisconfigured,
						Message:            `resources validation failed: spec.podSets[0].template.spec.containers[0]: Invalid value: ["cpu"]: requests must not exceed its limits`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("200m"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"sales": {"sales/new"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "new", kueue.WorkloadQuotaReservedReasonMisconfigured, corev1.EventTypeWarning).
					Message(fmt.Sprintf("%s: %s",
						workload.ErrInvalidWLResources,
						field.Invalid(
							workload.PodSetsPath.Index(0).Child("template").Child("spec").Child("containers").Index(0),
							[]corev1.ResourceName{corev1.ResourceCPU}, workload.RequestsMustNotExceedLimitMessage,
						).Error(),
					)).
					Obj(),
			},
		},
		"prefer reclamation over cq priority based preemption": {
			// Flavor 1, on-demand, requires preemption of workload in CQ.
			// Flavor 2, spot, requires preemption of workload in Cohort which
			// is borrowing from CQ.
			// Flavor 2 is a better assignment, so we preempt in it.
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("other-alpha").
					Cohort("other").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "10").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").Resource("gpu", "10").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("other-beta").
					Cohort("other").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").Resource("gpu", "0").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("other", "eng-alpha").ClusterQueue("other-alpha").Obj(),
				*utiltestingapi.MakeLocalQueue("other", "eng-beta").ClusterQueue("other-beta").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "eng-alpha").
					Priority(50).
					Queue("other").
					Request("gpu", "5").
					SimpleReserveQuota("other-alpha", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					Priority(50).
					Queue("other").
					Request("gpu", "5").
					SimpleReserveQuota("other-beta", "spot", now).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-alpha").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(100).
					Queue("other").
					Request("gpu", "6").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "eng-alpha").
					Priority(50).
					Queue("other").
					Request("gpu", "5").
					SimpleReserveQuota("other-alpha", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-alpha").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(100).
					Queue("other").
					Request("gpu", "6").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for gpu in flavor on-demand, 1 more needed, insufficient unused quota for gpu in flavor spot, 1 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"gpu": resource.MustParse("6"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					Priority(50).
					Queue("other").
					Request("gpu", "5").
					SimpleReserveQuota("other-beta", "spot", now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to reclamation within the cohort; preemptor path: /other/other-alpha; preemptee path: /other/other-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to reclamation within the cohort; preemptor path: /other/other-alpha; preemptee path: /other/other-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"other-alpha": {"eng-alpha/preemptor"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/a1": *utiltestingapi.MakeAdmission("other-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "on-demand", "5").
						Obj()).
					Obj(),
				"eng-beta/b1": *utiltestingapi.MakeAdmission("other-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "spot", "5").
						Obj()).
					Obj(),
			},
		},
		"prefer first preemption flavor when second flavor requires both reclaim and cq priority preemption": {
			// Flavor 1, on-demand, requires preemption of workload in CQ.
			// Flavor 2, spot, requires preemption of workload in Cohort and CQ
			// Since Flavor 2 doesn't improve the assignment, we prefer Flavor 1.
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("other-alpha").
					Cohort("other").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "10").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").Resource("gpu", "10").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("other-beta").
					Cohort("other").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").Resource("gpu", "0").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("other", "eng-alpha").ClusterQueue("other-alpha").Obj(),
				*utiltestingapi.MakeLocalQueue("other", "eng-beta").ClusterQueue("other-beta").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "eng-alpha").
					Priority(50).
					Queue("other").
					Request("gpu", "5").
					SimpleReserveQuota("other-alpha", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "eng-alpha").
					Priority(50).
					Queue("other").
					Request("gpu", "5").
					SimpleReserveQuota("other-alpha", "spot", now).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					Priority(50).
					Queue("other").
					Request("gpu", "5").
					SimpleReserveQuota("other-beta", "spot", now).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-alpha").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(100).
					Queue("other").
					Request("gpu", "6").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "eng-alpha").
					Priority(50).
					Queue("other").
					Request("gpu", "5").
					SimpleReserveQuota("other-alpha", "on-demand", now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /other/other-alpha; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /other/other-alpha; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "eng-alpha").
					Priority(50).
					Queue("other").
					Request("gpu", "5").
					SimpleReserveQuota("other-alpha", "spot", now).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-alpha").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(100).
					Queue("other").
					Request("gpu", "6").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for gpu in flavor on-demand, 1 more needed, insufficient unused quota for gpu in flavor spot, 6 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"gpu": resource.MustParse("6"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					Priority(50).
					Queue("other").
					Request("gpu", "5").
					SimpleReserveQuota("other-beta", "spot", now).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"other-alpha": {"eng-alpha/preemptor"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/a1": *utiltestingapi.MakeAdmission("other-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "on-demand", "5").
						Obj()).
					Obj(),
				"eng-alpha/a2": *utiltestingapi.MakeAdmission("other-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "spot", "5").
						Obj()).
					Obj(),
				"eng-beta/b1": *utiltestingapi.MakeAdmission("other-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "spot", "5").
						Obj()).
					Obj(),
			},
		},
		"prefer first preemption flavor when second flavor also requires cq preemption": {
			// Flavor 1, on-demand, requires preemption of workload in CQ
			// Flavor 2, spot, also requires preemption of workload in CQ,
			// since the borrowing workload in Cohort is too high priority.
			// Therefore, we choose Flavor 1.
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("other-alpha").
					Cohort("other").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "10").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").Resource("gpu", "10").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("other-beta").
					Cohort("other").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").Resource("gpu", "0").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("other", "eng-alpha").ClusterQueue("other-alpha").Obj(),
				*utiltestingapi.MakeLocalQueue("other", "eng-beta").ClusterQueue("other-beta").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "eng-alpha").
					Priority(50).
					Queue("other").
					Request("gpu", "6").
					SimpleReserveQuota("other-alpha", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "eng-alpha").
					Priority(50).
					Queue("other").
					Request("gpu", "5").
					SimpleReserveQuota("other-alpha", "spot", now).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					// b1 is too high priority for preemptor.
					Priority(9001).
					Queue("other").
					Request("gpu", "5").
					SimpleReserveQuota("other-beta", "spot", now).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-alpha").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(100).
					Queue("other").
					Request("gpu", "5").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "eng-alpha").
					Priority(50).
					Queue("other").
					Request("gpu", "6").
					SimpleReserveQuota("other-alpha", "on-demand", now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /other/other-alpha; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /other/other-alpha; preemptee path: /other/other-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "eng-alpha").
					Priority(50).
					Queue("other").
					Request("gpu", "5").
					SimpleReserveQuota("other-alpha", "spot", now).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-alpha").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Priority(100).
					Queue("other").
					Request("gpu", "5").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for gpu in flavor on-demand, 1 more needed, insufficient unused quota for gpu in flavor spot, 5 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"gpu": resource.MustParse("5"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "eng-beta").
					// b1 is too high priority for preemptor.
					Priority(9001).
					Queue("other").
					Request("gpu", "5").
					SimpleReserveQuota("other-beta", "spot", now).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"other-alpha": {"eng-alpha/preemptor"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/a1": *utiltestingapi.MakeAdmission("other-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "on-demand", "6").
						Obj()).
					Obj(),
				"eng-alpha/a2": *utiltestingapi.MakeAdmission("other-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "spot", "5").
						Obj()).
					Obj(),
				"eng-beta/b1": *utiltestingapi.MakeAdmission("other-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "spot", "5").
						Obj()).
					Obj(),
			},
		},
		"workload requiring reclaimation prioritized over wl in another full cq": {
			// Also see #3405.
			//
			// CQ2 is lending out capacity to its
			// Cohort. It has a pending workload, WL2,
			// that fits within nominal capacity, and a
			// reclaim policy set to any.
			//
			// CQ1 is using half of its capacity, and is
			// also lending out remaining capacity.
			//
			// CQ3 has no capacity of its own, and is
			// borrowing 10 nominal capacity.
			//
			// With a pending workloads WL1 and WL2 queued
			// in CQ1 and CQ2 respectively, we want to
			// make sure that the WL2 is processed first,
			// so that its preemption calculations are not
			// invalidated by CQ1's WL1, which won't fit
			// into its nominal capacity given the
			// admitted Admitted-Workload-1.
			//
			// As WL1 has an earlier creation timestamp
			// than WL2, there was a bug where it would
			// process first, reserving capacity which
			// invalidated WL2's preemption calculations,
			// blocking it indefinitely from reclaiming
			// its nominal capacity.
			//
			// We don't test legacy mode as it classifies
			// inadmissible/left different, and we will
			// delete that logic shortly.
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("CQ1").
					Cohort("other").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "10").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("CQ2").
					Cohort("other").
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "10").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("CQ3").
					Cohort("other").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "0").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq", "eng-alpha").ClusterQueue("CQ1").Obj(),
				*utiltestingapi.MakeLocalQueue("lq", "eng-beta").ClusterQueue("CQ2").Obj(),
				*utiltestingapi.MakeLocalQueue("lq", "eng-gamma").ClusterQueue("CQ3").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("Admitted-Workload-1", "eng-alpha").
					Queue("lq").
					Request("gpu", "5").
					SimpleReserveQuota("CQ1", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("WL1", "eng-alpha").
					Creation(now).
					Queue("lq").
					Request("gpu", "10").
					Obj(),
				*utiltestingapi.MakeWorkload("WL2", "eng-beta").
					UID("wl-WL2").
					JobUID("job-WL2").
					Creation(now.Add(time.Second)).
					Queue("lq").
					Request("gpu", "10").
					Obj(),
				*utiltestingapi.MakeWorkload("Admitted-Workload-2", "eng-gamma").
					Queue("lq").
					Priority(0).
					Request("gpu", "5").
					SimpleReserveQuota("CQ3", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("Admitted-Workload-3", "eng-gamma").
					Queue("lq").
					Priority(1).
					Request("gpu", "5").
					SimpleReserveQuota("CQ3", "on-demand", now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("Admitted-Workload-1", "eng-alpha").
					Queue("lq").
					Request("gpu", "5").
					SimpleReserveQuota("CQ1", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("WL1", "eng-alpha").
					Creation(now).
					Queue("lq").
					Request("gpu", "10").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for gpu in flavor on-demand, 5 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"gpu": resource.MustParse("10"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("WL2", "eng-beta").
					UID("wl-WL2").
					JobUID("job-WL2").
					Creation(now.Add(time.Second)).
					Queue("lq").
					Request("gpu", "10").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for gpu in flavor on-demand, 5 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"gpu": resource.MustParse("10"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("Admitted-Workload-2", "eng-gamma").
					Queue("lq").
					Priority(0).
					Request("gpu", "5").
					SimpleReserveQuota("CQ3", "on-demand", now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-WL2, JobUID: job-WL2) due to reclamation within the cohort; preemptor path: /other/CQ2; preemptee path: /other/CQ3",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-WL2, JobUID: job-WL2) due to reclamation within the cohort; preemptor path: /other/CQ2; preemptee path: /other/CQ3",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("Admitted-Workload-3", "eng-gamma").
					Queue("lq").
					Priority(1).
					Request("gpu", "5").
					SimpleReserveQuota("CQ3", "on-demand", now).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"CQ2": {"eng-beta/WL2"},
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"CQ1": {"eng-alpha/WL1"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/Admitted-Workload-1": *utiltestingapi.MakeAdmission("CQ1").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "on-demand", "5").
						Obj()).
					Obj(),
				"eng-gamma/Admitted-Workload-2": *utiltestingapi.MakeAdmission("CQ3").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "on-demand", "5").
						Obj()).
					Obj(),
				"eng-gamma/Admitted-Workload-3": *utiltestingapi.MakeAdmission("CQ3").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "on-demand", "5").
						Obj()).
					Obj(),
			},
		},
		// ClusterQueueA has 2 capacity, 1 admitted workload (req=1), and 1 pending workload (req=2)
		// ClusterQueueB has 0 capacity, and 1 pending workload (req=1)
		// Since ClusterQueueA knows it can reclaim capacity, it lets ClusterQueueB borrow.
		"capacity not blocked when lending clusterqueue can reclaim (ReclaimWithinCohort=Any)": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("ClusterQueueA").
					Cohort("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "2").Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				*utiltestingapi.MakeClusterQueue("ClusterQueueB").
					Cohort("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "0").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq", "eng-alpha").ClusterQueue("ClusterQueueA").Obj(),
				*utiltestingapi.MakeLocalQueue("lq", "eng-beta").ClusterQueue("ClusterQueueB").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "eng-alpha").
					Queue("lq").
					Request("gpu", "1").
					SimpleReserveQuota("ClusterQueueA", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-pending", "eng-alpha").
					Queue("lq").
					Request("gpu", "2").
					Obj(),
				*utiltestingapi.MakeWorkload("b1-pending", "eng-beta").
					Creation(now).
					Queue("lq").
					Request("gpu", "1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "eng-alpha").
					Queue("lq").
					Request("gpu", "1").
					SimpleReserveQuota("ClusterQueueA", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-pending", "eng-alpha").
					Queue("lq").
					Request("gpu", "2").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for gpu in flavor on-demand, 1 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"gpu": resource.MustParse("2"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1-pending", "eng-beta").
					Creation(now).
					Queue("lq").
					Request("gpu", "1").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue ClusterQueueB",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("ClusterQueueB").
							PodSets(
								utiltestingapi.MakePodSetAssignment("main").
									Assignment("gpu", "on-demand", "1").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
			wantLeft: nil,
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"ClusterQueueA": {"eng-alpha/a2-pending"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/a1-admitted": *utiltestingapi.MakeAdmission("ClusterQueueA").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "on-demand", "1").
						Obj()).
					Obj(),
				"eng-beta/b1-pending": *utiltestingapi.MakeAdmission("ClusterQueueB").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "on-demand", "1").
						Obj()).
					Obj(),
			},
		},
		// ClusterQueueA has 2 capacity, 1 admitted workload (req=1), and 1 pending workload (req=2)
		// ClusterQueueB has 0 capacity, and 1 pending workload (req=1)
		// Since ClusterQueueA is not sure that it can reclaim this capacity, it doesn't let ClusterQueueB borrow.
		"capacity blocked when lending clusterqueue not guaranteed to reclaim (ReclaimWithinCohort=LowerPriority)": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("ClusterQueueA").
					Cohort("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "2").Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					}).
					Obj(),
				*utiltestingapi.MakeClusterQueue("ClusterQueueB").
					Cohort("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "0").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq", "eng-alpha").ClusterQueue("ClusterQueueA").Obj(),
				*utiltestingapi.MakeLocalQueue("lq", "eng-beta").ClusterQueue("ClusterQueueB").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "eng-alpha").
					Queue("lq").
					Request("gpu", "1").
					SimpleReserveQuota("ClusterQueueA", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-pending", "eng-alpha").
					Queue("lq").
					Request("gpu", "2").
					Obj(),
				*utiltestingapi.MakeWorkload("b1-pending", "eng-beta").
					Creation(now).
					Queue("lq").
					Request("gpu", "1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "eng-alpha").
					Queue("lq").
					Request("gpu", "1").
					SimpleReserveQuota("ClusterQueueA", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-pending", "eng-alpha").
					Queue("lq").
					Request("gpu", "2").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for gpu in flavor on-demand, 1 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"gpu": resource.MustParse("2"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1-pending", "eng-beta").
					Creation(now).
					Queue("lq").
					Request("gpu", "1").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"gpu": resource.MustParse("1"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"ClusterQueueB": {"eng-beta/b1-pending"},
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"ClusterQueueA": {"eng-alpha/a2-pending"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/a1-admitted": *utiltestingapi.MakeAdmission("ClusterQueueA").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "on-demand", "1").
						Obj()).
					Obj(),
			},
		},
		// ClusterQueueA has 2 capacity, 1 admitted workload (req=1), and 1 pending workload (req=2)
		// ClusterQueueB has 0 capacity, and 1 pending workload (req=1)
		// Since ClusterQueueA is not sure that it can reclaim this capacity, it doesn't let ClusterQueueB borrow.
		"capacity blocked when lending clusterqueue not guaranteed to reclaim (ReclaimWithinCohort=Never)": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("ClusterQueueA").
					Cohort("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "2").Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyNever,
					}).
					Obj(),
				*utiltestingapi.MakeClusterQueue("ClusterQueueB").
					Cohort("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "0").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq", "eng-alpha").ClusterQueue("ClusterQueueA").Obj(),
				*utiltestingapi.MakeLocalQueue("lq", "eng-beta").ClusterQueue("ClusterQueueB").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "eng-alpha").
					Queue("lq").
					Request("gpu", "1").
					SimpleReserveQuota("ClusterQueueA", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-pending", "eng-alpha").
					Queue("lq").
					Request("gpu", "2").
					Obj(),
				*utiltestingapi.MakeWorkload("b1-pending", "eng-beta").
					Creation(now).
					Queue("lq").
					Request("gpu", "1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "eng-alpha").
					Queue("lq").
					Request("gpu", "1").
					SimpleReserveQuota("ClusterQueueA", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-pending", "eng-alpha").
					Queue("lq").
					Request("gpu", "2").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for gpu in flavor on-demand, 1 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"gpu": resource.MustParse("2"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1-pending", "eng-beta").
					Creation(now).
					Queue("lq").
					Request("gpu", "1").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"gpu": resource.MustParse("1"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"ClusterQueueB": {"eng-beta/b1-pending"},
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"ClusterQueueA": {"eng-alpha/a2-pending"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/a1-admitted": *utiltestingapi.MakeAdmission("ClusterQueueA").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "on-demand", "1").
						Obj()).
					Obj(),
			},
		},
		// ClusterQueueA uses 20 of its nominal 5 plus borrowing limit 5, so nothing is
		// reserved for a3-pending, which has no preemption candidates. c1-pending fits
		// the cohort only by preempting both a1-admitted and a2-admitted.
		"capacity reserved for a preemptor past the borrowing limit does not block preemption of its ClusterQueue": {
			// Orders a3-pending before c1-pending.
			featureGates: map[featuregate.Feature]bool{features.PrioritySortingWithinCohort: false},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("ClusterQueueA").
					Cohort("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "5", "5").Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyNever,
					}).
					Obj(),
				*utiltestingapi.MakeClusterQueue("ClusterQueueB").
					Cohort("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "16").Obj(),
					).
					Obj(),
				*utiltestingapi.MakeClusterQueue("ClusterQueueC").
					Cohort("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("gpu", "0").Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
						BorrowWithinCohort: &kueue.BorrowWithinCohort{
							Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
						},
					}).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq", "eng-alpha").ClusterQueue("ClusterQueueA").Obj(),
				*utiltestingapi.MakeLocalQueue("lq", "eng-beta").ClusterQueue("ClusterQueueC").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "eng-alpha").
					Queue("lq").
					Priority(100).
					Request("gpu", "10").
					SimpleReserveQuota("ClusterQueueA", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-admitted", "eng-alpha").
					Queue("lq").
					Priority(100).
					Request("gpu", "10").
					SimpleReserveQuota("ClusterQueueA", "on-demand", now).
					Obj(),
				*utiltestingapi.MakeWorkload("a3-pending", "eng-alpha").
					Creation(now.Add(-time.Second)).
					Queue("lq").
					Request("gpu", "4").
					Obj(),
				*utiltestingapi.MakeWorkload("c1-pending", "eng-beta").
					Creation(now).
					Queue("lq").
					Priority(200).
					Request("gpu", "21").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "eng-alpha").
					Queue("lq").
					Priority(100).
					Request("gpu", "10").
					SimpleReserveQuota("ClusterQueueA", "on-demand", now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: UNKNOWN, JobUID: UNKNOWN) due to reclamation within the cohort while borrowing; preemptor path: /root/ClusterQueueC; preemptee path: /root/ClusterQueueA",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.InCohortReclaimWhileBorrowingReason,
						Message:            "Preempted to accommodate a workload (UID: UNKNOWN, JobUID: UNKNOWN) due to reclamation within the cohort while borrowing; preemptor path: /root/ClusterQueueC; preemptee path: /root/ClusterQueueA",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-admitted", "eng-alpha").
					Queue("lq").
					Priority(100).
					Request("gpu", "10").
					SimpleReserveQuota("ClusterQueueA", "on-demand", now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: UNKNOWN, JobUID: UNKNOWN) due to reclamation within the cohort while borrowing; preemptor path: /root/ClusterQueueC; preemptee path: /root/ClusterQueueA",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.InCohortReclaimWhileBorrowingReason,
						Message:            "Preempted to accommodate a workload (UID: UNKNOWN, JobUID: UNKNOWN) due to reclamation within the cohort while borrowing; preemptor path: /root/ClusterQueueC; preemptee path: /root/ClusterQueueA",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a3-pending", "eng-alpha").
					Creation(now.Add(-time.Second)).
					Queue("lq").
					Request("gpu", "4").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for gpu in flavor on-demand, 4 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"gpu": resource.MustParse("4"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("c1-pending", "eng-beta").
					Creation(now).
					Queue("lq").
					Priority(200).
					Request("gpu", "21").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for gpu in flavor on-demand, 20 more needed. Pending the preemption of 2 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"gpu": resource.MustParse("21"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"ClusterQueueC": {"eng-beta/c1-pending"},
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"ClusterQueueA": {"eng-alpha/a3-pending"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/a1-admitted": *utiltestingapi.MakeAdmission("ClusterQueueA").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "on-demand", "10").
						Obj()).
					Obj(),
				"eng-alpha/a2-admitted": *utiltestingapi.MakeAdmission("ClusterQueueA").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("gpu", "on-demand", "10").
						Obj()).
					Obj(),
			},
		},
		//
		// Denote Cohorts in UPPERCASE, and ClusterQueues in lowercase.
		// quota is at GUARANTEED cohort
		//
		//             ROOT
		//          /        \
		//    GUARANTEED      best-effort
		//   /
		// guaranteed
		//
		"in a hierarchical cohort, workload borrowing less is scheduled first": {
			cohorts: []kueue.Cohort{
				*utiltestingapi.MakeCohort("root").Obj(),
				*utiltestingapi.MakeCohort("guaranteed").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "4").Obj(),
					).Parent("root").Obj(),
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("guaranteed").
					Cohort("guaranteed").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "0").Obj(),
					).Obj(),
				*utiltestingapi.MakeClusterQueue("best-effort").
					Cohort("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "0").Obj(),
					).Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq-guaranteed", "eng-alpha").ClusterQueue("guaranteed").Obj(),
				*utiltestingapi.MakeLocalQueue("lq-best-effort", "eng-alpha").ClusterQueue("best-effort").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("guaranteed", "eng-alpha").
					Queue("lq-guaranteed").
					Priority(0).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("best-effort", "eng-alpha").
					Queue("lq-best-effort").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("best-effort", "eng-alpha").
					Queue("lq-best-effort").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("guaranteed", "eng-alpha").
					Queue("lq-guaranteed").
					Priority(0).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue guaranteed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("guaranteed").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "4").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/guaranteed": *utiltestingapi.MakeAdmission("guaranteed", "one").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "4").
						Obj()).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"best-effort": {"eng-alpha/best-effort"},
			},
		},
		// In this test, the workload `new` cannot be assigned the first flavor
		// `on-demand` because the other workload `admitted` is using only the
		// nominal quota hence cannot be preempted. The flavorassigner detects
		// this and assigns the other flavor `spot` to the workload `new`.
		"don't assign flavor if there are no candidates for preemption": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cq1").
					Cohort("cohort").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						BorrowWithinCohort: &kueue.BorrowWithinCohort{
							Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
						},
					}).
					FlavorFungibility(kueue.FlavorFungibility{
						WhenCanPreempt: kueue.MayStopSearch,
						WhenCanBorrow:  kueue.MayStopSearch,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("1").Append().
							Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("1").Append().
							Obj(),
					).Obj(),
				*utiltestingapi.MakeClusterQueue("cq2").
					Cohort("cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("1").Append().
							Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("1").Append().
							Obj(),
					).Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq1", "eng-alpha").ClusterQueue("cq1").Obj(),
				*utiltestingapi.MakeLocalQueue("lq2", "eng-alpha").ClusterQueue("cq2").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("admitted", "eng-alpha").
					Queue("lq2").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq2", "on-demand", now.Add(-time.Second)).
					AdmittedAt(true, now).
					Priority(0).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("lq1").
					Request(corev1.ResourceCPU, "1").
					Priority(100).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("admitted", "eng-alpha").
					Queue("lq2").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq2", "on-demand", now.Add(-time.Second)).
					AdmittedAt(true, now).
					Priority(0).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "eng-alpha").
					Queue("lq1").
					Request(corev1.ResourceCPU, "1").
					Priority(100).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("main").
									Assignment(corev1.ResourceCPU, "spot", "1").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/new": *utiltestingapi.MakeAdmission("cq1").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "spot", "1").
						Obj()).
					Obj(),
				"eng-alpha/admitted": *utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "1").
						Obj()).
					Obj(),
			},
		},
		// Workload-slice scheduling test case.
		"workload-slice fits in single clusterQueue": {
			// workloads that will be returned by the fake.client.
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					ClusterName("worker-a").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 10).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "10000m").Count(10).Obj()).Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					ResourceVersion("1").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 15).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			// wantAssignments is a map of workload name to the status assignments expected to be in the cache after the scheduling cycle.
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "10").Count(10).Obj()).Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "15").Count(15).Obj()).Obj(),
			},
			// wantWorkloads an authoritative list of workloads expected in K8s API after the scheduling cycle.
			// This may not be the same as previous "want*" values due to the stabbed apply status invocations in the test.
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					ClusterName("worker-a").
					ResourceVersion("2").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 10).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "10000m").
								Count(10).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					ClusterName("worker-a").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("2").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 15).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "15000m").
								Count(15).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-2", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-1", kueue.WorkloadSliceReplaced, corev1.EventTypeNormal).Obj(),
			},
		},
		"workload-slice fits when growing PodSet precedes shrinking PodSet": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					ResourceVersion("1").
					Queue("main").
					PodSets(
						*utiltestingapi.MakePodSet("head", 10).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 10).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 30).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Generation(1).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("sales").PodSets(
						utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "10000m").Count(10).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "10000m").Count(10).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "30000m").Count(30).Obj(),
					).Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					ResourceVersion("1").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("main").
					PodSets(
						*utiltestingapi.MakePodSet("head", 10).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 30).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 10).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Generation(1).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("sales").PodSets(
					utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "10").Count(10).Obj(),
					utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "10").Count(10).Obj(),
					utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "30").Count(30).Obj(),
				).Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("sales").PodSets(
					utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "10").Count(10).Obj(),
					utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "30").Count(30).Obj(),
					utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "10").Count(10).Obj(),
				).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					ResourceVersion("2").
					Queue("main").
					PodSets(
						*utiltestingapi.MakePodSet("head", 10).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 10).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 30).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(
								utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "10000m").Count(10).Obj(),
								utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "10000m").Count(10).Obj(),
								utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "30000m").Count(30).Obj(),
							).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("2").
					Queue("main").
					PodSets(
						*utiltestingapi.MakePodSet("head", 10).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 30).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 10).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(
								utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "10000m").Count(10).Obj(),
								utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "30000m").Count(30).Obj(),
								utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "10000m").Count(10).Obj(),
							).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-2", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-1", kueue.WorkloadSliceReplaced, corev1.EventTypeNormal).Obj(),
			},
		},
		"workload-slice with partial replica scale up partially fits in single clusterQueue": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 30).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "30000m").Count(30).Obj()).Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						SetMinimumCount(40).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "30").Count(30).Obj()).Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "50").Count(50).Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					ResourceVersion("2").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 30).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "30000m").
								Count(30).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("2").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						SetMinimumCount(40).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "50000m").
								Count(50).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-2", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-1", kueue.WorkloadSliceReplaced, corev1.EventTypeNormal).Obj(),
			},
		},
		"workload-slice with partial replica scale up partially fits when a pod set shrinks below its live grant": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "7").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("head", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 4).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 2).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
						).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("head", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 1).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 6).SetMinimumCount(2).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
					).
					Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "5").Count(5).Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("head", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 4).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 2).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
						).
						Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("head", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 1).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 6).SetMinimumCount(2).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Admission(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "5").Count(5).Obj(),
						).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-2", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-1", kueue.WorkloadSliceReplaced, corev1.EventTypeNormal).Obj(),
			},
		},
		"workload-slice with partial replica scale up partially fits when partial preemption shrank the live grant below the minimum": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				// Partial preemption shrank foo-1 from 5 Pods to 1 and kept its minimum of 5.
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 5).SetMinimumCount(5).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 5).SetMinimumCount(5).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj()).
					Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 5).SetMinimumCount(5).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 5).SetMinimumCount(5).Request(corev1.ResourceCPU, "1").Obj()).
					Admission(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj()).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
		},
		"workload-slice with partial replica scale up does not partially scale up when feature is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: false,
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 30).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "30000m").Count(30).Obj()).Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						SetMinimumCount(40).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "30").Count(30).Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 30).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "30000m").
								Count(30).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						SetMinimumCount(40).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 10 more needed",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(
						kueue.PodSetRequest{
							Name: "one",
							Resources: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("60"),
							},
						},
					).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"sales": {"sales/foo-2"},
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
			},
		},
		"workload-slice with partial replica scale up does not partially scale up when annotation is not present": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 30).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "30000m").Count(30).Obj()).Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						SetMinimumCount(40).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "30").Count(30).Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 30).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "30000m").
								Count(30).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						SetMinimumCount(40).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 10 more needed",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(
						kueue.PodSetRequest{
							Name: "one",
							Resources: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("60"),
							},
						},
					).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"sales": {"sales/foo-2"},
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
			},
		},
		"workload-slice with partial replica scale up is not admitted when only the baseline fits": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "50000m").Count(50).Obj()).Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				// The whole quota is already running, so the only counts that fit are the ones
				// foo-1 holds. Retiring foo-1 for a slice of the same size buys the job nothing.
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						SetMinimumCount(50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "50").Count(50).Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "50000m").
								Count(50).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						SetMinimumCount(50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 10 more needed",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(
						kueue.PodSetRequest{
							Name: "one",
							Resources: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("60"),
							},
						},
					).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"sales": {"sales/foo-2"},
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
			},
		},
		"workload-slice with partial replica scale up admits the baseline when the predecessor is not admitted": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("sales").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "50000m").
							Count(50).
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						SetMinimumCount(50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("sales").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "50").
						Count(50).
						Obj()).
					Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("sales").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "50").
						Count(50).
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					ResourceVersion("2").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "50000m").
								Count(50).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "AdmittedByTest",
						Message:            "Admitted by ClusterQueue sales",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("2").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						SetMinimumCount(50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "50000m").
								Count(50).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
		},
		"workload-slice with partial replica scale up stays pending without progress when the predecessor is a replacement that only holds quota": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "6").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 3).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 4).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-3", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-2").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-2": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 3).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 4).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-3", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-2").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set workers-a: insufficient unused quota for cpu in flavor default, 3 more needed; couldn't assign flavors to pod set workers-b: insufficient unused quota for cpu in flavor default, 4 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(
						kueue.PodSetRequest{
							Name: "workers-a",
							Resources: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("5"),
							},
						},
						kueue.PodSetRequest{
							Name: "workers-b",
							Resources: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("5"),
							},
						},
					).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"partial-cq": {"sales/foo-3"},
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-3", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
			},
		},
		"workload-slice with partial replica scale up keeps the live grant and grows when the predecessor is a replacement that only holds quota": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "7").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 3).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 4).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-3", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-2").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-2": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
					).
					Obj(),
				"sales/foo-3": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "3").Count(3).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 3).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 4).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-3", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-2").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Admission(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "3").Count(3).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-3", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-3", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-2", kueue.WorkloadSliceReplaced, corev1.EventTypeNormal).Obj(),
			},
		},
		"workload-slice with partial replica scale up admits from the minimum count when the predecessor is an initial slice that only holds quota": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "6").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 3).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 4).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
					).
					Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "5").Count(5).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 3).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 4).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Admission(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "5").Count(5).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
						).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-2", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-1", kueue.WorkloadSliceReplaced, corev1.EventTypeNormal).Obj(),
			},
		},
		"workload-slice with partial replica scale up readmits the baseline once the replaced slice is gone": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			// foo-1 was evicted, so nothing is running to grow on top of and the minimum counts
			// are the size the job was last running at. Recovering that size is not a scale-up,
			// and must not be held to a scale-up's progress requirement.
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						SetMinimumCount(50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-2": *utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "50").Count(50).Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("2").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						SetMinimumCount(50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "50000m").
								Count(50).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-2", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload-slice with partial replica scale up preempts for the partially admitted count": {
			// Preemption has to size the replacement at its partially admitted count:
			// all 11 Pods never fit in 7 CPUs, but 7 do once victim is gone.
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "7").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("victim", "sales").
					Priority(-1).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "4").
							Count(4).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "3").
							Count(3).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					UID("wl-foo-2").
					JobUID("job-foo").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 11).
						SetMinimumCount(3).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "3").
							Count(3).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					UID("wl-foo-2").
					JobUID("job-foo").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 11).
						SetMinimumCount(3).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 4 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name:      "one",
						Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("11")},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("victim", "sales").
					Priority(-1).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "4").
							Count(4).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-foo-2, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /partial-cq; preemptee path: /partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-foo-2, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /partial-cq; preemptee path: /partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"partial-cq": {"sales/foo-2"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "3").
						Count(3).
						Obj()).
					Obj(),
				"sales/victim": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "4").
						Count(4).
						Obj()).
					Obj(),
			},
		},
		// cq-b only borrows, so the replacement is processed first and b1
		// must see the 2 CPUs the cohort really has left.
		"workload-slice replacement: a later entry does not reuse the replaced slice's quota": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cq-a").
					Cohort("slice-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("cq-b").
					Cohort("slice-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0", "10").Obj()).
					Obj(),
			},
			additionalLocalQueues: sliceLocalQueues,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").
					Queue("lq-a").
					Creation(now.Add(-4*time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 6).Request(corev1.ResourceCPU, "1").Obj()).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "6").
							Count(6).
							Obj()).
						Obj(), now.Add(-4*time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("grow", "default").
					Queue("lq-a").
					Creation(now.Add(-3*time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 8).Request(corev1.ResourceCPU, "1").Obj()).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("lq-b").
					Creation(now.Add(-2 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 4).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("lq-b").
					Creation(now.Add(-2 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 4).Request(corev1.ResourceCPU, "1").Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name:      "one",
						Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("grow", "default").
					Queue("lq-a").
					Creation(now.Add(-3*time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 8).Request(corev1.ResourceCPU, "1").Obj()).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(utiltestingapi.MakeAdmission("cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "8").
							Count(8).
							Obj()).
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("old", "default").
					Queue("lq-a").
					Creation(now.Add(-4*time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 6).Request(corev1.ResourceCPU, "1").Obj()).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "6").
							Count(6).
							Obj()).
						Obj(), now.Add(-4*time.Minute)).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/old": *utiltestingapi.MakeAdmission("cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "6").
						Count(6).
						Obj()).
					Obj(),
				"default/grow": *utiltestingapi.MakeAdmission("cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "8").
						Count(8).
						Obj()).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq-b": {"default/b1"},
			},
		},
		"workload-slice replacement control: a later entry after an ordinary workload of the same net size": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cq-a").
					Cohort("slice-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("cq-b").
					Cohort("slice-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0", "10").Obj()).
					Obj(),
			},
			additionalLocalQueues: sliceLocalQueues,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").
					Queue("lq-a").
					Creation(now.Add(-4*time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 6).Request(corev1.ResourceCPU, "1").Obj()).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "6").
							Count(6).
							Obj()).
						Obj(), now.Add(-4*time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("grow", "default").
					Queue("lq-a").
					Creation(now.Add(-3 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 2).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("lq-b").
					Creation(now.Add(-2 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 4).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("lq-b").
					Creation(now.Add(-2 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 4).Request(corev1.ResourceCPU, "1").Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name:      "one",
						Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("grow", "default").
					Queue("lq-a").
					Creation(now.Add(-3 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 2).Request(corev1.ResourceCPU, "1").Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(utiltestingapi.MakeAdmission("cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "2").
							Count(2).
							Obj()).
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("old", "default").
					Queue("lq-a").
					Creation(now.Add(-4*time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 6).Request(corev1.ResourceCPU, "1").Obj()).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "6").
							Count(6).
							Obj()).
						Obj(), now.Add(-4*time.Minute)).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/old": *utiltestingapi.MakeAdmission("cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "6").
						Count(6).
						Obj()).
					Obj(),
				"default/grow": *utiltestingapi.MakeAdmission("cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "2").
						Count(2).
						Obj()).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq-b": {"default/b1"},
			},
		},
		// b1 fits within cq-b's nominal quota, so it is processed first and
		// the replacement's own fit check sees a cohort with no room left.
		"workload-slice replacement: the replacement's own fit does not reuse the replaced slice's quota": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cq-a").
					Cohort("slice-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "6").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("cq-b").
					Cohort("slice-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4", "10").Obj()).
					Obj(),
			},
			additionalLocalQueues: sliceLocalQueues,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").
					Queue("lq-a").
					Creation(now.Add(-4*time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 6).Request(corev1.ResourceCPU, "1").Obj()).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "6").
							Count(6).
							Obj()).
						Obj(), now.Add(-4*time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("grow", "default").
					Queue("lq-a").
					Creation(now.Add(-3*time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 8).Request(corev1.ResourceCPU, "1").Obj()).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("lq-b").
					Creation(now.Add(-2 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 4).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("lq-b").
					Creation(now.Add(-2 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 4).Request(corev1.ResourceCPU, "1").Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq-b",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(utiltestingapi.MakeAdmission("cq-b").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "4").
							Count(4).
							Obj()).
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("grow", "default").
					Queue("lq-a").
					Creation(now.Add(-3*time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 8).Request(corev1.ResourceCPU, "1").Obj()).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name:      "one",
						Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("old", "default").
					Queue("lq-a").
					Creation(now.Add(-4*time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 6).Request(corev1.ResourceCPU, "1").Obj()).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "6").
							Count(6).
							Obj()).
						Obj(), now.Add(-4*time.Minute)).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/old": *utiltestingapi.MakeAdmission("cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "6").
						Count(6).
						Obj()).
					Obj(),
				"default/b1": *utiltestingapi.MakeAdmission("cq-b").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "4").
						Count(4).
						Obj()).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq-a": {"default/grow"},
			},
		},
		// ClusterQueues are ranked by their share after admission: cq-a would
		// borrow 2 for grow's increase and cq-b 3 for b1, so grow goes first
		// and b1 no longer fits.
		"workload-slice replacement: fair sharing ranks the replacement by its increase": {
			enableFairSharing: true,
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cq-a").
					Cohort("slice-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("cq-b").
					Cohort("slice-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("cq-c").
					Cohort("slice-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").Obj()).
					Obj(),
			},
			additionalLocalQueues: sliceLocalQueues,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").
					Queue("lq-a").
					Creation(now.Add(-4*time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 4).Request(corev1.ResourceCPU, "1").Obj()).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "4").
							Count(4).
							Obj()).
						Obj(), now.Add(-4*time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("grow", "default").
					Queue("lq-a").
					Creation(now.Add(-3*time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 6).Request(corev1.ResourceCPU, "1").Obj()).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("lq-b").
					Creation(now.Add(-5 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 6).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("lq-b").
					Creation(now.Add(-5 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 6).Request(corev1.ResourceCPU, "1").Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name:      "one",
						Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("6")},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("grow", "default").
					Queue("lq-a").
					Creation(now.Add(-3*time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 6).Request(corev1.ResourceCPU, "1").Obj()).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(utiltestingapi.MakeAdmission("cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "6").
							Count(6).
							Obj()).
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("old", "default").
					Queue("lq-a").
					Creation(now.Add(-4*time.Minute)).
					PodSets(*utiltestingapi.MakePodSet("one", 4).Request(corev1.ResourceCPU, "1").Obj()).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "4").
							Count(4).
							Obj()).
						Obj(), now.Add(-4*time.Minute)).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/old": *utiltestingapi.MakeAdmission("cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "4").
						Count(4).
						Obj()).
					Obj(),
				"default/grow": *utiltestingapi.MakeAdmission("cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "6").
						Count(6).
						Obj()).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq-b": {"default/b1"},
			},
		},
		"pending admission check with nofit and fit flavors": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("pending-check", "eng-beta").
					Queue("main").
					Request(corev1.ResourceCPU, "80").
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "check",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-beta/pending-check": {
					ClusterQueue: "eng-beta",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "80").
							Obj(),
					},
				},
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("pending-check", "eng-beta").
					Queue("main").
					Request(corev1.ResourceCPU, "80").
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "check",
						State: kueue.CheckStatePending,
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-beta").
							PodSets(
								utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
									Assignment(corev1.ResourceCPU, "spot", "80").
									Obj(),
							).
							Obj(),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue eng-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonUnsatisfiedAdmissionChecks,
						Message:            "The workload has not all checks ready",
						LastTransitionTime: metav1.NewTime(now),
					}).Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("eng-beta", "pending-check", "QuotaReserved", corev1.EventTypeNormal).
					Message("Quota reserved in ClusterQueue eng-beta, wait time since queued was 9223372037s; " +
						"Flavors considered: main: on-demand(NoFit;insufficient quota for cpu in flavor on-demand, " +
						"previously considered podsets requests (0) + current podset request (80) > maximum capacity (60)), spot(Fit;borrow=1)").Obj(),
			},
		},
		"admit to second flavor when first needs preemption; WhenCanPreempt: TryNextFlavor": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("preempt-attempts-cq").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					FlavorFungibility(kueue.FlavorFungibility{
						WhenCanPreempt: kueue.TryNextFlavor,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "1").Obj(),
					).Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("preempt-attempts-lq", "eng-alpha").ClusterQueue("preempt-attempts-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("blocker", "eng-alpha").
					Queue("preempt-attempts-lq").
					Request(corev1.ResourceCPU, "1").
					Priority(50).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("preempt-attempts-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("test-wl", "eng-alpha").
					Queue("preempt-attempts-lq").
					Request(corev1.ResourceCPU, "1").
					Priority(100).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("blocker", "eng-alpha").
					Queue("preempt-attempts-lq").
					Request(corev1.ResourceCPU, "1").
					Priority(50).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("preempt-attempts-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("test-wl", "eng-alpha").
					Queue("preempt-attempts-lq").
					Request(corev1.ResourceCPU, "1").
					Priority(100).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue preempt-attempts-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(utiltestingapi.MakeAdmission("preempt-attempts-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "spot", "1").
								Obj()).
						Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/test-wl": {
					ClusterQueue: "preempt-attempts-cq",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("main").Assignment(corev1.ResourceCPU, "spot", "1").Obj(),
					},
				},
				"eng-alpha/blocker": {
					ClusterQueue: "preempt-attempts-cq",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("main").Assignment(corev1.ResourceCPU, "on-demand", "1").Obj(),
					},
				},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("eng-alpha", "test-wl", "QuotaReserved", corev1.EventTypeNormal).
					Message("Quota reserved in ClusterQueue preempt-attempts-cq, wait time since queued was 9223372037s; Flavors considered: main: on-demand(preemptionMode=Preempt;insufficient unused quota for cpu in flavor on-demand, 1 more needed)").
					Obj(),
				utiltesting.MakeEventRecord("eng-alpha", "test-wl", "Admitted", corev1.EventTypeNormal).
					Message("Admitted by ClusterQueue preempt-attempts-cq, wait time since reservation was 0s").
					Obj(),
			},
		},
		"admit workload with zero-quantity request for resource not in ClusterQueue": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("zero-resource-wl", "sales").
					Queue("main").
					Request(corev1.ResourceCPU, "1").
					Request("example.com/gpu", "0").
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/zero-resource-wl": {
					ClusterQueue: "sales",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("main").
							Assignment(corev1.ResourceCPU, "default", "1000m").
							Obj(),
					},
				},
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("zero-resource-wl", "sales").
					Queue("main").
					Request(corev1.ResourceCPU, "1").
					Request("example.com/gpu", "0").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue sales",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(utiltestingapi.MakeAdmission("sales").
						PodSets(
							utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1000m").
								Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "zero-resource-wl", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "zero-resource-wl", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"preempt when workload requests zero of a resource not defined in ClusterQueue": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("preempt-zero-gpu-cq").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "4").Obj(),
					).Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("preempt-zero-gpu-lq", "sales").ClusterQueue("preempt-zero-gpu-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("preemptor", "sales").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Queue("preempt-zero-gpu-lq").
					Request(corev1.ResourceCPU, "2").
					Request("example.com/gpu", "0").
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority", "sales").
					Priority(-1).
					Queue("preempt-zero-gpu-lq").
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("preempt-zero-gpu-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "4000m").
							Obj()).
						Obj(), now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-priority", "sales").
					Priority(-1).
					Queue("preempt-zero-gpu-lq").
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("preempt-zero-gpu-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "4000m").
							Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /preempt-zero-gpu-cq; preemptee path: /preempt-zero-gpu-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-preemptor, JobUID: job-preemptor) due to prioritization in the ClusterQueue; preemptor path: /preempt-zero-gpu-cq; preemptee path: /preempt-zero-gpu-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "sales").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Queue("preempt-zero-gpu-lq").
					Request(corev1.ResourceCPU, "2").
					Request("example.com/gpu", "0").
					ResourceRequests(kueue.PodSetRequest{
						Name: kueue.DefaultPodSetName,
						Resources: corev1.ResourceList{
							corev1.ResourceCPU:                     resource.MustParse("2"),
							corev1.ResourceName("example.com/gpu"): resource.MustParse("0"),
						},
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor default, 2 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/low-priority": {
					ClusterQueue: "preempt-zero-gpu-cq",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("main").
							Assignment(corev1.ResourceCPU, "default", "4000m").
							Obj(),
					},
				},
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"preempt-zero-gpu-cq": {"sales/preemptor"},
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "low-priority", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "low-priority", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "preemptor", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "preemptor", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
			},
		},
		"PreemptionOverBorrowing preference: preempt in first flavor instead of borrowing in second": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("pob-cq").
					Cohort("pob-cohort").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					FlavorFungibility(kueue.FlavorFungibility{
						WhenCanBorrow:  kueue.TryNextFlavor,
						WhenCanPreempt: kueue.TryNextFlavor,
						Preference:     new(kueue.PreemptionOverBorrowing),
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "5", "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "0", "5").Obj(),
					).Obj(),
				*utiltestingapi.MakeClusterQueue("pob-lender").
					Cohort("pob-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "5").Obj(),
					).Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("pob-queue", "default").ClusterQueue("pob-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-pob", "default").
					Queue("pob-queue").
					Priority(-1).
					Request(corev1.ResourceCPU, "5").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("pob-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "5000m").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("high-pob", "default").
					UID("wl-high-pob").
					JobUID("job-high-pob").
					Queue("pob-queue").
					Priority(0).
					Request(corev1.ResourceCPU, "5").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high-pob", "default").
					UID("wl-high-pob").
					JobUID("job-high-pob").
					Queue("pob-queue").
					Priority(0).
					Request(corev1.ResourceCPU, "5").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor on-demand, 5 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: kueue.DefaultPodSetName,
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("5"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-pob", "default").
					Queue("pob-queue").
					Priority(-1).
					Request(corev1.ResourceCPU, "5").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("pob-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "5000m").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-high-pob, JobUID: job-high-pob) due to prioritization in the ClusterQueue; preemptor path: /pob-cohort/pob-cq; preemptee path: /pob-cohort/pob-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-high-pob, JobUID: job-high-pob) due to prioritization in the ClusterQueue; preemptor path: /pob-cohort/pob-cq; preemptee path: /pob-cohort/pob-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"pob-cq": {"default/high-pob"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/low-pob": *utiltestingapi.MakeAdmission("pob-cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "5000m").
						Obj()).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "low-pob", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "low-pob", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "high-pob", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "high-pob", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
			},
		},
		// pobmix-cq borrows cpu from pobmix-lender, which has no memory to lend,
		// so the same flavor needs both borrowing (cpu) and preemption (memory).
		"PreemptionOverBorrowing preference: preempt for one resource while borrowing another in the same flavor": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("pobmix-cq").
					Cohort("pobmix-cohort").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					FlavorFungibility(kueue.FlavorFungibility{
						WhenCanBorrow:  kueue.TryNextFlavor,
						WhenCanPreempt: kueue.TryNextFlavor,
						Preference:     new(kueue.PreemptionOverBorrowing),
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "4").
							Resource(corev1.ResourceMemory, "4Gi").Obj(),
					).Obj(),
				*utiltestingapi.MakeClusterQueue("pobmix-lender").
					Cohort("pobmix-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "4").
							Resource(corev1.ResourceMemory, "0").Obj(),
					).Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("pobmix-queue", "default").ClusterQueue("pobmix-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-pobmix", "default").
					Queue("pobmix-queue").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "4Gi").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("pobmix-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Assignment(corev1.ResourceMemory, "on-demand", "4Gi").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("high-pobmix", "default").
					UID("wl-high-pobmix").
					JobUID("job-high-pobmix").
					Queue("pobmix-queue").
					Priority(0).
					Request(corev1.ResourceCPU, "6").
					Request(corev1.ResourceMemory, "2Gi").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high-pobmix", "default").
					UID("wl-high-pobmix").
					JobUID("job-high-pobmix").
					Queue("pobmix-queue").
					Priority(0).
					Request(corev1.ResourceCPU, "6").
					Request(corev1.ResourceMemory, "2Gi").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for memory in flavor on-demand, 2Gi more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: kueue.DefaultPodSetName,
						Resources: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("6"),
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-pobmix", "default").
					Queue("pobmix-queue").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "4Gi").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("pobmix-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "1").
							Assignment(corev1.ResourceMemory, "on-demand", "4Gi").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-high-pobmix, JobUID: job-high-pobmix) due to prioritization in the ClusterQueue; preemptor path: /pobmix-cohort/pobmix-cq; preemptee path: /pobmix-cohort/pobmix-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-high-pobmix, JobUID: job-high-pobmix) due to prioritization in the ClusterQueue; preemptor path: /pobmix-cohort/pobmix-cq; preemptee path: /pobmix-cohort/pobmix-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"pobmix-cq": {"default/high-pobmix"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/low-pobmix": *utiltestingapi.MakeAdmission("pobmix-cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "1").
						Assignment(corev1.ResourceMemory, "on-demand", "4Gi").
						Obj()).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "low-pobmix", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "low-pobmix", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "high-pobmix", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "high-pobmix", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
			},
		},
		//     nopc-root (spot: 5)
		//         |
		//     nopc-mid
		//      /      \
		// nopc-cq    nopc-sibling (on-demand: 5, idle)
		//
		// The on-demand flavor of nopc-cq is exhausted and cannot borrow, and
		// preemption finds no candidates because the admitted workload has the same
		// priority. The idle sibling keeps on-demand sourceable one level higher than
		// spot, so under PreemptionOverBorrowing the shallower borrowing level must not
		// let the unschedulable on-demand flavor outrank spot, which fits.
		"PreemptionOverBorrowing preference: select fitting second flavor over first flavor with no preemption candidates": {
			cohorts: []kueue.Cohort{
				*utiltestingapi.MakeCohort("nopc-root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "5").Obj(),
					).Obj(),
				*utiltestingapi.MakeCohort("nopc-mid").Parent("nopc-root").Obj(),
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("nopc-cq").
					Cohort("nopc-mid").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					FlavorFungibility(kueue.FlavorFungibility{
						WhenCanBorrow:  kueue.TryNextFlavor,
						WhenCanPreempt: kueue.TryNextFlavor,
						Preference:     new(kueue.PreemptionOverBorrowing),
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("5").BorrowingLimit("0").Append().
							Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "0").Obj(),
					).Obj(),
				*utiltestingapi.MakeClusterQueue("nopc-sibling").
					Cohort("nopc-mid").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "5").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "0").Obj(),
					).Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("nopc-queue", "default").ClusterQueue("nopc-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("admitted-nopc", "default").
					Queue("nopc-queue").
					Priority(0).
					Request(corev1.ResourceCPU, "5").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("nopc-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "5000m").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("pending-nopc", "default").
					Queue("nopc-queue").
					Priority(0).
					Request(corev1.ResourceCPU, "5").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("admitted-nopc", "default").
					Queue("nopc-queue").
					Priority(0).
					Request(corev1.ResourceCPU, "5").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("nopc-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "5000m").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("pending-nopc", "default").
					Queue("nopc-queue").
					Priority(0).
					Request(corev1.ResourceCPU, "5").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue nopc-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("nopc-cq").
							PodSets(
								utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
									Assignment(corev1.ResourceCPU, "spot", "5000m").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/admitted-nopc": *utiltestingapi.MakeAdmission("nopc-cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "5000m").
						Obj()).
					Obj(),
				"default/pending-nopc": *utiltestingapi.MakeAdmission("nopc-cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "spot", "5000m").
						Obj()).
					Obj(),
			},
		},
		"BorrowingOverPreemption preference: borrow in second flavor instead of preempting in first": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("bop-cq").
					Cohort("bop-cohort").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					FlavorFungibility(kueue.FlavorFungibility{
						WhenCanBorrow:  kueue.TryNextFlavor,
						WhenCanPreempt: kueue.TryNextFlavor,
						Preference:     new(kueue.BorrowingOverPreemption),
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "5", "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "0", "5").Obj(),
					).Obj(),
				*utiltestingapi.MakeClusterQueue("bop-lender").
					Cohort("bop-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "5").Obj(),
					).Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("bop-queue", "default").ClusterQueue("bop-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-bop", "default").
					Queue("bop-queue").
					Priority(-1).
					Request(corev1.ResourceCPU, "5").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("bop-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "5000m").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("high-bop", "default").
					Queue("bop-queue").
					Priority(0).
					Request(corev1.ResourceCPU, "5").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high-bop", "default").
					Queue("bop-queue").
					Priority(0).
					Request(corev1.ResourceCPU, "5").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue bop-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(utiltestingapi.MakeAdmission("bop-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "spot", "5000m").
								Obj()).
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("low-bop", "default").
					Queue("bop-queue").
					Priority(-1).
					Request(corev1.ResourceCPU, "5").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("bop-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "5000m").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/low-bop": *utiltestingapi.MakeAdmission("bop-cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "5000m").
						Obj()).
					Obj(),
				"default/high-bop": *utiltestingapi.MakeAdmission("bop-cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "spot", "5000m").
						Obj()).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "high-bop", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "high-bop", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"block preemptions and signal `BlockedOnPreemptionGates` when a preemption gate is present": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("preemptor", "eng-beta").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Queue("main").
					Request("example.com/gpu", "20").
					PreemptionGates(kueue.PreemptionGate{Name: "gate"}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority", "eng-beta").
					UID("low-priority").
					Priority(-1).
					Request("example.com/gpu", "20").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment("example.com/gpu", "model-a", "20").
							Obj()).
						Obj(), now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-priority", "eng-beta").
					UID("low-priority").
					Priority(-1).
					Request("example.com/gpu", "20").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment("example.com/gpu", "model-a", "20").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-beta").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Queue("main").
					Request("example.com/gpu", "20").
					PreemptionGates(kueue.PreemptionGate{Name: "gate"}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.PreemptionGated,
						Message:            "Workload requires preemption, but it's gated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadBlockedOnPreemptionGates,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.PreemptionGated,
						Message:            "Workload requires preemption, but it's gated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"example.com/gpu": resource.MustParse("20"),
						},
					}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-beta/low-priority": {
					ClusterQueue: "eng-beta",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("main").
							Assignment("example.com/gpu", "model-a", "20").
							Obj(),
					},
				},
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"eng-beta": {"eng-beta/preemptor"},
			},
		},
		"do not signal `BlockedOnPreemptionGates` when a preemption gate is present, but the workload fits without preemption": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("preemptor", "eng-beta").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Queue("main").
					Request("example.com/gpu", "20").
					PreemptionGates(kueue.PreemptionGate{Name: "gate"}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("preemptor", "eng-beta").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Queue("main").
					Request("example.com/gpu", "20").
					PreemptionGates(kueue.PreemptionGate{Name: "gate"}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment("example.com/gpu", "model-a", "20").
							Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-beta/preemptor": {
					ClusterQueue: "eng-beta",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("main").
							Assignment("example.com/gpu", "model-a", "20").
							Obj(),
					},
				},
			},
		},
		"do not signal `BlockedOnPreemptionGates` when a preemption gate is present, but the workload had nothing to preempt": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("preemptor", "eng-beta").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Queue("main").
					Request("example.com/gpu", "20").
					PreemptionGates(kueue.PreemptionGate{Name: "gate"}).
					Obj(),
				*utiltestingapi.MakeWorkload("high-priority", "eng-beta").
					UID("high-priority").
					Priority(1).
					Request("example.com/gpu", "20").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment("example.com/gpu", "model-a", "20").
							Obj()).
						Obj(), now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high-priority", "eng-beta").
					UID("high-priority").
					Priority(1).
					Request("example.com/gpu", "20").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-beta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment("example.com/gpu", "model-a", "20").
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "eng-beta").
					UID("wl-preemptor").
					JobUID("job-preemptor").
					Queue("main").
					Request("example.com/gpu", "20").
					PreemptionGates(kueue.PreemptionGate{Name: "gate"}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for example.com/gpu in flavor model-a, 20 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							"example.com/gpu": resource.MustParse("20"),
						},
					}).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-beta/high-priority": {
					ClusterQueue: "eng-beta",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment("main").
							Assignment("example.com/gpu", "model-a", "20").
							Obj(),
					},
				},
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"eng-beta": {"eng-beta/preemptor"},
			},
		},
		"prevent integer overflow when sum of requests over podsets exceeds MaxInt64": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("overflow-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "10000").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("overflow-queue", "default").ClusterQueue("overflow-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("vuln-wl", "default").
					Queue("overflow-queue").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "1000000m").Obj(),
						*utiltestingapi.MakePodSet("ps2", 1).Request(corev1.ResourceCPU, "9223372036854775000m").Obj(),
					).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("vuln-wl", "default").
					Queue("overflow-queue").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "1000000m").Obj(),
						*utiltestingapi.MakePodSet("ps2", 1).Request(corev1.ResourceCPU, "9223372036854775000m").Obj(),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message:            "couldn't assign flavors to pod set ps2: insufficient quota for cpu in flavor default, previously considered podsets requests (1k) + current podset request (9223372036854775) > maximum capacity (10k)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "ps1",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1000000m"),
						},
					}, kueue.PodSetRequest{
						Name: "ps2",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("9223372036854775000m"),
						},
					}).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"overflow-cq": {"default/vuln-wl"},
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "vuln-wl", kueue.WorkloadQuotaReservedReasonExceedsMaxQuota, corev1.EventTypeWarning).Obj(),
			},
		},
		"prevent integer overflow in ResourceValue conversion to MilliValue": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("overflow-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("overflow-queue", "default").ClusterQueue("overflow-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("vuln-wl", "default").
					Queue("overflow-queue").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "9223372036854776").Obj(),
					).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("vuln-wl", "default").
					Queue("overflow-queue").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "9223372036854776").Obj(),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message:            "couldn't assign flavors to pod set ps1: insufficient quota for cpu in flavor default, previously considered podsets requests (0) + current podset request (9223372036854776) > maximum capacity (10)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "ps1",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("9223372036854776"),
						},
					}).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"overflow-cq": {"default/vuln-wl"},
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "vuln-wl", kueue.WorkloadQuotaReservedReasonExceedsMaxQuota, corev1.EventTypeWarning).Obj(),
			},
		},
		// 7 x 1.4e18 is 9.8e18. The old int64 total saturated at MaxInt64, which
		// equals this quota, so the workload was admitted. The exact total does not fit.
		"a podset total past int64 stays pending against a MaxInt64 quota": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("overflow-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource("example.com/gpu", "9223372036854775807").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("overflow-queue", "default").ClusterQueue("overflow-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("overflow-wl", "default").
					Queue("overflow-queue").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 7).
						Request("example.com/gpu", "1400000000000000000").Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("overflow-wl", "default").
					Queue("overflow-queue").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 7).
						Request("example.com/gpu", "1400000000000000000").Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient quota for example.com/gpu in flavor default, previously considered podsets requests (0) + current podset request (9800000000000000000) > maximum capacity (9223372036854775807)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: kueue.DefaultPodSetName,
						Resources: corev1.ResourceList{
							"example.com/gpu": resource.MustParse("9223372036854775807"),
						},
					}).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"overflow-cq": {"default/overflow-wl"},
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "overflow-wl", kueue.WorkloadQuotaReservedReasonExceedsMaxQuota, corev1.EventTypeWarning).Obj(),
			},
		},
		// 7 x (MaxInt64/7) is exactly MaxInt64, so a total on the ceiling is still admitted.
		"a podset total of exactly MaxInt64 is admitted": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("overflow-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource("example.com/gpu", "9223372036854775807").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("overflow-queue", "default").ClusterQueue("overflow-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("exact-wl", "default").
					Queue("overflow-queue").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 7).
						Request("example.com/gpu", "1317624576693539401").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/exact-wl": {
					ClusterQueue: "overflow-cq",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment("example.com/gpu", "default", "9223372036854775807").
							Count(7).
							Obj(),
					},
				},
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("exact-wl", "default").
					Queue("overflow-queue").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 7).
						Request("example.com/gpu", "1317624576693539401").Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue overflow-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(utiltestingapi.MakeAdmission("overflow-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment("example.com/gpu", "default", "9223372036854775807").
							Count(7).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "exact-wl", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "exact-wl", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		// 2 x 4E is 8E. Each ClusterQueue holds 5E, and borrowing the rest of the
		// cohort still fits in a Quantity, so resourceUsage is that total.
		"a borrowed podset total that fits in a Quantity is recorded exactly": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("borrow-a").
					Cohort("gpu-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource("example.com/gpu", "5000000000000000000").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("borrow-b").
					Cohort("gpu-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource("example.com/gpu", "5000000000000000000").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("borrow-queue", "default").ClusterQueue("borrow-a").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("borrow-wl", "default").
					Queue("borrow-queue").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
						Request("example.com/gpu", "4000000000000000000").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/borrow-wl": {
					ClusterQueue: "borrow-a",
					PodSetAssignments: []kueue.PodSetAssignment{
						utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment("example.com/gpu", "default", "8000000000000000000").
							Count(2).
							Obj(),
					},
				},
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("borrow-wl", "default").
					Queue("borrow-queue").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
						Request("example.com/gpu", "4000000000000000000").Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue borrow-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(utiltestingapi.MakeAdmission("borrow-a").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment("example.com/gpu", "default", "8000000000000000000").
							Count(2).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "borrow-wl", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "borrow-wl", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		// 7 x 1.4E is 9.8E. The cohort can lend it, and a Quantity cannot hold it.
		// Recording MaxInt64 would under-count the cache.
		"a borrowed podset total past MaxInt64 is not admitted": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("borrow-a").
					Cohort("gpu-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource("example.com/gpu", "5000000000000000000").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("borrow-b").
					Cohort("gpu-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource("example.com/gpu", "5000000000000000000").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("borrow-queue", "default").ClusterQueue("borrow-a").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("borrow-wl", "default").
					Queue("borrow-queue").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 7).
						Request("example.com/gpu", "1400000000000000000").Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("borrow-wl", "default").
					Queue("borrow-queue").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 7).
						Request("example.com/gpu", "1400000000000000000").Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonUnrecordableResourceUsage,
						Message:            "couldn't assign flavors to pod set main: resourceUsage cannot store the admitted total for example.com/gpu (9800000000000000000)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: kueue.DefaultPodSetName,
						Resources: corev1.ResourceList{
							"example.com/gpu": resource.MustParse("9223372036854775807"),
						},
					}).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"borrow-a": {"default/borrow-wl"},
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "borrow-wl", kueue.WorkloadQuotaReservedReasonUnrecordableResourceUsage, corev1.EventTypeWarning).Obj(),
			},
		},
		// 2 x 5E is 10E. MaxInt64 is odd, so the capped resourceUsage is not a
		// multiple of 2 and the workload webhook would reject every retry.
		"an even pod count past MaxInt64 fails once instead of retrying": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("borrow-a").
					Cohort("gpu-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource("example.com/gpu", "5000000000000000000").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("borrow-b").
					Cohort("gpu-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource("example.com/gpu", "5000000000000000000").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("borrow-queue", "default").ClusterQueue("borrow-a").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("borrow-wl", "default").
					Queue("borrow-queue").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
						Request("example.com/gpu", "5000000000000000000").Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("borrow-wl", "default").
					Queue("borrow-queue").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
						Request("example.com/gpu", "5000000000000000000").Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonUnrecordableResourceUsage,
						Message:            "couldn't assign flavors to pod set main: resourceUsage cannot store the admitted total for example.com/gpu (10000000000000000000)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: kueue.DefaultPodSetName,
						Resources: corev1.ResourceList{
							"example.com/gpu": resource.MustParse("9223372036854775807"),
						},
					}).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"borrow-a": {"default/borrow-wl"},
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "borrow-wl", kueue.WorkloadQuotaReservedReasonUnrecordableResourceUsage, corev1.EventTypeWarning).Obj(),
			},
		},
		// The scheduler pops one head per ClusterQueue per cycle, so only wl-head is
		// evaluated. It fails with NoFit, so the siblings sharing its hash are bulk-moved
		// to inadmissible and carry no condition.
		"equivalent workloads sharing PodSet names are bulk-moved to inadmissible": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("hash-cq").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "2").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("hash-queue", "default").ClusterQueue("hash-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-head", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("two", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-sibling-1", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("two", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now.Add(time.Second)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-sibling-2", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("two", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now.Add(2 * time.Second)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-head", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("two", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient quota for cpu in flavor on-demand, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2), insufficient quota for cpu in flavor spot, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}, kueue.PodSetRequest{
						Name: "two",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-sibling-1", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("two", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now.Add(time.Second)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-sibling-2", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("two", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now.Add(2 * time.Second)).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"hash-cq": {"default/wl-head", "default/wl-sibling-1", "default/wl-sibling-2"},
			},
		},
		// Same as above, but each workload names its PodSets uniquely, as Pod-group clients
		// do via the kueue.x-k8s.io/role-hash annotation. With the name in the hash the
		// bulk-move matches nothing and the siblings stay in the active heap.
		"equivalent workloads with distinct PodSet names are not bulk-moved; SchedulingEquivalenceHashingIgnorePodSetName disabled": {
			featureGates: map[featuregate.Feature]bool{features.SchedulingEquivalenceHashingIgnorePodSetName: false},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("hash-cq").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "2").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("hash-queue", "default").ClusterQueue("hash-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-head", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("4f7aac39", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("12b10b3c", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-sibling-1", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("f8172213", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("a4586327", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now.Add(time.Second)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-sibling-2", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("8e163c4e", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("4601f5b4", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now.Add(2 * time.Second)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-head", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("4f7aac39", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("12b10b3c", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message:            "couldn't assign flavors to pod set 4f7aac39: insufficient quota for cpu in flavor on-demand, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2), insufficient quota for cpu in flavor spot, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "4f7aac39",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}, kueue.PodSetRequest{
						Name: "12b10b3c",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-sibling-1", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("f8172213", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("a4586327", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now.Add(time.Second)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-sibling-2", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("8e163c4e", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("4601f5b4", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now.Add(2 * time.Second)).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"hash-cq": {"default/wl-sibling-1", "default/wl-sibling-2"},
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"hash-cq": {"default/wl-head"},
			},
		},
		// The same distinct-name workloads once the name is out of the hash. They now
		// share one class, so the siblings are bulk-moved after the head fails.
		"equivalent workloads with distinct PodSet names are bulk-moved; SchedulingEquivalenceHashingIgnorePodSetName enabled": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("hash-cq").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "2").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("hash-queue", "default").ClusterQueue("hash-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-head", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("4f7aac39", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("12b10b3c", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-sibling-1", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("f8172213", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("a4586327", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now.Add(time.Second)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-sibling-2", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("8e163c4e", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("4601f5b4", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now.Add(2 * time.Second)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-head", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("4f7aac39", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("12b10b3c", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message:            "couldn't assign flavors to pod set 4f7aac39: insufficient quota for cpu in flavor on-demand, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2), insufficient quota for cpu in flavor spot, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "4f7aac39",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}, kueue.PodSetRequest{
						Name: "12b10b3c",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-sibling-1", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("f8172213", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("a4586327", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now.Add(time.Second)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-sibling-2", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("8e163c4e", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("4601f5b4", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now.Add(2 * time.Second)).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"hash-cq": {"default/wl-head", "default/wl-sibling-1", "default/wl-sibling-2"},
			},
		},
		// ConcurrentAdmission puts the allowed-flavors annotation in the shape. That is
		// independent of the PodSet name, so the siblings still get their own class.
		"equivalent workloads with distinct PodSet names are not bulk-moved; ConcurrentAdmission enabled, SchedulingEquivalenceHashingIgnorePodSetName disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.SchedulingEquivalenceHashingIgnorePodSetName: false,
				features.ConcurrentAdmission:                          true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("hash-cq").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "2").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("hash-queue", "default").ClusterQueue("hash-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-head", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("4f7aac39", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("12b10b3c", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-sibling-1", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("f8172213", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("a4586327", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now.Add(time.Second)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-head", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("4f7aac39", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("12b10b3c", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message:            "couldn't assign flavors to pod set 4f7aac39: insufficient quota for cpu in flavor on-demand, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2), insufficient quota for cpu in flavor spot, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "4f7aac39",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}, kueue.PodSetRequest{
						Name: "12b10b3c",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-sibling-1", "default").
					Queue("hash-queue").
					PodSets(
						*utiltestingapi.MakePodSet("f8172213", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("a4586327", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Creation(now.Add(time.Second)).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"hash-cq": {"default/wl-sibling-1"},
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"hash-cq": {"default/wl-head"},
			},
		},
		// Both replacements request 8 CPUs, but new-1 needs only 2 more CPUs on top of
		// old-1, while new-2 needs 6 more on top of old-2. Only 2 CPUs are free, so new-1
		// fits and new-2 does not. The NoFit of new-2 must not bulk-move new-1.
		"replacement workload slices with the same requests are not bulk-moved when they replace different slices": {
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("hash-cq").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "10").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("hash-queue", "default").ClusterQueue("hash-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old-1", "default").
					Queue("hash-queue").
					PodSets(*utiltestingapi.MakePodSet("one", 6).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("hash-cq").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "6").Count(6).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("old-2", "default").
					Queue("hash-queue").
					PodSets(*utiltestingapi.MakePodSet("one", 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("hash-cq").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "2").Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("new-2", "default").
					Queue("hash-queue").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old-2").
					PodSets(*utiltestingapi.MakePodSet("one", 8).Request(corev1.ResourceCPU, "1").Obj()).
					Creation(now).
					Obj(),
				*utiltestingapi.MakeWorkload("new-1", "default").
					Queue("hash-queue").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old-1").
					PodSets(*utiltestingapi.MakePodSet("one", 8).Request(corev1.ResourceCPU, "1").Obj()).
					Creation(now.Add(time.Second)).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/old-1": *utiltestingapi.MakeAdmission("hash-cq").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "6").Count(6).Obj()).Obj(),
				"default/old-2": *utiltestingapi.MakeAdmission("hash-cq").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "2").Count(2).Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new-1", "default").
					Queue("hash-queue").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old-1").
					PodSets(*utiltestingapi.MakePodSet("one", 8).Request(corev1.ResourceCPU, "1").Obj()).
					Creation(now.Add(time.Second)).
					Obj(),
				*utiltestingapi.MakeWorkload("new-2", "default").
					Queue("hash-queue").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old-2").
					PodSets(*utiltestingapi.MakePodSet("one", 8).Request(corev1.ResourceCPU, "1").Obj()).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor on-demand, 4 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("8"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("old-1", "default").
					Queue("hash-queue").
					PodSets(*utiltestingapi.MakePodSet("one", 6).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("hash-cq").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "6").Count(6).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("old-2", "default").
					Queue("hash-queue").
					PodSets(*utiltestingapi.MakePodSet("one", 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("hash-cq").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "2").Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"hash-cq": {"default/new-1"},
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"hash-cq": {"default/new-2"},
			},
		},
		"admit workload using EffectiveQuotas when DynamicQuotaOrchestration is enabled": {
			featureGates: map[featuregate.Feature]bool{features.DynamicQuotaOrchestration: true},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("eff-cq").
					NamespaceSelector(&metav1.LabelSelector{}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					EffectiveQuotas(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("eff-queue", "default").ClusterQueue("eff-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("eff-wl", "default").
					Queue("eff-queue").
					PodSets(*utiltestingapi.MakePodSet("ps", 1).Request(corev1.ResourceCPU, "5").Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("eff-wl", "default").
					Queue("eff-queue").
					PodSets(*utiltestingapi.MakePodSet("ps", 1).Request(corev1.ResourceCPU, "5").Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eff-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(utiltestingapi.MakeAdmission("eff-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("ps").
							Assignment(corev1.ResourceCPU, "default", "5").
							Count(1).
							Obj()).
						Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				workload.Key(utiltestingapi.MakeWorkload("eff-wl", "default").Obj()): *utiltestingapi.MakeAdmission("eff-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("ps").
						Assignment(corev1.ResourceCPU, "default", "5").
						Count(1).
						Obj()).
					Obj(),
			},
		},
		"ignore EffectiveQuotas when DynamicQuotaOrchestration is disabled": {
			featureGates: map[featuregate.Feature]bool{features.DynamicQuotaOrchestration: false},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("eff-cq-disabled").
					NamespaceSelector(&metav1.LabelSelector{}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					EffectiveQuotas(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("eff-queue-disabled", "default").ClusterQueue("eff-cq-disabled").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("eff-wl-disabled", "default").
					Queue("eff-queue-disabled").
					PodSets(*utiltestingapi.MakePodSet("ps", 1).Request(corev1.ResourceCPU, "5").Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("eff-wl-disabled", "default").
					Queue("eff-queue-disabled").
					PodSets(*utiltestingapi.MakePodSet("ps", 1).Request(corev1.ResourceCPU, "5").Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message:            "couldn't assign flavors to pod set ps: insufficient quota for cpu in flavor default, previously considered podsets requests (0) + current podset request (5) > maximum capacity (1)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "ps",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("5"),
						},
					}).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"eff-cq-disabled": {"default/eff-wl-disabled"},
			},
		},
	}
	// The merge-patch path currently only patches fields changed by its callback.
	// Keep its existing ClusterName behavior while testing queued-object ownership.
	sliceCase := cases["workload-slice fits in single clusterQueue"]
	for _, wl := range sliceCase.wantWorkloads {
		copy := wl.DeepCopy()
		if copy.Name == "foo-2" {
			copy.Status.ClusterName = nil
		}
		sliceCase.wantWorkloadUseMergePatch = append(sliceCase.wantWorkloadUseMergePatch, *copy)
	}
	cases["workload-slice fits in single clusterQueue"] = sliceCase
	runScheduleTestCases(t, scheduleTestConfig{
		queues:          queues,
		clusterQueues:   clusterQueues,
		resourceFlavors: resourceFlavors,
		fakeClock:       fakeClock,
	}, cases)
}

func TestEntryOrdering(t *testing.T) {
	now := time.Now()
	input := []entry{
		{
			Obj: &kueue.Workload{
				Name:              "old_borrowing",
				CreationTimestamp: metav1.NewTime(now)},
			assignment: flavorassigner.Assignment{
				Borrowing: 1,
			},
		},
		{
			Obj: &kueue.Workload{
				Name:              "old",
				CreationTimestamp: metav1.NewTime(now.Add(time.Second))},
		},
		{
			Obj: &kueue.Workload{
				Name:              "new",
				CreationTimestamp: metav1.NewTime(now.Add(3 * time.Second))},
		},
		{
			Obj: &kueue.Workload{
				Name:              "high_pri_borrowing",
				CreationTimestamp: metav1.NewTime(now.Add(3 * time.Second)), Spec: kueue.WorkloadSpec{
					Priority: new(int32(1)),
				}},
			assignment: flavorassigner.Assignment{
				Borrowing: 1,
			},
		},
		{
			Obj: &kueue.Workload{
				Name:              "new_high_pri",
				CreationTimestamp: metav1.NewTime(now.Add(4 * time.Second)), Spec: kueue.WorkloadSpec{
					Priority: new(int32(1)),
				}},
		},
		{
			Obj: &kueue.Workload{
				Name:              "new_borrowing",
				CreationTimestamp: metav1.NewTime(now.Add(3 * time.Second))},
			assignment: flavorassigner.Assignment{
				Borrowing: 1,
			},
		},
		{
			Obj: &kueue.Workload{
				Name:              "evicted_borrowing",
				CreationTimestamp: metav1.NewTime(now.Add(time.Second)),
				Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadEvicted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(2 * time.Second)),
							Reason:             kueue.WorkloadEvictedByPodsReadyTimeout,
						},
					},
				},
			},
			assignment: flavorassigner.Assignment{
				Borrowing: 1,
			},
		},
		{
			Obj: &kueue.Workload{
				Name:              "recently_evicted",
				CreationTimestamp: metav1.NewTime(now),
				Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadEvicted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(2 * time.Second)),
							Reason:             kueue.WorkloadEvictedByPodsReadyTimeout,
						},
					},
				},
			},
		},
		{
			Obj: &kueue.Workload{
				Name:              "high_pri_borrowing_more",
				CreationTimestamp: metav1.NewTime(now.Add(3 * time.Second)), Spec: kueue.WorkloadSpec{
					Priority: new(int32(1)),
				}},
			assignment: flavorassigner.Assignment{
				Borrowing: 2,
			},
		},
	}
	inputForOrderingPreemptedWorkloads := []entry{
		{
			Obj: &kueue.Workload{
				Name:              "old-mid-recently-preempted-in-queue",
				CreationTimestamp: metav1.NewTime(now), Spec: kueue.WorkloadSpec{
					Priority: new(int32(1)),
				}, Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadPreempted,
							Status:             metav1.ConditionTrue,
							Reason:             kueue.InClusterQueueReason,
							LastTransitionTime: metav1.NewTime(now.Add(5 * time.Second)),
						},
					},
				}},
		},
		{
			Obj: &kueue.Workload{
				Name:              "old-mid-recently-reclaimed-while-borrowing",
				CreationTimestamp: metav1.NewTime(now), Spec: kueue.WorkloadSpec{
					Priority: new(int32(1)),
				}, Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadPreempted,
							Status:             metav1.ConditionTrue,
							Reason:             kueue.InCohortReclaimWhileBorrowingReason,
							LastTransitionTime: metav1.NewTime(now.Add(6 * time.Second)),
						},
					},
				}},
		},
		{
			Obj: &kueue.Workload{
				Name:              "old-mid-more-recently-reclaimed-while-borrowing",
				CreationTimestamp: metav1.NewTime(now), Spec: kueue.WorkloadSpec{
					Priority: new(int32(1)),
				}, Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadPreempted,
							Status:             metav1.ConditionTrue,
							Reason:             kueue.InCohortReclaimWhileBorrowingReason,
							LastTransitionTime: metav1.NewTime(now.Add(7 * time.Second)),
						},
					},
				}},
		},
		{
			Obj: &kueue.Workload{
				Name:              "old-mid-not-preempted-yet",
				CreationTimestamp: metav1.NewTime(now.Add(time.Second)), Spec: kueue.WorkloadSpec{
					Priority: new(int32(1)),
				}},
		},
		{
			Obj: &kueue.Workload{
				Name:              "preemptor",
				CreationTimestamp: metav1.NewTime(now.Add(7 * time.Second)), Spec: kueue.WorkloadSpec{
					Priority: new(int32(2)),
				}},
		},
	}
	inputForOrderingPreemptorWorkloads := []entry{
		{
			Obj: &kueue.Workload{
				Name:              "preemptor-borrowing",
				CreationTimestamp: metav1.NewTime(now.Add(time.Second)),
				Spec: kueue.WorkloadSpec{
					Priority: new(int32(1)),
				},
			},
			IsPreemptor: true,
			assignment: flavorassigner.Assignment{
				Borrowing: 1,
			},
		},
		{
			Obj: &kueue.Workload{
				Name:              "preemptor-not-borrowing",
				CreationTimestamp: metav1.NewTime(now.Add(2 * time.Second)),
				Spec: kueue.WorkloadSpec{
					Priority: new(int32(1)),
				},
			},
			IsPreemptor: true,
		},
		{
			Obj: &kueue.Workload{
				Name:              "not-preemptor-not-borrowing",
				CreationTimestamp: metav1.NewTime(now),
				Spec: kueue.WorkloadSpec{
					Priority: new(int32(2)),
				},
			},
		},
	}
	for name, tc := range map[string]struct {
		input            []entry
		featureGates     map[featuregate.Feature]bool
		workloadOrdering workload.Ordering
		wantOrder        []string
	}{
		"Priority sorting is enabled (default) using pods-ready Eviction timestamp (default)": {
			input:            input,
			workloadOrdering: workload.Ordering{PodsReadyRequeuingTimestamp: config.EvictionTimestamp},
			wantOrder:        []string{"new_high_pri", "old", "recently_evicted", "new", "high_pri_borrowing", "old_borrowing", "evicted_borrowing", "new_borrowing", "high_pri_borrowing_more"},
		},
		"Priority sorting is enabled (default) using pods-ready Creation timestamp": {
			input:            input,
			workloadOrdering: workload.Ordering{PodsReadyRequeuingTimestamp: config.CreationTimestamp},
			wantOrder:        []string{"new_high_pri", "recently_evicted", "old", "new", "high_pri_borrowing", "old_borrowing", "evicted_borrowing", "new_borrowing", "high_pri_borrowing_more"},
		},
		"Priority sorting is disabled using pods-ready Eviction timestamp": {
			input:            input,
			featureGates:     map[featuregate.Feature]bool{features.PrioritySortingWithinCohort: false},
			workloadOrdering: workload.Ordering{PodsReadyRequeuingTimestamp: config.EvictionTimestamp},
			wantOrder:        []string{"old", "recently_evicted", "new", "new_high_pri", "old_borrowing", "evicted_borrowing", "high_pri_borrowing", "new_borrowing", "high_pri_borrowing_more"},
		},
		"Priority sorting is disabled using pods-ready Creation timestamp": {
			input:            input,
			featureGates:     map[featuregate.Feature]bool{features.PrioritySortingWithinCohort: false},
			workloadOrdering: workload.Ordering{PodsReadyRequeuingTimestamp: config.CreationTimestamp},
			wantOrder:        []string{"recently_evicted", "old", "new", "new_high_pri", "old_borrowing", "evicted_borrowing", "high_pri_borrowing", "new_borrowing", "high_pri_borrowing_more"},
		},
		"Some workloads are preempted; Priority sorting is disabled": {
			input:        inputForOrderingPreemptedWorkloads,
			featureGates: map[featuregate.Feature]bool{features.PrioritySortingWithinCohort: false},
			wantOrder: []string{
				"old-mid-recently-preempted-in-queue",
				"old-mid-not-preempted-yet",
				"old-mid-recently-reclaimed-while-borrowing",
				"preemptor",
				"old-mid-more-recently-reclaimed-while-borrowing",
			},
		},
		"Some workloads are preempted; Priority sorting is enabled": {
			input: inputForOrderingPreemptedWorkloads,
			wantOrder: []string{
				"preemptor",
				"old-mid-recently-preempted-in-queue",
				"old-mid-recently-reclaimed-while-borrowing",
				"old-mid-more-recently-reclaimed-while-borrowing",
				"old-mid-not-preempted-yet",
			},
		},
		"Some workloads are preemptors; PrioritizePreemptorWorkloads is disabled": {
			input:        inputForOrderingPreemptorWorkloads,
			featureGates: map[featuregate.Feature]bool{features.PrioritizePreemptorWorkloads: false},
			wantOrder: []string{
				"not-preemptor-not-borrowing",
				"preemptor-not-borrowing",
				"preemptor-borrowing",
			},
		},
		"Some workloads are preemptors; PrioritizePreemptorWorkloads is enabled": {
			input:        inputForOrderingPreemptorWorkloads,
			featureGates: map[featuregate.Feature]bool{features.PrioritizePreemptorWorkloads: true},
			wantOrder: []string{
				"preemptor-not-borrowing",
				"preemptor-borrowing",
				"not-preemptor-not-borrowing",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			iter := makeIterator(ctx, tc.input, tc.workloadOrdering, false)
			order := make([]string, len(tc.input))
			for i := range tc.input {
				order[i] = iter.pop().Obj.Name
			}
			if iter.hasNext() {
				t.Error("Expected iterator to be exhausted")
			}
			if diff := cmp.Diff(tc.wantOrder, order); diff != "" {
				t.Errorf("%s: Unexpected order (-want,+got):\n%s", name, diff)
			}
		})
	}
}

func TestLastSchedulingContext(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)

	resourceFlavors := []*kueue.ResourceFlavor{
		utiltestingapi.MakeResourceFlavor("on-demand").Obj(),
		utiltestingapi.MakeResourceFlavor("spot").Obj(),
	}
	clusterQueueCohort := []kueue.ClusterQueue{
		*utiltestingapi.MakeClusterQueue("eng-cohort-alpha").
			Cohort("cohort").
			QueueingStrategy(kueue.StrictFIFO).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyNever,
				ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
			}).
			FlavorFungibility(kueue.FlavorFungibility{
				WhenCanPreempt: kueue.MayStopSearch,
				WhenCanBorrow:  kueue.MayStopSearch,
			}).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("on-demand").
					Resource(corev1.ResourceCPU, "50", "50").Obj(),
				*utiltestingapi.MakeFlavorQuotas("spot").
					Resource(corev1.ResourceCPU, "100", "0").Obj(),
			).Obj(),
		*utiltestingapi.MakeClusterQueue("eng-cohort-beta").
			Cohort("cohort").
			QueueingStrategy(kueue.StrictFIFO).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyNever,
				ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
			}).
			FlavorFungibility(kueue.FlavorFungibility{
				WhenCanPreempt: kueue.MayStopSearch,
				WhenCanBorrow:  kueue.MayStopSearch,
			}).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("on-demand").
					Resource(corev1.ResourceCPU, "50", "50").Obj(),
				*utiltestingapi.MakeFlavorQuotas("spot").
					Resource(corev1.ResourceCPU, "100", "0").Obj(),
			).Obj(),
		*utiltestingapi.MakeClusterQueue("eng-cohort-theta").
			Cohort("cohort").
			QueueingStrategy(kueue.StrictFIFO).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyNever,
				ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
			}).
			FlavorFungibility(kueue.FlavorFungibility{
				WhenCanPreempt: kueue.TryNextFlavor,
				WhenCanBorrow:  kueue.TryNextFlavor,
			}).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("on-demand").
					Resource(corev1.ResourceCPU, "50", "50").Obj(),
				*utiltestingapi.MakeFlavorQuotas("spot").
					Resource(corev1.ResourceCPU, "100", "0").Obj(),
			).Obj(),
	}

	queues := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("main", "default").ClusterQueue("eng-alpha").Obj(),
		*utiltestingapi.MakeLocalQueue("main-alpha", "default").ClusterQueue("eng-cohort-alpha").Obj(),
		*utiltestingapi.MakeLocalQueue("main-beta", "default").ClusterQueue("eng-cohort-beta").Obj(),
		*utiltestingapi.MakeLocalQueue("main-theta", "default").ClusterQueue("eng-cohort-theta").Obj(),
	}
	cases := map[string]struct {
		cqs                            []kueue.ClusterQueue
		workloads                      []kueue.Workload
		deleteWorkloads                []client.ObjectKey
		wantWorkloads                  []kueue.Workload
		wantAdmissionsOnSecondSchedule map[workload.Reference]kueue.Admission
	}{
		"scheduling on the first flavor is unblocked after some workloads were deleted": {
			// In this scenario we wait for the first flavor to be unblocked by
			// removal of workloads. The second flavor cannot be used because
			// it is noFit.
			cqs: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("eng-alpha").
					QueueingStrategy(kueue.BestEffortFIFO).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					FlavorFungibility(kueue.FlavorFungibility{
						WhenCanPreempt: kueue.MayStopSearch,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "50", "50").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "10", "0").Obj(),
					).Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-1", "default").
					Queue("main").
					Request(corev1.ResourceCPU, "50").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "50").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "default").
					Queue("main").
					Request(corev1.ResourceCPU, "20").
					Obj(),
			},
			deleteWorkloads: []client.ObjectKey{{
				Namespace: metav1.NamespaceDefault,
				Name:      "low-1",
			}},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-1", "default").
					Queue("main").
					Request(corev1.ResourceCPU, "50").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "50").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "default").
					Queue("main").
					Request(corev1.ResourceCPU, "20").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient quota for cpu in flavor spot, previously considered podsets requests (0) + current podset request (20) > maximum capacity (10), insufficient unused quota for cpu in flavor on-demand, 20 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("20"),
						},
					}).
					Obj(),
			},
			wantAdmissionsOnSecondSchedule: map[workload.Reference]kueue.Admission{
				"default/preemptor": *utiltestingapi.MakeAdmission("eng-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "20").
						Obj()).
					Obj(),
			},
		},
		"borrow before next flavor": {
			cqs: clusterQueueCohort,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("placeholder", "default").
					Request(corev1.ResourceCPU, "50").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "50").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("borrower", "default").
					Queue("main-alpha").
					Request(corev1.ResourceCPU, "20").
					Obj(),
				*utiltestingapi.MakeWorkload("workload1", "default").
					Queue("main-beta").
					Request(corev1.ResourceCPU, "20").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("borrower", "default").
					Queue("main-alpha").
					Request(corev1.ResourceCPU, "20").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-cohort-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-cohort-alpha").
							PodSets(
								utiltestingapi.MakePodSetAssignment("main").
									Assignment(corev1.ResourceCPU, "on-demand", "20").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("placeholder", "default").
					Request(corev1.ResourceCPU, "50").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "50").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("workload1", "default").
					Queue("main-beta").
					Request(corev1.ResourceCPU, "20").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-cohort-beta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-cohort-beta").
							PodSets(
								utiltestingapi.MakePodSetAssignment("main").
									Assignment(corev1.ResourceCPU, "on-demand", "20").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
			wantAdmissionsOnSecondSchedule: map[workload.Reference]kueue.Admission{
				"default/placeholder": *utiltestingapi.MakeAdmission("eng-cohort-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "50").
						Obj()).
					Obj(),
				"default/workload1": *utiltestingapi.MakeAdmission("eng-cohort-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "20").
						Obj()).
					Obj(),
				"default/borrower": *utiltestingapi.MakeAdmission("eng-cohort-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "20").
						Obj()).
					Obj(),
			},
		},
		"borrow after all flavors": {
			cqs: clusterQueueCohort,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("placeholder", "default").
					Request(corev1.ResourceCPU, "50").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "50").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("placeholder1", "default").
					Request(corev1.ResourceCPU, "50").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-theta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "50").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("workload", "default").
					Queue("main-theta").
					Request(corev1.ResourceCPU, "20").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("placeholder", "default").
					Request(corev1.ResourceCPU, "50").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "50").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("placeholder1", "default").
					Request(corev1.ResourceCPU, "50").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-theta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "50").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("workload", "default").
					Queue("main-theta").
					Request(corev1.ResourceCPU, "20").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-cohort-theta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-cohort-theta").
							PodSets(
								utiltestingapi.MakePodSetAssignment("main").
									Assignment(corev1.ResourceCPU, "spot", "20").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
			wantAdmissionsOnSecondSchedule: map[workload.Reference]kueue.Admission{
				"default/placeholder": *utiltestingapi.MakeAdmission("eng-cohort-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "50").
						Obj()).
					Obj(),
				"default/placeholder1": *utiltestingapi.MakeAdmission("eng-cohort-theta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "50").
						Obj()).
					Obj(),
				"default/workload": *utiltestingapi.MakeAdmission("eng-cohort-theta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "spot", "20").
						Obj()).
					Obj(),
			},
		},
		"when the next flavor is full, but can borrow on first": {
			cqs: clusterQueueCohort,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("placeholder", "default").
					Request(corev1.ResourceCPU, "40").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "40").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("placeholder1", "default").
					Request(corev1.ResourceCPU, "40").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-theta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "40").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("placeholder2", "default").
					Request(corev1.ResourceCPU, "100").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-theta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "100").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("workload", "default").
					Queue("main-theta").
					Request(corev1.ResourceCPU, "20").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("placeholder", "default").
					Request(corev1.ResourceCPU, "40").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "40").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("placeholder1", "default").
					Request(corev1.ResourceCPU, "40").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-theta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "40").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("placeholder2", "default").
					Request(corev1.ResourceCPU, "100").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-theta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "100").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("workload", "default").
					Queue("main-theta").
					Request(corev1.ResourceCPU, "20").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue eng-cohort-theta",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("eng-cohort-theta").
							PodSets(
								utiltestingapi.MakePodSetAssignment("main").
									Assignment(corev1.ResourceCPU, "on-demand", "20").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
			wantAdmissionsOnSecondSchedule: map[workload.Reference]kueue.Admission{
				"default/placeholder": *utiltestingapi.MakeAdmission("eng-cohort-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "40").
						Obj()).
					Obj(),
				"default/placeholder1": *utiltestingapi.MakeAdmission("eng-cohort-theta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "40").
						Obj()).
					Obj(),
				"default/placeholder2": *utiltestingapi.MakeAdmission("eng-cohort-theta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "spot", "100").
						Obj()).
					Obj(),
				"default/workload": *utiltestingapi.MakeAdmission("eng-cohort-theta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "20").
						Obj()).
					Obj(),
			},
		},
		"when the next flavor is full, but can preempt on first": {
			cqs: clusterQueueCohort,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("placeholder-alpha", "default").
					Priority(-1).
					Request(corev1.ResourceCPU, "150").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "150").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("placeholder-theta-spot", "default").
					Request(corev1.ResourceCPU, "100").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-theta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "100").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "default").
					UID("wl-new").
					JobUID("job-new").
					Queue("main-theta").
					Request(corev1.ResourceCPU, "20").
					Obj(),
			},
			deleteWorkloads: []client.ObjectKey{{
				Namespace: metav1.NamespaceDefault,
				Name:      "placeholder-alpha",
			}},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("new", "default").
					UID("wl-new").
					JobUID("job-new").
					Queue("main-theta").
					Request(corev1.ResourceCPU, "20").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor on-demand, 20 more needed, insufficient unused quota for cpu in flavor spot, 20 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("20"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("placeholder-alpha", "default").
					Priority(-1).
					Request(corev1.ResourceCPU, "150").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-alpha").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "150").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-new, JobUID: job-new) due to reclamation within the cohort; preemptor path: /cohort/eng-cohort-theta; preemptee path: /cohort/eng-cohort-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-new, JobUID: job-new) due to reclamation within the cohort; preemptor path: /cohort/eng-cohort-theta; preemptee path: /cohort/eng-cohort-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("placeholder-theta-spot", "default").
					Request(corev1.ResourceCPU, "100").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("eng-cohort-theta").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "100").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantAdmissionsOnSecondSchedule: map[workload.Reference]kueue.Admission{
				"default/placeholder-theta-spot": *utiltestingapi.MakeAdmission("eng-cohort-theta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "spot", "100").
						Obj()).
					Obj(),
				"default/new": *utiltestingapi.MakeAdmission("eng-cohort-theta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "20").
						Obj()).
					Obj(),
			},
		},
		"TryNextFlavor, but second flavor is full and can preempt on first": {
			cqs: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("eng-cohort-alpha").
					Cohort("cohort").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					FlavorFungibility(kueue.FlavorFungibility{
						WhenCanPreempt: kueue.TryNextFlavor,
						WhenCanBorrow:  kueue.TryNextFlavor,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("60").Append().
							Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("30").BorrowingLimit("30").Append().
							Obj(),
					).Obj(),
				*utiltestingapi.MakeClusterQueue("eng-cohort-beta").
					Cohort("cohort").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					FlavorFungibility(kueue.FlavorFungibility{
						WhenCanPreempt: kueue.TryNextFlavor,
						WhenCanBorrow:  kueue.TryNextFlavor,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("30").BorrowingLimit("30").Append().
							Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("30").BorrowingLimit("30").Append().
							Obj(),
					).Obj(),
				*utiltestingapi.MakeClusterQueue("eng-cohort-shared").
					Cohort("cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("30").Append().
							Obj(),
					).Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("alpha1", "default").
					Request(corev1.ResourceCPU, "22").
					SimpleReserveQuota("eng-cohort-alpha", "on-demand", now.Add(-time.Second)).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("alpha2", "default").
					Request(corev1.ResourceCPU, "22").
					SimpleReserveQuota("eng-cohort-alpha", "on-demand", now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("alpha3", "default").
					Request(corev1.ResourceCPU, "22").
					SimpleReserveQuota("eng-cohort-alpha", "spot", now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("beta1", "default").
					Request(corev1.ResourceCPU, "22").
					SimpleReserveQuota("eng-cohort-beta", "spot", now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "default").
					UID("wl-new").
					JobUID("job-new").
					Queue("main-beta").
					Request(corev1.ResourceCPU, "22").
					Obj(),
			},
			deleteWorkloads: []client.ObjectKey{{
				Namespace: metav1.NamespaceDefault,
				Name:      "alpha2",
			}},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("alpha1", "default").
					Request(corev1.ResourceCPU, "22").
					SimpleReserveQuota("eng-cohort-alpha", "on-demand", now.Add(-time.Second)).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("alpha2", "default").
					Request(corev1.ResourceCPU, "22").
					SimpleReserveQuota("eng-cohort-alpha", "on-demand", now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-new, JobUID: job-new) due to reclamation within the cohort; preemptor path: /cohort/eng-cohort-beta; preemptee path: /cohort/eng-cohort-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-new, JobUID: job-new) due to reclamation within the cohort; preemptor path: /cohort/eng-cohort-beta; preemptee path: /cohort/eng-cohort-alpha",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("alpha3", "default").
					Request(corev1.ResourceCPU, "22").
					SimpleReserveQuota("eng-cohort-alpha", "spot", now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("beta1", "default").
					Request(corev1.ResourceCPU, "22").
					SimpleReserveQuota("eng-cohort-beta", "spot", now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("new", "default").
					UID("wl-new").
					JobUID("job-new").
					Queue("main-beta").
					Request(corev1.ResourceCPU, "22").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor on-demand, 6 more needed, insufficient unused quota for cpu in flavor spot, 6 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("22"),
						},
					}).
					Obj(),
			},
			wantAdmissionsOnSecondSchedule: map[workload.Reference]kueue.Admission{
				"default/alpha1": *utiltestingapi.MakeAdmission("eng-cohort-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "22").
						Obj()).
					Obj(),
				"default/alpha3": *utiltestingapi.MakeAdmission("eng-cohort-alpha").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "spot", "22").
						Obj()).
					Obj(),
				"default/beta1": *utiltestingapi.MakeAdmission("eng-cohort-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "spot", "22").
						Obj()).
					Obj(),
				"default/new": *utiltestingapi.MakeAdmission("eng-cohort-beta").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "22").
						Obj()).
					Obj(),
			},
		},
	}

	scenarios := []map[featuregate.Feature]bool{
		{
			features.WorkloadRequestUseMergePatch:     false,
			features.UnadmittedWorkloadsObservability: false,
		},
		{
			features.WorkloadRequestUseMergePatch:     false,
			features.UnadmittedWorkloadsObservability: true,
		},
		{
			features.WorkloadRequestUseMergePatch:     true,
			features.UnadmittedWorkloadsObservability: false,
		},
		{
			features.WorkloadRequestUseMergePatch:     true,
			features.UnadmittedWorkloadsObservability: true,
		},
	}

	for name, tc := range cases {
		for _, scenario := range scenarios {
			t.Run(
				fmt.Sprintf("%s WorkloadRequestUseMergePatch:%t observability:%t", name, scenario[features.WorkloadRequestUseMergePatch], scenario[features.UnadmittedWorkloadsObservability]),
				func(t *testing.T) {
					features.SetFeatureGatesDuringTest(t, scenario)
					ctx, log := utiltesting.ContextWithLog(t)

					testWls := make([]kueue.Workload, 0, len(tc.workloads))
					for _, wl := range tc.workloads {
						testWls = append(testWls, *wl.DeepCopy())
					}

					wantWorkloads := make([]kueue.Workload, len(tc.wantWorkloads))
					for i := range tc.wantWorkloads {
						wantWorkloads[i] = *tc.wantWorkloads[i].DeepCopy()
					}
					if !scenario[features.UnadmittedWorkloadsObservability] {
						utiltesting.AdjustWorkloadsForDisabledObservabilityInScheduler(wantWorkloads)
					}
					clientBuilder := utiltesting.NewClientBuilder().
						WithLists(
							&kueue.WorkloadList{Items: testWls},
							&kueue.ClusterQueueList{Items: tc.cqs},
							&kueue.LocalQueueList{Items: queues},
						).
						WithObjects(
							utiltesting.MakeNamespace("default"),
						).
						WithStatusSubresource(&kueue.Workload{}).
						WithInterceptorFuncs(interceptor.Funcs{
							SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
						})

					cl := clientBuilder.Build()
					recorder := &utiltesting.EventRecorder{}
					cqCache := schdcache.New(cl)
					qManager, watcher := qcache.NewManagerForUnitTestsWithRequeuer(cl, cqCache)
					// Workloads are loaded into queues or clusterQueues as we add them.
					for _, q := range queues {
						if err := qManager.AddLocalQueue(ctx, &q); err != nil {
							t.Fatalf("Inserting queue %s/%s in manager: %v", q.Namespace, q.Name, err)
						}
					}
					for i := range resourceFlavors {
						cqCache.AddOrUpdateResourceFlavor(log, resourceFlavors[i])
					}
					for _, cq := range tc.cqs {
						if err := cqCache.AddClusterQueue(ctx, &cq); err != nil {
							t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
						}
						if err := qManager.AddClusterQueue(ctx, &cq); err != nil {
							t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
						}
					}
					scheduler := New(qManager, cqCache, cl, recorder, WithClock(t, fakeClock), WithPreemptionExpectations(preemptexpectations.New()))

					wg := sync.WaitGroup{}
					scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
						func() { wg.Add(1) },
						func() { wg.Done() },
					))

					ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
					go qManager.CleanUpOnContext(ctx)
					defer cancel()

					scheduler.schedule(ctx)
					wg.Wait()

					gotWorkloads := &kueue.WorkloadList{}
					err := cl.List(ctx, gotWorkloads)
					if err != nil {
						t.Fatalf("Unexpected list workloads error: %v", err)
					}

					defaultWorkloadCmpOpts := cmp.Options{
						cmpopts.EquateEmpty(),
						cmpopts.IgnoreFields(kueue.Workload{}, "ObjectMeta.ResourceVersion"),
						cmpopts.SortSlices(func(a, b metav1.Condition) bool { return a.Type < b.Type }),
					}

					if diff := cmp.Diff(wantWorkloads, gotWorkloads.Items, defaultWorkloadCmpOpts); diff != "" {
						t.Errorf("Unexpected scheduled workloads (-want,+got):\n%s", diff)
					}

					if len(tc.deleteWorkloads) > 0 {
						for _, workloadReference := range tc.deleteWorkloads {
							var wl kueue.Workload
							err := cl.Get(ctx, workloadReference, &wl)
							if err != nil {
								t.Errorf("Unable to get workload: %v", err)
							}
							err = cl.Delete(ctx, &wl)
							if err != nil {
								t.Errorf("Delete workload failed: %v", err)
							}
							err = cqCache.DeleteWorkload(log, workload.Key(&wl))
							if err != nil {
								t.Errorf("Delete workload failed: %v", err)
							}
							qManager.QueueAssociatedInadmissibleWorkloadsAfter(ctx, workload.Key(&wl), nil)
						}
						watcher.ProcessRequeues(ctx)

						scheduler.schedule(ctx)
						wg.Wait()
					}

					// Verify assignments in cache.
					gotAssignments := make(map[workload.Reference]kueue.Admission)
					snapshot, err := cqCache.Snapshot(ctx)
					if err != nil {
						t.Fatalf("unexpected error while building snapshot: %v", err)
					}
					for cqName, c := range snapshot.ClusterQueues() {
						for name, w := range c.Workloads {
							switch {
							case !workload.IsAdmitted(w.Obj):
								t.Errorf("Workload %s is not admitted by a clusterQueue, but it is found as member of clusterQueue %s in the cache", name, cqName)
							case w.Obj.Status.Admission.ClusterQueue != cqName:
								t.Errorf("Workload %s is admitted by clusterQueue %s, but it is found as member of clusterQueue %s in the cache", name, w.Obj.Status.Admission.ClusterQueue, cqName)
							default:
								gotAssignments[name] = *w.Obj.Status.Admission
							}
						}
					}
					if diff := cmp.Diff(tc.wantAdmissionsOnSecondSchedule, gotAssignments); diff != "" {
						t.Errorf("Unexpected assigned clusterQueues in cache (-want,+got):\n%s", diff)
					}
				},
			)
		}
	}
}

func TestRequeueAndUpdateEventFormatting(t *testing.T) {
	const message = "insufficient quota for %s"
	now := time.Now()
	cases := map[string]struct {
		wl         *kueue.Workload
		wantReason string
	}{
		"waiting for quota": {
			wl:         utiltestingapi.MakeWorkload("incoming", "default").Obj(),
			wantReason: kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		},
		"second pass failed": {
			wl: utiltestingapi.MakeWorkload("incoming", "default").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
					utiltestingapi.MakePodSetAssignment("main").DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
				).Obj(), now).
				AdmissionCheck(kueue.AdmissionCheckState{Name: "check", State: kueue.CheckStateReady}).Obj(),
			wantReason: "SecondPassFailed",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().WithObjects(tc.wl).WithStatusSubresource(tc.wl).Build()
			cqCache := schdcache.New(cl)
			recorder := &utiltesting.EventRecorder{}
			queues := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithClock(testingclock.NewFakeClock(now)))
			sched := New(queues, cqCache, cl, recorder)
			sched.requeueAndUpdate(ctx, entry{
				Info:                *workload.NewInfo(log, tc.wl),
				quotaReservedReason: kueue.WorkloadQuotaReservedReasonWaitingForQuota,
				inadmissibleMsg:     message,
			})
			want := []utiltesting.EventRecord{{
				Key: client.ObjectKeyFromObject(tc.wl), EventType: corev1.EventTypeWarning,
				Reason: tc.wantReason, Message: message,
			}}
			if diff := cmp.Diff(want, recorder.RecordedEvents); diff != "" {
				t.Errorf("events (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestRequeueAndUpdate(t *testing.T) {
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	q1 := utiltestingapi.MakeLocalQueue("q1", "ns1").ClusterQueue(cq.Name).Obj()
	w1 := utiltestingapi.MakeWorkload("w1", "ns1").Queue(kueue.LocalQueueName(q1.Name)).Obj()

	cases := map[string]struct {
		wl                *kueue.Workload
		e                 entry
		wantWorkloads     map[kueue.ClusterQueueReference][]workload.Reference
		wantInadmissible  map[kueue.ClusterQueueReference][]workload.Reference
		wantStatus        kueue.WorkloadStatus
		wantStatusUpdates int
	}{
		"workload didn't fit": {
			e: entry{
				inadmissibleMsg:     "didn't fit",
				quotaReservedReason: kueue.WorkloadQuotaReservedReasonWaitingForQuota,
			},
			wantStatus: kueue.WorkloadStatus{
				Conditions: []metav1.Condition{
					{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message: "didn't fit",
					},
					{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadAdmittedReasonNoReservation,
						Message: "The workload has no reservation",
					},
				},
				ResourceRequests: []kueue.PodSetRequest{{Name: kueue.DefaultPodSetName}},
			},
			wantInadmissible: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq": {workload.Key(w1)},
			},
			wantStatusUpdates: 1,
		},
		"assumed": {
			e: entry{
				status:          assumed,
				inadmissibleMsg: "",
			},
			wantWorkloads: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq": {workload.Key(w1)},
			},
		},
		"nominated": {
			e: entry{
				status:          nominated,
				inadmissibleMsg: "failed to admit workload",
			},
			wantWorkloads: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq": {workload.Key(w1)},
			},
		},
		"skipped with summary": {
			e: entry{
				status:              skipped,
				inadmissibleMsg:     "cohort used in this cycle",
				quotaReservedReason: kueue.WorkloadQuotaReservedReasonWaitingForQuota,
			},
			wantStatus: kueue.WorkloadStatus{
				Conditions: []metav1.Condition{
					{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message: "cohort used in this cycle",
					},
					{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadAdmittedReasonNoReservation,
						Message: "The workload has no reservation",
					},
				},
				ResourceRequests: []kueue.PodSetRequest{{Name: kueue.DefaultPodSetName}},
			},
			wantWorkloads: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq": {workload.Key(w1)},
			},
			wantStatusUpdates: 1,
		},
		"preemption gated": {
			e: entry{
				status:              preemptionGated,
				inadmissibleMsg:     "preemption gated",
				quotaReservedReason: kueue.PreemptionGated,
			},
			wantStatus: kueue.WorkloadStatus{
				Conditions: []metav1.Condition{
					{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.PreemptionGated,
						Message: "preemption gated",
					},
					{
						Type:    kueue.WorkloadBlockedOnPreemptionGates,
						Status:  metav1.ConditionTrue,
						Reason:  "PreemptionGated",
						Message: "preemption gated",
					},
					{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadAdmittedReasonNoReservation,
						Message: "The workload has no reservation",
					},
				},
				ResourceRequests: []kueue.PodSetRequest{{Name: kueue.DefaultPodSetName}},
			},
			wantWorkloads: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq": {workload.Key(w1)},
			},
			wantStatusUpdates: 1,
		},
		"preemption gated while BlockedOnPreemptionGates is already set": {
			wl: utiltestingapi.MakeWorkload("w1", "ns1").
				Queue(kueue.LocalQueueName(q1.Name)).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
					Message: "didn't fit",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadBlockedOnPreemptionGates,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.PreemptionGated,
					Message: "preemption gated",
				}).
				Obj(),
			e: entry{
				status:              preemptionGated,
				inadmissibleMsg:     "preemption gated",
				quotaReservedReason: kueue.PreemptionGated,
			},
			wantStatus: kueue.WorkloadStatus{
				Conditions: []metav1.Condition{
					{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.PreemptionGated,
						Message: "preemption gated",
					},
					{
						Type:    kueue.WorkloadBlockedOnPreemptionGates,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.PreemptionGated,
						Message: "preemption gated",
					},
					{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadAdmittedReasonNoReservation,
						Message: "The workload has no reservation",
					},
				},
				ResourceRequests: []kueue.PodSetRequest{{Name: kueue.DefaultPodSetName}},
			},
			wantWorkloads: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq": {workload.Key(w1)},
			},
			wantStatusUpdates: 1,
		},
	}

	for name, tc := range cases {
		for _, unadmittedWorkloadsObservabilityEnabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/observability_%t", name, unadmittedWorkloadsObservabilityEnabled), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.UnadmittedWorkloadsObservability, unadmittedWorkloadsObservabilityEnabled)
				ctx, _ := utiltesting.ContextWithLog(t)

				updates := 0
				wl := w1
				if tc.wl != nil {
					wl = tc.wl
				}
				objs := []client.Object{wl, q1, utiltesting.MakeNamespace("ns1")}
				cl := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						updates++
						return client.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					},
					SubResourceApply: func(ctx context.Context, client client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						updates++
						return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, client, subResourceName, applyConf, opts...)
					},
				}).WithObjects(objs...).WithStatusSubresource(objs...).Build()
				recorder := &utiltesting.EventRecorder{}
				cqCache := schdcache.New(cl)
				qManager := qcache.NewManagerForUnitTests(cl, cqCache)
				scheduler := New(qManager, cqCache, cl, recorder, WithPreemptionExpectations(preemptexpectations.New()))
				if err := qManager.AddLocalQueue(ctx, q1); err != nil {
					t.Fatalf("Inserting queue %s/%s in manager: %v", q1.Namespace, q1.Name, err)
				}
				if err := qManager.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
				}
				if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Inserting clusterQueue %s to cache: %v", cq.Name, err)
				}
				if !cqCache.ClusterQueueActive(kueue.ClusterQueueReference(cq.Name)) {
					t.Fatalf("Status of ClusterQueue %s should be active", cq.Name)
				}

				wInfos := qManager.Heads(ctx)
				if len(wInfos) != 1 {
					t.Fatalf("Failed getting heads in cluster queue")
				}
				tc.e.Head = wInfos[0]
				scheduler.requeueAndUpdate(ctx, tc.e)

				qDump := qManager.Dump()
				if diff := cmp.Diff(tc.wantWorkloads, qDump, cmpDump...); diff != "" {
					t.Errorf("Unexpected elements in the cluster queue (-want,+got):\n%s", diff)
				}

				inadmissibleDump := qManager.DumpInadmissible()
				if diff := cmp.Diff(tc.wantInadmissible, inadmissibleDump, cmpDump...); diff != "" {
					t.Errorf("Unexpected elements in the inadmissible stage of the cluster queue (-want,+got):\n%s", diff)
				}

				var updatedWl kueue.Workload
				if err := cl.Get(ctx, client.ObjectKeyFromObject(w1), &updatedWl); err != nil {
					t.Fatalf("Failed obtaining updated object: %v", err)
				}

				wantStatus := *tc.wantStatus.DeepCopy()
				if !unadmittedWorkloadsObservabilityEnabled {
					wantStatus.Conditions = utiltesting.AdjustConditionsForDisabledObservabilityInScheduler(wantStatus.Conditions)
				}

				if diff := cmp.Diff(wantStatus, updatedWl.Status,
					cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
					cmpopts.SortSlices(func(a, b metav1.Condition) bool {
						return a.Type < b.Type
					})); diff != "" {
					t.Errorf("Unexpected status after updating (-want,+got):\n%s", diff)
				}
				// Make sure a second call doesn't make unnecessary updates.
				scheduler.requeueAndUpdate(ctx, tc.e)
				if updates != tc.wantStatusUpdates {
					t.Errorf("Observed %d status updates, want %d", updates, tc.wantStatusUpdates)
				}
			})
		}
	}
}

// TestStatusUpdateWhenWorkloadDeleted covers a pending Workload that is deleted
// while a scheduling cycle holds it: the failed status write is expected, so it must
// not be logged as an error, and no event is recorded for the deleted Workload.
func TestStatusUpdateWhenWorkloadDeleted(t *testing.T) {
	cases := map[string]struct {
		podsReadyTracking bool
		run               func(ctx context.Context, log logr.Logger, s *Scheduler, e *entry)
	}{
		"requeue after the workload did not fit": {
			run: func(ctx context.Context, _ logr.Logger, s *Scheduler, e *entry) {
				e.status = notNominated
				e.inadmissibleMsg = "didn't fit"
				e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonWaitingForQuota
				s.requeueAndUpdate(ctx, *e)
			},
		},
		"block admission while admitted workloads are not ready": {
			podsReadyTracking: true,
			run: func(ctx context.Context, log logr.Logger, s *Scheduler, e *entry) {
				// Cancelled so that WaitForPodsReady returns instead of blocking on the not-ready Workload.
				ctx, cancel := context.WithCancel(ctx)
				cancel()
				s.waitForPodsReadyIfNeeded(ctx, log, e)
			},
		},
	}
	for name, tc := range cases {
		for _, mergePatch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/WorkloadRequestUseMergePatch=%t", name, mergePatch), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, mergePatch)
				logger := ktesting.NewLogger(t, ktesting.NewConfig(ktesting.BufferLogs(true)))
				ctx := ctrl.LoggerInto(t.Context(), logger)

				cq := utiltestingapi.MakeClusterQueue("cq").Obj()
				lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
				wl := utiltestingapi.MakeWorkload("wl", "ns").Queue(kueue.LocalQueueName(lq.Name)).Obj()
				objs := []client.Object{wl, lq, utiltesting.MakeNamespace("ns")}
				cl := utiltesting.NewClientBuilder().
					WithInterceptorFuncs(interceptor.Funcs{SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration}).
					WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
					WithObjects(objs...).WithStatusSubresource(objs...).Build()
				recorder := &utiltesting.EventRecorder{}
				cqCache := schdcache.New(cl, schdcache.WithPodsReadyTracking(tc.podsReadyTracking))
				qManager := qcache.NewManagerForUnitTests(cl, cqCache)
				scheduler := New(qManager, cqCache, cl, recorder, WithPreemptionExpectations(preemptexpectations.New()))
				if err := qManager.AddLocalQueue(ctx, lq); err != nil {
					t.Fatalf("Inserting queue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
				}
				if err := qManager.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
				}
				if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Inserting clusterQueue %s to cache: %v", cq.Name, err)
				}
				if tc.podsReadyTracking {
					notReady := utiltestingapi.MakeWorkload("not-ready", "ns").SimpleReserveQuota(kueue.ClusterQueueReference(cq.Name), "default", time.Now()).Obj()
					if !cqCache.AddOrUpdateWorkload(ctx, logger, notReady) {
						t.Fatalf("Adding workload %s to cache", notReady.Name)
					}
				}

				heads := qManager.Heads(ctx)
				if len(heads) != 1 {
					t.Fatalf("Got %d heads, want 1", len(heads))
				}
				if err := cl.Delete(ctx, wl); err != nil {
					t.Fatalf("Deleting workload: %v", err)
				}
				tc.run(ctx, logger, scheduler, &entry{Head: heads[0]})

				for _, entry := range logger.GetSink().(ktesting.Underlier).GetBuffer().Data() {
					if entry.Type == ktesting.LogError {
						t.Errorf("Unexpected error log %q: %v", entry.Message, entry.Err)
					}
				}
				if len(recorder.RecordedEvents) != 0 {
					t.Errorf("Unexpected events: %+v", recorder.RecordedEvents)
				}
			})
		}
	}
}

// TestEntryMarkSkipped covers whether a Workload skipped because of contention keeps the
// flavor scan progress it recorded this cycle.
//
// Both markSkipped call sites skip on contention rather than on the flavor itself: capacity
// consumed by a Workload processed earlier in the cycle, or preemption targets already
// claimed by another entry. features.FlavorFungibilityPreserveScanProgress decides whether the next
// cycle resumes the scan or restarts it from the first flavor.
func TestEntryMarkSkipped(t *testing.T) {
	cases := map[string]struct {
		preserveProgress       bool
		wantFlavorScanStateNil bool
	}{
		"without the gate the assignment is discarded so every flavor is retried": {
			preserveProgress:       false,
			wantFlavorScanStateNil: true,
		},
		"with the gate the assignment is kept so the scan resumes": {
			preserveProgress:       true,
			wantFlavorScanStateNil: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.FlavorFungibilityPreserveScanProgress, tc.preserveProgress)

			e := entry{
				FlavorScanState: &workload.FlavorScanState{
					TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
						{corev1.ResourceCPU: sets.New[kueue.ResourceFlavorReference]("flavor-0")},
					},
				},
			}

			e.markSkipped("Workload no longer fits after processing another workload")

			if e.status != skipped {
				t.Errorf("status = %v, want %v", e.status, skipped)
			}
			if want := "Workload no longer fits after processing another workload"; e.inadmissibleMsg != want {
				t.Errorf("inadmissibleMsg = %q, want %q", e.inadmissibleMsg, want)
			}
			if got := e.FlavorScanState == nil; got != tc.wantFlavorScanStateNil {
				t.Errorf("FlavorScanState == nil is %v, want %v", got, tc.wantFlavorScanStateNil)
			}
			if !tc.wantFlavorScanStateNil {
				// The retained progress must still name the flavor that was tried, since
				// that is what triedFlavorsForPodSetResource reads.
				want := sets.New[kueue.ResourceFlavorReference]("flavor-0")
				if got := e.FlavorScanState.TriedFlavors[0][corev1.ResourceCPU]; !got.Equal(want) {
					t.Errorf("retained TriedFlavors = %v, want %v", got, want)
				}
			}
		})
	}
}

func TestEntryMarkPreemptionOutcome(t *testing.T) {
	assignmentState := &workload.FlavorScanState{}

	cases := map[string]struct {
		preempted              int
		errors                 int
		wantMessage            string
		wantRequeueReason      qcache.RequeueReason
		wantFlavorScanStateNil bool
	}{
		"pending preemption": {
			preempted:              2,
			wantMessage:            "fits with preemption. Pending the preemption of 2 workload(s)",
			wantRequeueReason:      qcache.RequeueReasonPendingPreemption,
			wantFlavorScanStateNil: true,
		},
		"failed preemption": {
			errors:                 2,
			wantMessage:            "fits with preemption. Preempting 2 workload(s) failed, will retry.",
			wantRequeueReason:      qcache.RequeueReasonPreemptionFailed,
			wantFlavorScanStateNil: true,
		},
		"preempted takes precedence over errors": {
			preempted:              1,
			errors:                 1,
			wantMessage:            "fits with preemption. Pending the preemption of 1 workload(s)",
			wantRequeueReason:      qcache.RequeueReasonPendingPreemption,
			wantFlavorScanStateNil: true,
		},
		"no outcome": {
			wantMessage:            "fits with preemption",
			wantRequeueReason:      qcache.RequeueReasonGeneric,
			wantFlavorScanStateNil: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := entry{
				inadmissibleMsg: "fits with preemption",
				FlavorScanState: assignmentState,
			}

			e.markPreemptionOutcome(tc.preempted, tc.errors)

			if e.inadmissibleMsg != tc.wantMessage {
				t.Errorf("Unexpected inadmissible message\nwant: %q\ngot:  %q", tc.wantMessage, e.inadmissibleMsg)
			}
			if e.requeueReason != tc.wantRequeueReason {
				t.Errorf("Unexpected requeue reason\nwant: %q\ngot:  %q", tc.wantRequeueReason, e.requeueReason)
			}
			if got := e.FlavorScanState == nil; got != tc.wantFlavorScanStateNil {
				t.Errorf("Unexpected FlavorScanState nil status\nwant: %v\ngot:  %v", tc.wantFlavorScanStateNil, got)
			}
		})
	}
}

func TestEntryComparerLess(t *testing.T) {
	now := time.Now()
	cohort := kueue.CohortReference("test-cohort")

	cpuDefault := resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}

	for name, tc := range map[string]struct {
		a            *entry
		b            *entry
		drsValues    map[drsKey]schdcache.DRS
		requestedFRs map[workload.Reference]resources.FlavorResourceQuantities
		featureGates map[featuregate.Feature]bool
		wantLess     bool
	}{
		"non-borrowing subtree preferred over borrowing subtree": {
			a: &entry{
				Obj: &kueue.Workload{
					Name:              "nominal",
					Namespace:         "default",
					CreationTimestamp: metav1.NewTime(now.Add(time.Second))},
			},
			b: &entry{
				Obj: &kueue.Workload{
					Name:              "borrowing",
					Namespace:         "default",
					CreationTimestamp: metav1.NewTime(now)},
			},
			drsValues: map[drsKey]schdcache.DRS{
				{parentCohort: cohort, workloadKey: "default/nominal"}:   {},
				{parentCohort: cohort, workloadKey: "default/borrowing"}: schdcache.BorrowingDRS(cpuDefault),
			},
			requestedFRs: map[workload.Reference]resources.FlavorResourceQuantities{
				"default/nominal":   {cpuDefault: resources.NewAmount(1)},
				"default/borrowing": {cpuDefault: resources.NewAmount(1)},
			},
			wantLess: true,
		},
		"both borrowing on requested flavors falls through to FIFO": {
			a: &entry{
				Obj: &kueue.Workload{
					Name:              "borrow-a",
					Namespace:         "default",
					CreationTimestamp: metav1.NewTime(now.Add(time.Second))},
			},
			b: &entry{
				Obj: &kueue.Workload{
					Name:              "borrow-b",
					Namespace:         "default",
					CreationTimestamp: metav1.NewTime(now)},
			},
			drsValues: map[drsKey]schdcache.DRS{
				{parentCohort: cohort, workloadKey: "default/borrow-a"}: schdcache.BorrowingDRS(cpuDefault),
				{parentCohort: cohort, workloadKey: "default/borrow-b"}: schdcache.BorrowingDRS(cpuDefault),
			},
			requestedFRs: map[workload.Reference]resources.FlavorResourceQuantities{
				"default/borrow-a": {cpuDefault: resources.NewAmount(1)},
				"default/borrow-b": {cpuDefault: resources.NewAmount(1)},
			},
			wantLess: false,
		},
		"lower DRS preferred over higher DRS": {
			a: &entry{
				Obj: &kueue.Workload{
					Name:              "lower-drs",
					Namespace:         "default",
					CreationTimestamp: metav1.NewTime(now.Add(time.Second))},
			},
			b: &entry{
				Obj: &kueue.Workload{
					Name:              "higher-drs",
					Namespace:         "default",
					CreationTimestamp: metav1.NewTime(now)},
			},
			drsValues: map[drsKey]schdcache.DRS{
				{parentCohort: cohort, workloadKey: "default/lower-drs"}:  schdcache.NegativeDRS(),
				{parentCohort: cohort, workloadKey: "default/higher-drs"}: {},
			},
			wantLess: true,
		},
		"both non-borrowing falls through to FIFO": {
			a: &entry{
				Obj: &kueue.Workload{
					Name:              "older",
					Namespace:         "default",
					CreationTimestamp: metav1.NewTime(now)},
			},
			b: &entry{
				Obj: &kueue.Workload{
					Name:              "newer",
					Namespace:         "default",
					CreationTimestamp: metav1.NewTime(now.Add(time.Second))},
			},
			wantLess: true,
		},
		"a is preemptor, b not, feature enabled": {
			a: &entry{
				Obj: &kueue.Workload{
					Name:      "preemptor-borrowing",
					Namespace: "default",
				},
				IsPreemptor: true,
			},
			b: &entry{
				Obj: &kueue.Workload{
					Name:      "not-preemptor-nominal",
					Namespace: "default",
				},
			},
			drsValues: map[drsKey]schdcache.DRS{
				{parentCohort: cohort, workloadKey: "default/preemptor-borrowing"}:   schdcache.BorrowingDRS(cpuDefault),
				{parentCohort: cohort, workloadKey: "default/not-preemptor-nominal"}: {},
			},
			requestedFRs: map[workload.Reference]resources.FlavorResourceQuantities{
				"default/preemptor-borrowing":   {cpuDefault: resources.NewAmount(1)},
				"default/not-preemptor-nominal": {cpuDefault: resources.NewAmount(1)},
			},
			featureGates: map[featuregate.Feature]bool{
				features.PrioritizePreemptorWorkloads: true,
			},
			wantLess: true,
		},
		"a is preemptor, b not, feature disabled": {
			a: &entry{
				Obj: &kueue.Workload{
					Name:      "preemptor-borrowing",
					Namespace: "default",
				},
				IsPreemptor: true,
			},
			b: &entry{
				Obj: &kueue.Workload{
					Name:      "not-preemptor-nominal",
					Namespace: "default",
				},
			},
			drsValues: map[drsKey]schdcache.DRS{
				{parentCohort: cohort, workloadKey: "default/preemptor-borrowing"}:   schdcache.BorrowingDRS(cpuDefault),
				{parentCohort: cohort, workloadKey: "default/not-preemptor-nominal"}: {},
			},
			requestedFRs: map[workload.Reference]resources.FlavorResourceQuantities{
				"default/preemptor-borrowing":   {cpuDefault: resources.NewAmount(1)},
				"default/not-preemptor-nominal": {cpuDefault: resources.NewAmount(1)},
			},
			featureGates: map[featuregate.Feature]bool{
				features.PrioritizePreemptorWorkloads: false,
			},
			wantLess: false,
		},
		"both are preemptors, feature enabled": {
			a: &entry{
				Obj: &kueue.Workload{
					Name:      "preemptor-borrowing",
					Namespace: "default",
				},
				IsPreemptor: true,
			},
			b: &entry{
				Obj: &kueue.Workload{
					Name:      "preemptor-nominal",
					Namespace: "default",
				},
				IsPreemptor: true,
			},
			drsValues: map[drsKey]schdcache.DRS{
				{parentCohort: cohort, workloadKey: "default/preemptor-borrowing"}: schdcache.BorrowingDRS(cpuDefault),
				{parentCohort: cohort, workloadKey: "default/preemptor-nominal"}:   {},
			},
			requestedFRs: map[workload.Reference]resources.FlavorResourceQuantities{
				"default/preemptor-borrowing": {cpuDefault: resources.NewAmount(1)},
				"default/preemptor-nominal":   {cpuDefault: resources.NewAmount(1)},
			},
			featureGates: map[featuregate.Feature]bool{
				features.PrioritizePreemptorWorkloads: true,
			},
			wantLess: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.featureGates != nil {
				features.SetFeatureGatesDuringTest(t, tc.featureGates)
			}
			drsValues := tc.drsValues
			if drsValues == nil {
				drsValues = make(map[drsKey]schdcache.DRS)
			}
			ec := &entryComparer{
				drsValues:    drsValues,
				requestedFRs: tc.requestedFRs,
			}
			got := ec.less(tc.a, tc.b, cohort)
			if got != tc.wantLess {
				t.Errorf("less(%s, %s) = %v, want %v", tc.a.Obj.Name, tc.b.Obj.Name, got, tc.wantLess)
			}
		})
	}
}

func TestResourcesToReserve(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	resourceFlavors := []*kueue.ResourceFlavor{
		utiltestingapi.MakeResourceFlavor("on-demand").Obj(),
		utiltestingapi.MakeResourceFlavor("spot").Obj(),
		utiltestingapi.MakeResourceFlavor("model-a").Obj(),
		utiltestingapi.MakeResourceFlavor("model-b").Obj(),
	}
	cq := utiltestingapi.MakeClusterQueue("cq").
		Cohort("eng").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("on-demand").
				Resource(corev1.ResourceMemory, "100").Obj(),
			*utiltestingapi.MakeFlavorQuotas("spot").
				Resource(corev1.ResourceMemory, "0", "100").Obj(),
		).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("model-a").
				Resource("gpu", "10", "0").Obj(),
			*utiltestingapi.MakeFlavorQuotas("model-b").
				Resource("gpu", "10", "5").Obj(),
		).
		QueueingStrategy(kueue.StrictFIFO).
		Obj()

	cases := map[string]struct {
		assignmentMode  flavorassigner.FlavorAssignmentMode
		borrowing       int
		assignmentUsage resources.FlavorResourceQuantities
		cqUsage         resources.FlavorResourceQuantities
		wantReserved    resources.FlavorResourceQuantities
	}{
		"Reserved memory and gpu less than assignment usage, assignment preempts": {
			assignmentMode: flavorassigner.Preempt,
			assignmentUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("on-demand"), Resource: corev1.ResourceMemory}: resources.NewAmount(50),
				{Flavor: kueue.ResourceFlavorReference("model-a"), Resource: "gpu"}:                   resources.NewAmount(6),
			},
			cqUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("on-demand"), Resource: corev1.ResourceMemory}: resources.NewAmount(60),
				{Flavor: kueue.ResourceFlavorReference("spot"), Resource: corev1.ResourceMemory}:      resources.NewAmount(50),
				{Flavor: kueue.ResourceFlavorReference("model-a"), Resource: "gpu"}:                   resources.NewAmount(6),
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}:                   resources.NewAmount(2),
			},
			wantReserved: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("on-demand"), Resource: corev1.ResourceMemory}: resources.NewAmount(40),
				{Flavor: kueue.ResourceFlavorReference("model-a"), Resource: "gpu"}:                   resources.NewAmount(4),
			},
		},
		"Reserved memory equal assignment usage, assignment preempts": {
			assignmentMode: flavorassigner.Preempt,
			assignmentUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("on-demand"), Resource: corev1.ResourceMemory}: resources.NewAmount(30),
				{Flavor: kueue.ResourceFlavorReference("model-a"), Resource: "gpu"}:                   resources.NewAmount(2),
			},
			cqUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("on-demand"), Resource: corev1.ResourceMemory}: resources.NewAmount(60),
				{Flavor: kueue.ResourceFlavorReference("spot"), Resource: corev1.ResourceMemory}:      resources.NewAmount(50),
				{Flavor: kueue.ResourceFlavorReference("model-a"), Resource: "gpu"}:                   resources.NewAmount(2),
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}:                   resources.NewAmount(2),
			},
			wantReserved: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("on-demand"), Resource: corev1.ResourceMemory}: resources.NewAmount(30),
				{Flavor: kueue.ResourceFlavorReference("model-a"), Resource: "gpu"}:                   resources.NewAmount(2),
			},
		},
		"Reserved memory equal assignment usage, assignment fits": {
			assignmentMode: flavorassigner.Fit,
			assignmentUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("on-demand"), Resource: corev1.ResourceMemory}: resources.NewAmount(50),
				{Flavor: kueue.ResourceFlavorReference("model-a"), Resource: "gpu"}:                   resources.NewAmount(2),
			},
			cqUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("on-demand"), Resource: corev1.ResourceMemory}: resources.NewAmount(60),
				{Flavor: kueue.ResourceFlavorReference("spot"), Resource: corev1.ResourceMemory}:      resources.NewAmount(50),
				{Flavor: kueue.ResourceFlavorReference("model-a"), Resource: "gpu"}:                   resources.NewAmount(2),
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}:                   resources.NewAmount(2),
			},
			wantReserved: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("on-demand"), Resource: corev1.ResourceMemory}: resources.NewAmount(50),
				{Flavor: kueue.ResourceFlavorReference("model-a"), Resource: "gpu"}:                   resources.NewAmount(2),
			},
		},
		"Reserved memory is 0, CQ is borrowing, assignment preempts without borrowing": {
			assignmentMode: flavorassigner.Preempt,
			assignmentUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("spot"), Resource: corev1.ResourceMemory}: resources.NewAmount(50),
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}:              resources.NewAmount(2),
			},
			cqUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("on-demand"), Resource: corev1.ResourceMemory}: resources.NewAmount(60),
				{Flavor: kueue.ResourceFlavorReference("spot"), Resource: corev1.ResourceMemory}:      resources.NewAmount(60),
				{Flavor: kueue.ResourceFlavorReference("model-a"), Resource: "gpu"}:                   resources.NewAmount(2),
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}:                   resources.NewAmount(10),
			},
			wantReserved: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("spot"), Resource: corev1.ResourceMemory}: resources.NewAmount(0),
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}:              resources.NewAmount(0),
			},
		},
		"Reserved memory cut by nominal+borrowing quota, assignment preempts and borrows": {
			assignmentMode: flavorassigner.Preempt,
			borrowing:      1,
			assignmentUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("spot"), Resource: corev1.ResourceMemory}: resources.NewAmount(50),
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}:              resources.NewAmount(2),
			},
			cqUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("on-demand"), Resource: corev1.ResourceMemory}: resources.NewAmount(60),
				{Flavor: kueue.ResourceFlavorReference("spot"), Resource: corev1.ResourceMemory}:      resources.NewAmount(60),
				{Flavor: kueue.ResourceFlavorReference("model-a"), Resource: "gpu"}:                   resources.NewAmount(2),
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}:                   resources.NewAmount(10),
			},
			wantReserved: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("spot"), Resource: corev1.ResourceMemory}: resources.NewAmount(40),
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}:              resources.NewAmount(2),
			},
		},
		"Reserved memory equal assignment usage, CQ borrowing limit is nil": {
			assignmentMode: flavorassigner.Preempt,
			borrowing:      1,
			assignmentUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("on-demand"), Resource: corev1.ResourceMemory}: resources.NewAmount(50),
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}:                   resources.NewAmount(2),
			},
			cqUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("on-demand"), Resource: corev1.ResourceMemory}: resources.NewAmount(60),
				{Flavor: kueue.ResourceFlavorReference("spot"), Resource: corev1.ResourceMemory}:      resources.NewAmount(60),
				{Flavor: kueue.ResourceFlavorReference("model-a"), Resource: "gpu"}:                   resources.NewAmount(2),
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}:                   resources.NewAmount(10),
			},
			wantReserved: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("on-demand"), Resource: corev1.ResourceMemory}: resources.NewAmount(50),
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}:                   resources.NewAmount(2),
			},
		},
		"Reserved gpu is what is left under the borrowing limit, assignment preempts while borrowing": {
			assignmentMode: flavorassigner.Preempt,
			borrowing:      1,
			assignmentUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}: resources.NewAmount(4),
			},
			cqUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}: resources.NewAmount(12),
			},
			wantReserved: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}: resources.NewAmount(3),
			},
		},
		"Reserved gpu is zero when usage is already past the borrowing limit, assignment preempts while borrowing": {
			assignmentMode: flavorassigner.Preempt,
			borrowing:      1,
			assignmentUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}: resources.NewAmount(4),
			},
			cqUsage: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}: resources.NewAmount(20),
			},
			wantReserved: resources.FlavorResourceQuantities{
				{Flavor: kueue.ResourceFlavorReference("model-b"), Resource: "gpu"}: resources.NewAmount(0),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			assignment := flavorassigner.Assignment{
				PodSets: []flavorassigner.PodSetAssignment{{
					Name:    "memory",
					Status:  *flavorassigner.NewStatus("needs to preempt"),
					Flavors: flavorassigner.ResourceAssignment{corev1.ResourceMemory: &flavorassigner.FlavorAssignment{Mode: tc.assignmentMode}},
				},
					{
						Name:    "gpu",
						Status:  *flavorassigner.NewStatus("needs to preempt"),
						Flavors: flavorassigner.ResourceAssignment{"gpu": &flavorassigner.FlavorAssignment{Mode: tc.assignmentMode}},
					},
				},
				Borrowing: tc.borrowing,
				Usage:     workload.Usage{Quota: workload.ResourceUsage{Assigned: tc.assignmentUsage}},
			}
			e := &entry{assignment: assignment, Info: *workload.NewInfo(log,
				&kueue.Workload{},
			)}
			cl := utiltesting.NewClientBuilder().
				WithLists(&kueue.ClusterQueueList{Items: []kueue.ClusterQueue{*cq}}).
				Build()
			cqCache := schdcache.New(cl)
			for _, flavor := range resourceFlavors {
				cqCache.AddOrUpdateResourceFlavor(log, flavor)
			}
			err := cqCache.AddClusterQueue(ctx, cq)
			if err != nil {
				t.Errorf("Error when adding ClusterQueue to the cache: %v", err)
			}

			i := 0
			for fr, v := range tc.cqUsage {
				quantity := resources.NewResourceFormatter().AmountQuantity(fr.Resource, v)
				admission := utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(fr.Resource, fr.Flavor, quantity.String()).
						Obj()).
					Obj()
				wl := utiltestingapi.MakeWorkload(fmt.Sprintf("workload-%d", i), "default-namespace").ReserveQuotaAt(admission, now).Obj()
				cqCache.AddOrUpdateWorkload(t.Context(), log, wl)
				i++
			}
			snapshot, err := cqCache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			cqSnapshot := snapshot.ClusterQueue("cq")

			got := resourcesToReserve(log, e, cqSnapshot)
			if diff := cmp.Diff(tc.wantReserved, got.Quota.Assigned); diff != "" {
				t.Errorf("Unexpected reserved resources (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestSchedulerWhenWorkloadModifiedConcurrently(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	ns := utiltesting.MakeNamespaceWrapper("default").Obj()
	rf := utiltestingapi.MakeResourceFlavor("rf").Obj()
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(rf.Name).
				Resource(corev1.ResourceCPU, "1").
				Obj(),
		).Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", metav1.NamespaceDefault).ClusterQueue(cq.Name).Obj()

	testCases := map[string]struct {
		workload      *kueue.Workload
		wantWorkloads []kueue.Workload
		wantEvents    []utiltesting.EventRecord
	}{
		"use patch in admit": {
			workload: utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
				ResourceVersion("1").
				Queue(kueue.LocalQueueName(lq.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				Obj(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
					ResourceVersion("1").
					Queue(kueue.LocalQueueName(lq.Name)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ResourceVersion("3").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1").
								Obj()).
							Obj(),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord(metav1.NamespaceDefault, "wl", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord(metav1.NamespaceDefault, "wl", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"use patch in requeueAndUpdate": {
			workload: utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
				ResourceVersion("1").
				Queue(kueue.LocalQueueName(lq.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				Obj(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
					ResourceVersion("1").
					Queue(kueue.LocalQueueName(lq.Name)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ResourceVersion("3").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient quota for cpu in flavor rf, previously considered podsets requests (0) + current podset request (2) > maximum capacity (1)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: kueue.DefaultPodSetName,
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord(metav1.NamespaceDefault, "wl", kueue.WorkloadQuotaReservedReasonExceedsMaxQuota, corev1.EventTypeWarning).Obj(),
			},
		},
	}

	scenarios := []map[featuregate.Feature]bool{
		{
			features.WorkloadRequestUseMergePatch:     false,
			features.UnadmittedWorkloadsObservability: false,
		},
		{
			features.WorkloadRequestUseMergePatch:     false,
			features.UnadmittedWorkloadsObservability: true,
		},
		{
			features.WorkloadRequestUseMergePatch:     true,
			features.UnadmittedWorkloadsObservability: false,
		},
		{
			features.WorkloadRequestUseMergePatch:     true,
			features.UnadmittedWorkloadsObservability: true,
		},
	}

	for name, tc := range testCases {
		for _, scenario := range scenarios {
			t.Run(
				fmt.Sprintf("%s WorkloadRequestUseMergePatch:%t observability:%t", name, scenario[features.WorkloadRequestUseMergePatch], scenario[features.UnadmittedWorkloadsObservability]),
				func(t *testing.T) {
					features.SetFeatureGatesDuringTest(t, scenario)
					ctx, log := utiltesting.ContextWithLog(t)
					var patched bool
					clientBuilder := utiltesting.NewClientBuilder().
						WithObjects(ns.DeepCopy(), rf.DeepCopy(), cq.DeepCopy(), lq.DeepCopy(), tc.workload).
						WithStatusSubresource(&kueue.Workload{}).
						WithInterceptorFuncs(interceptor.Funcs{
							SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
								if _, ok := obj.(*kueue.Workload); ok && subResourceName == "status" && !patched {
									patched = true
									// Simulate concurrent modification by another controller
									wlCopy := tc.workload.DeepCopy()
									if wlCopy.Labels == nil {
										wlCopy.Labels = make(map[string]string, 1)
									}
									wlCopy.Labels["test.kueue.x-k8s.io/timestamp"] = time.Now().String()
									if err := c.Update(ctx, wlCopy); err != nil {
										return err
									}
								}
								return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
							},
							SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
								if subResourceName == "status" && !patched {
									patched = true
									// Simulate concurrent modification by another controller
									wlCopy := tc.workload.DeepCopy()
									if wlCopy.Labels == nil {
										wlCopy.Labels = make(map[string]string, 1)
									}
									wlCopy.Labels["test.kueue.x-k8s.io/timestamp"] = time.Now().String()
									if err := c.Update(ctx, wlCopy); err != nil {
										return err
									}
								}
								return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
							},
						})
					cl := clientBuilder.Build()
					recorder := &utiltesting.EventRecorder{}

					cqCache := schdcache.New(cl)
					qManager := qcache.NewManagerForUnitTests(cl, cqCache)

					cqCache.AddOrUpdateResourceFlavor(log, rf.DeepCopy())
					if err := cqCache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
						t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
					}
					if err := qManager.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
						t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
					}
					if err := qManager.AddLocalQueue(ctx, lq.DeepCopy()); err != nil {
						t.Fatalf("Inserting queue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
					}

					scheduler := New(qManager, cqCache, cl, recorder, WithClock(t, testingclock.NewFakeClock(now)), WithPreemptionExpectations(preemptexpectations.New()))

					wg := sync.WaitGroup{}
					scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
						func() { wg.Add(1) },
						func() { wg.Done() },
					))

					ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
					go qManager.CleanUpOnContext(ctx)
					defer cancel()

					scheduler.schedule(ctx)
					wg.Wait()

					gotWorkloads := &kueue.WorkloadList{}
					err := cl.List(ctx, gotWorkloads)
					if err != nil {
						t.Fatalf("Unexpected list workloads error: %v", err)
					}

					wantWorkloads := make([]kueue.Workload, len(tc.wantWorkloads))
					for i := range tc.wantWorkloads {
						wantWorkloads[i] = *tc.wantWorkloads[i].DeepCopy()
					}
					if !scenario[features.UnadmittedWorkloadsObservability] {
						utiltesting.AdjustWorkloadsForDisabledObservabilityInScheduler(wantWorkloads)
					}

					opts := cmp.Options{
						cmpopts.EquateEmpty(),
						cmpopts.IgnoreFields(metav1.ObjectMeta{}, "Labels"),
					}

					if diff := cmp.Diff(wantWorkloads, gotWorkloads.Items, opts); diff != "" {
						t.Errorf("Unexpected scheduled workloads (-want,+got):\n%s", diff)
					}

					var wantEvents []utiltesting.EventRecord
					if tc.wantEvents != nil {
						wantEvents = make([]utiltesting.EventRecord, len(tc.wantEvents))
						copy(wantEvents, tc.wantEvents)
						if !scenario[features.UnadmittedWorkloadsObservability] {
							utiltesting.AdjustEventsForDisabledObservabilityInScheduler(wantEvents)
						}
					}
					if diff := cmp.Diff(wantEvents, recorder.RecordedEvents,
						cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message"),
					); diff != "" {
						t.Errorf("Unexpected events (-want/+got):\n%s", diff)
					}
				},
			)
		}
	}
}

func TestSchedulerNotifiesWatchersWhenAssumedWorkloadAdmissionFailsWithNotFound(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	ctx, log := utiltesting.ContextWithLog(t)

	ns := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).Obj()
	rf := utiltestingapi.MakeResourceFlavor("rf").Obj()
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(rf.Name).
				Resource(corev1.ResourceCPU, "1").
				Obj(),
		).Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", metav1.NamespaceDefault).ClusterQueue(cq.Name).Obj()
	wl := utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
		ResourceVersion("1").
		Queue(kueue.LocalQueueName(lq.Name)).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		Obj()

	var patchAttempted bool
	cl := utiltesting.NewClientBuilder().
		WithObjects(ns, rf, cq, lq, wl).
		WithStatusSubresource(&kueue.Workload{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
				patchAttempted = true
				return apierrors.NewNotFound(kueue.Resource("workload"), wl.Name)
			},
		}).
		Build()

	cqCache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cqCache)
	watcher := &workloadUpdateWatcherRecorder{}
	qManager.AddWorkloadUpdateWatcher(watcher)

	cqCache.AddOrUpdateResourceFlavor(log, rf)
	if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
	}
	if err := qManager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
	}
	if err := qManager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("Inserting queue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
	}

	scheduler := New(qManager, cqCache, cl, &utiltesting.EventRecorder{}, WithClock(t, testingclock.NewFakeClock(now)), WithPreemptionExpectations(preemptexpectations.New()))
	wg := sync.WaitGroup{}
	scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
		func() { wg.Add(1) },
		func() { wg.Done() },
	))

	ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
	go qManager.CleanUpOnContext(ctx)
	defer cancel()

	scheduler.schedule(ctx)
	wg.Wait()

	if !patchAttempted {
		t.Fatal("Expected scheduler to patch workload admission")
	}
	if !cqCache.ClusterQueueEmpty(kueue.ClusterQueueReference(cq.Name)) {
		t.Fatal("Expected failed assumed workload to be removed from ClusterQueue cache")
	}
	if watcher.oldWl == nil {
		t.Fatal("Expected workload update watcher to be notified about the assumed workload removal")
	}
	if watcher.newWl != nil {
		t.Errorf("Expected delete-like workload notification, got new workload %s/%s", watcher.newWl.Namespace, watcher.newWl.Name)
	}
	if got, want := watcher.oldWl.Status.Admission.ClusterQueue, kueue.ClusterQueueReference(cq.Name); got != want {
		t.Errorf("Unexpected notified workload ClusterQueue: got %q, want %q", got, want)
	}
}

func TestSchedulerDropsAssumedWorkloadWhenFirstPassAdmissionWriteFails(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	ns := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).Obj()
	rf := utiltestingapi.MakeResourceFlavor("rf").Obj()
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(rf.Name).
				Resource(corev1.ResourceCPU, "1").
				Obj(),
		).Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", metav1.NamespaceDefault).ClusterQueue(cq.Name).Obj()
	wl := utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
		ResourceVersion("1").
		Queue(kueue.LocalQueueName(lq.Name)).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		Obj()

	cases := map[string]struct {
		// writeErr is returned by every workload status write.
		writeErr error
		// wantMergePatchWrites is the number of writes with merge patch, which retries on conflict.
		wantMergePatchWrites int
	}{
		"internal error": {
			writeErr:             apierrors.NewInternalError(errors.New("etcd unavailable")),
			wantMergePatchWrites: 1,
		},
		"conflict": {
			writeErr:             apierrors.NewConflict(kueue.Resource("workloads"), wl.Name, errors.New("the object has been modified")),
			wantMergePatchWrites: retry.DefaultRetry.Steps,
		},
	}

	for name, tc := range cases {
		for _, useMergePatch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s when the WorkloadRequestUseMergePatch feature is %t", name, useMergePatch), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, useMergePatch)
				ctx, log := utiltesting.ContextWithLog(t)

				var statusWrites int
				cl := utiltesting.NewClientBuilder().
					WithObjects(ns.DeepCopy(), rf.DeepCopy(), cq.DeepCopy(), lq.DeepCopy(), wl.DeepCopy()).
					WithStatusSubresource(&kueue.Workload{}).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
							if _, ok := obj.(*kueue.Workload); ok && subResourceName == "status" {
								statusWrites++
								return tc.writeErr
							}
							return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
						},
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							if subResourceName == "status" {
								statusWrites++
								return tc.writeErr
							}
							return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
						},
					}).
					Build()

				recorder := &utiltesting.EventRecorder{}
				cqCache := schdcache.New(cl)
				qManager := qcache.NewManagerForUnitTests(cl, cqCache)
				watcher := &workloadUpdateWatcherRecorder{}
				qManager.AddWorkloadUpdateWatcher(watcher)

				cqCache.AddOrUpdateResourceFlavor(log, rf.DeepCopy())
				if err := cqCache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
					t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
				}
				if err := qManager.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
					t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
				}
				if err := qManager.AddLocalQueue(ctx, lq.DeepCopy()); err != nil {
					t.Fatalf("Inserting queue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
				}

				scheduler := New(qManager, cqCache, cl, recorder, WithClock(t, testingclock.NewFakeClock(now)), WithPreemptionExpectations(preemptexpectations.New()))
				wg := sync.WaitGroup{}
				scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
					func() { wg.Add(1) },
					func() { wg.Done() },
				))

				ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
				defer cancel()
				go qManager.CleanUpOnContext(ctx)

				scheduler.schedule(ctx)
				wg.Wait()

				wantWrites := 1
				if useMergePatch {
					wantWrites = tc.wantMergePatchWrites
				}
				if statusWrites != wantWrites {
					t.Errorf("got %d workload status writes, want %d", statusWrites, wantWrites)
				}
				if !cqCache.ClusterQueueEmpty(kueue.ClusterQueueReference(cq.Name)) {
					t.Error("the assumed workload is still in the ClusterQueue cache")
				}
				if watcher.oldWl == nil || watcher.newWl != nil {
					t.Errorf("workload update watchers got old=%v, new=%v; want the workload's removal", watcher.oldWl != nil, watcher.newWl != nil)
				}
				if diff := cmp.Diff([]utiltesting.EventRecord(nil), recorder.RecordedEvents, cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")); diff != "" {
					t.Errorf("unexpected events (-want,+got):\n%s", diff)
				}
				wantQueues := map[kueue.ClusterQueueReference][]workload.Reference{
					kueue.ClusterQueueReference(cq.Name): {workload.Key(wl)},
				}
				if diff := cmp.Diff(wantQueues, qManager.Dump()); diff != "" {
					t.Errorf("the workload was not requeued (-want,+got):\n%s", diff)
				}
			})
		}
	}
}

func TestSchedulerKeepsAdmittedWorkloadWhenCommittedAdmissionWriteReportsError(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	ns := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).Obj()
	rf := utiltestingapi.MakeResourceFlavor("rf").Obj()
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(rf.Name).
				Resource(corev1.ResourceCPU, "1").
				Obj(),
		).Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", metav1.NamespaceDefault).ClusterQueue(cq.Name).Obj()
	wl := utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
		ResourceVersion("1").
		Queue(kueue.LocalQueueName(lq.Name)).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		Obj()
	writeErr := apierrors.NewTimeoutError("request did not complete within the allowed duration", 0)

	for _, useMergePatch := range []bool{false, true} {
		t.Run(fmt.Sprintf("WorkloadRequestUseMergePatch=%t", useMergePatch), func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, useMergePatch)
			ctx, log := utiltesting.ContextWithLog(t)

			var cqCache *schdcache.Cache
			// commitThenFail persists the write and applies the committed Workload to the
			// cache, as its update event would, before the client reports an error.
			commitThenFail := func(ctx context.Context, c client.Client, write func() error) error {
				if err := write(); err != nil {
					return err
				}
				var committed kueue.Workload
				if err := c.Get(ctx, client.ObjectKeyFromObject(wl), &committed); err != nil {
					return err
				}
				if !cqCache.AddOrUpdateWorkload(ctx, log, &committed) {
					t.Error("Failed to apply the committed Workload to the cache")
				}
				return writeErr
			}
			cl := utiltesting.NewClientBuilder().
				WithObjects(ns.DeepCopy(), rf.DeepCopy(), cq.DeepCopy(), lq.DeepCopy(), wl.DeepCopy()).
				WithStatusSubresource(&kueue.Workload{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if _, ok := obj.(*kueue.Workload); ok && subResourceName == "status" {
							return commitThenFail(ctx, c, func() error { return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...) })
						}
						return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					},
					SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						if subResourceName == "status" {
							return commitThenFail(ctx, c, func() error {
								return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
							})
						}
						return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
					},
				}).
				Build()

			cqCache = schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cqCache)
			watcher := &workloadUpdateWatcherRecorder{}
			qManager.AddWorkloadUpdateWatcher(watcher)

			cqCache.AddOrUpdateResourceFlavor(log, rf.DeepCopy())
			if err := cqCache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
			}
			if err := qManager.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
			}
			if err := qManager.AddLocalQueue(ctx, lq.DeepCopy()); err != nil {
				t.Fatalf("Inserting queue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
			}

			scheduler := New(qManager, cqCache, cl, &utiltesting.EventRecorder{}, WithClock(t, testingclock.NewFakeClock(now)), WithPreemptionExpectations(preemptexpectations.New()))
			wg := sync.WaitGroup{}
			scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
				func() { wg.Add(1) },
				func() { wg.Done() },
			))

			ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
			defer cancel()
			go qManager.CleanUpOnContext(ctx)

			scheduler.schedule(ctx)
			wg.Wait()

			var committed kueue.Workload
			if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), &committed); err != nil {
				t.Fatalf("Getting the Workload: %v", err)
			}
			if !workload.HasQuotaReservation(&committed) {
				t.Fatal("The admission write was not committed")
			}
			if !cqCache.IsAdded(*workload.NewInfo(log, &committed)) {
				t.Error("The admitted Workload was removed from the scheduler cache")
			}
			if watcher.newWl == nil && watcher.oldWl != nil {
				t.Error("Workload update watchers were notified about the Workload's removal")
			}
			if diff := cmp.Diff(map[kueue.ClusterQueueReference][]workload.Reference(nil), qManager.Dump()); diff != "" {
				t.Errorf("The admitted Workload was requeued (-want,+got):\n%s", diff)
			}
		})
	}
}

type workloadUpdateWatcherRecorder struct {
	oldWl *kueue.Workload
	newWl *kueue.Workload
}

func (r *workloadUpdateWatcherRecorder) NotifyWorkloadUpdate(oldWl, newWl *kueue.Workload) {
	if oldWl != nil {
		r.oldWl = oldWl.DeepCopy()
	}
	if newWl != nil {
		r.newWl = newWl.DeepCopy()
	}
}

// TestFitsDedupsOverlappingVictims ensures fits() subtracts a victim only once when
// it appears in both preemptedWorkloads and the entry's targets (kueue#14155).
func TestFitsDedupsOverlappingVictims(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()

	cqObj := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
			Resource(corev1.ResourceCPU, "10").
			Obj()).
		Obj()
	flavor := utiltestingapi.MakeResourceFlavor("default").Obj()

	victimWL := utiltestingapi.MakeWorkload("victim", "ns").
		Request(corev1.ResourceCPU, "6").
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "6").
					Obj()).
				Obj(),
			now,
		).
		Obj()
	otherWL := utiltestingapi.MakeWorkload("other", "ns").
		Request(corev1.ResourceCPU, "2").
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "2").
					Obj()).
				Obj(),
			now,
		).
		Obj()

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateResourceFlavor(log, flavor)
	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("Failed to add ClusterQueue: %v", err)
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Failed to build snapshot: %v", err)
	}
	cq := snapshot.ClusterQueue("cq")
	if cq == nil {
		t.Fatal("ClusterQueue snapshot missing")
	}

	victimInfo := workload.NewInfo(log, victimWL)
	otherInfo := workload.NewInfo(log, otherWL)
	snapshot.AddWorkload(victimInfo)
	snapshot.AddWorkload(otherInfo)

	// CQ usage is 8 CPU (victim 6 + other 2). Incoming needs 9.
	// Freeing victim once leaves usage 2 → 8 free → 9 does not fit.
	// Double-subtracting victim would leave usage -4 and wrongly report Ok.
	incomingUsage := workload.Usage{
		Quota: workload.ResourceUsage{
			Assigned: resources.FlavorResourceQuantities{
				{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(9000),
			},
		},
	}
	preempted := preemption.PreemptedWorkloads{
		workload.Key(victimWL): {WorkloadInfo: victimInfo},
	}
	targets := []*preemption.Target{{WorkloadInfo: victimInfo}}

	got := fits(snapshot, cq, &incomingUsage, preempted, targets)
	if got != schdcache.FitsCheckNoQuota {
		t.Fatalf("fits() = %v, want %v (overlapping victim must be subtracted once)", got, schdcache.FitsCheckNoQuota)
	}
}
