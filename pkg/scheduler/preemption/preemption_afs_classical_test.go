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

package preemption

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	clocktesting "k8s.io/utils/clock/testing"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	queueafs "sigs.k8s.io/kueue/pkg/cache/queue/afs"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/scheduler/flavorassigner"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	afs "sigs.k8s.io/kueue/pkg/util/admissionfairsharing"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	utilslices "sigs.k8s.io/kueue/pkg/util/slices"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestAdmissionFairSharingClassicalPreemptionVictimStability(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	const runs = 500

	cases := map[string]struct {
		// preemptorQuota is the nominal quota of the preemptor ClusterQueue.
		// An empty donorQuota leaves the cohort without a donor.
		preemptorQuota   string
		donorQuota       string
		preemption       kueue.ClusterQueuePreemption
		incomingPriority int32
		wantVictim       string
	}{
		"reclaim without borrowing": {
			preemptorQuota: "3",
			preemption: kueue.ClusterQueuePreemption{
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
			},
			wantVictim: "default/c",
		},
		// The borrowing pass skips a (priority 5 >= incoming priority 4) as
		// ReclaimWithoutBorrowing. The per-ClusterQueue merge must not let that
		// skipped candidate hide b, which is the victim of the cached path.
		"borrowing pass with a higher-priority candidate": {
			preemptorQuota: "0",
			donorQuota:     "3",
			preemption: kueue.ClusterQueuePreemption{
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				BorrowWithinCohort: &kueue.BorrowWithinCohort{
					Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
				},
			},
			incomingPriority: 4,
			wantVictim:       "default/b",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			clusterQueues := []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("p").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, tc.preemptorQuota).Obj()).
					Preemption(tc.preemption).
					Obj(),
			}
			if tc.donorQuota != "" {
				clusterQueues = append(clusterQueues, utiltestingapi.MakeClusterQueue("donor").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, tc.donorQuota).Obj()).
					Obj())
			}
			clusterQueues = append(clusterQueues,
				utiltestingapi.MakeClusterQueue("q1").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
					Obj(),
				utiltestingapi.MakeClusterQueue("q2").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
			)

			localQueues := []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq1", "default").ClusterQueue("q1").Obj(),
				*utiltestingapi.MakeLocalQueue("lq2", "default").ClusterQueue("q1").Obj(),
			}
			admitted := []kueue.Workload{
				*utiltestingapi.MakeWorkload("a", "default").Queue("lq1").Priority(5).
					Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q1", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b", "default").Queue("lq2").Priority(0).
					Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q1", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("c", "default").Queue("default").Priority(3).
					Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q2", "default", now).Obj(),
			}
			for i := range admitted {
				admitted[i].UID = types.UID(admitted[i].Name)
			}

			for _, cacheEnabled := range []bool{true, false} {
				t.Run(fmt.Sprintf("ClassicalPreemptionCandidateOrderCache=%t", cacheEnabled), func(t *testing.T) {
					features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
						features.AdmissionFairSharing:                   true,
						features.ClassicalPreemptionCandidateOrderCache: cacheEnabled,
					})

					ctx, log := utiltesting.ContextWithLog(t)
					cl := utiltesting.NewClientBuilder().
						WithLists(&kueue.WorkloadList{Items: admitted}, &kueue.LocalQueueList{Items: localQueues}).
						Build()

					afsConfig := &config.AdmissionFairSharing{}
					cqCache := schdcache.New(cl, schdcache.WithAdmissionFairSharing(afsConfig))
					cqCache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("default").Obj())
					for _, cq := range clusterQueues {
						if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
							t.Fatalf("Couldn't add ClusterQueue to cache: %v", err)
						}
					}

					ledger := queueafs.NewAfsUsageLedger()
					ledger.SetForTest(utilqueue.LocalQueueReference("default/lq1"),
						corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10")}, now)
					ledger.SetForTest(utilqueue.LocalQueueReference("default/lq2"),
						corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}, now)

					snapshot, err := cqCache.Snapshot(ctx, schdcache.WithAfsUsageLedger(ledger))
					if err != nil {
						t.Fatalf("unexpected error while building snapshot: %v", err)
					}

					preemptor := New(cl, workload.Ordering{}, &utiltesting.EventRecorder{}, nil,
						afs.Enabled(afsConfig), clocktesting.NewFakeClock(now), nil,
						preemptexpectations.New(), nil, nil)

					incoming := utiltestingapi.MakeWorkload("p_incoming", "default").
						Priority(tc.incomingPriority).Request(corev1.ResourceCPU, "1").Obj()
					wlInfo := workload.NewInfo(log, incoming)
					wlInfo.ClusterQueue = "p"
					assignment := singlePodSetAssignment(flavorassigner.ResourceAssignment{
						corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
							Name: "default", Mode: flavorassigner.Preempt,
						},
					})

					distribution := make(map[string]int)
					for range runs {
						strategies := preemptor.GetPreemptionStrategyIterator(ctx, *wlInfo, snapshot, assignment)
						targets := preemptor.GetTargetsWithStrategy(ctx, strategies)
						got := utilslices.Map(targets, func(t **Target) string {
							return string(workload.Key((*t).WorkloadInfo.Obj))
						})
						slices.Sort(got)
						distribution[strings.Join(got, ",")]++
					}
					t.Logf("victim distribution over %d runs: %v", runs, distribution)

					if len(distribution) != 1 {
						t.Fatalf("the preemption victim depends on candidate iteration order: got %d different outcomes %v", len(distribution), distribution)
					}
					var victim string
					for v := range distribution {
						victim = v
					}
					// Both cache modes must pick the same, specifically expected
					// victim; asserting only parity would also pass if both paths
					// returned no victim or the same wrong victim.
					if victim != tc.wantVictim {
						t.Errorf("the classical preemption victim = %q, want %q; the candidate order cache must not change the victim", victim, tc.wantVictim)
					}
				})
			}
		})
	}
}

// TestAdmissionFairSharingClassicalReclaimMergesReclaimableHeads pins that a
// workload which stops being reclaimable does not hide the next workload of its
// ClusterQueue from the merge across ClusterQueues.
func TestAdmissionFairSharingClassicalReclaimMergesReclaimableHeads(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	const gpu = corev1.ResourceName("example.com/gpu")
	preemptorCQ := utiltestingapi.MakeClusterQueue("p").Cohort("all").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
			Resource(gpu, "1").Resource(corev1.ResourceCPU, "2").Obj()).
		Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
		Obj()
	cases := map[string]struct {
		clusterQueues []*kueue.ClusterQueue
		cohorts       []*kueue.Cohort
		localQueues   []kueue.LocalQueue
		admitted      []kueue.Workload
		wantTargets   []string
	}{
		// q1 is above its nominal quota for GPU and CPU, and q2 only for CPU.
		// In q1 the usage of lq1 puts its workloads before the one of lq2.
		// Removing gpu-low brings q1 back within its GPU quota, so gpu-high is not reclaimable anymore.
		// The next workload of q1 is then cpu-low, which goes before cpu-mid of q2.
		"the ClusterQueue of the victim is back within its quota": {
			clusterQueues: []*kueue.ClusterQueue{
				preemptorCQ,
				utiltestingapi.MakeClusterQueue("q1").Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "0").Obj()).
					AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
					Obj(),
				utiltestingapi.MakeClusterQueue("q2").Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
			},
			localQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq1", "default").ClusterQueue("q1").Obj(),
				*utiltestingapi.MakeLocalQueue("lq2", "default").ClusterQueue("q1").Obj(),
				*utiltestingapi.MakeLocalQueue("lq3", "default").ClusterQueue("q2").Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("gpu-low", "default").UID("gpu-low").Queue("lq1").Priority(0).
					Request(gpu, "1").SimpleReserveQuota("q1", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("gpu-high", "default").UID("gpu-high").Queue("lq1").Priority(5).
					Request(gpu, "1").SimpleReserveQuota("q1", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("cpu-low", "default").UID("cpu-low").Queue("lq2").Priority(1).
					Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q1", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("cpu-mid", "default").UID("cpu-mid").Queue("lq3").Priority(3).
					Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q2", "default", now).Obj(),
			},
			wantTargets: []string{"cpu-low", "gpu-low"},
		},
		// Removing gpu-low of q1 brings the parent Cohort of q1 and q2 back within its GPU quota.
		// So gpu-high of q2 is not reclaimable anymore, although no workload of q2 was removed.
		// The next workload of q2 is then cpu-low, which goes before cpu-mid of q3.
		"the parent Cohort of the victim is back within its quota": {
			clusterQueues: []*kueue.ClusterQueue{
				preemptorCQ,
				utiltestingapi.MakeClusterQueue("q1").Cohort("team").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("q2").Cohort("team").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).
					AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
					Obj(),
				utiltestingapi.MakeClusterQueue("q3").Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("team").Parent("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
			},
			localQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq1", "default").ClusterQueue("q2").Obj(),
				*utiltestingapi.MakeLocalQueue("lq2", "default").ClusterQueue("q2").Obj(),
				*utiltestingapi.MakeLocalQueue("lq3", "default").ClusterQueue("q1").Obj(),
				*utiltestingapi.MakeLocalQueue("lq4", "default").ClusterQueue("q3").Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("gpu-low", "default").UID("gpu-low").Queue("lq3").Priority(0).
					Request(gpu, "1").SimpleReserveQuota("q1", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("gpu-high", "default").UID("gpu-high").Queue("lq1").Priority(5).
					Request(gpu, "1").SimpleReserveQuota("q2", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("cpu-low", "default").UID("cpu-low").Queue("lq2").Priority(1).
					Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q2", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("cpu-mid", "default").UID("cpu-mid").Queue("lq4").Priority(3).
					Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q3", "default", now).Obj(),
			},
			wantTargets: []string{"cpu-low", "gpu-low"},
		},
		// Removing gpu-low of q1 brings the parent Cohort of q1 and q2 back within its GPU quota.
		// gpu-high is the only workload of q2, so nothing in q2 is reclaimable anymore.
		"no workload is left in the sibling ClusterQueue of the victim": {
			clusterQueues: []*kueue.ClusterQueue{
				preemptorCQ,
				utiltestingapi.MakeClusterQueue("q1").Cohort("team").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("q2").Cohort("team").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("q3").Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("q4").Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("team").Parent("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
			},
			localQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq1", "default").ClusterQueue("q1").Obj(),
				*utiltestingapi.MakeLocalQueue("lq2", "default").ClusterQueue("q2").Obj(),
				*utiltestingapi.MakeLocalQueue("lq3", "default").ClusterQueue("q3").Obj(),
				*utiltestingapi.MakeLocalQueue("lq4", "default").ClusterQueue("q4").Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("gpu-low", "default").UID("gpu-low").Queue("lq1").Priority(0).
					Request(gpu, "1").SimpleReserveQuota("q1", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("gpu-high", "default").UID("gpu-high").Queue("lq2").Priority(5).
					Request(gpu, "1").SimpleReserveQuota("q2", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("cpu-1", "default").UID("cpu-1").Queue("lq3").Priority(1).
					Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q3", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("cpu-2", "default").UID("cpu-2").Queue("lq4").Priority(2).
					Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q4", "default", now).Obj(),
			},
			wantTargets: []string{"cpu-1", "gpu-low"},
		},
	}

	for name, tc := range cases {
		for _, cacheEnabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/ClassicalPreemptionCandidateOrderCache=%t", name, cacheEnabled), func(t *testing.T) {
				features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
					features.AdmissionFairSharing:                   true,
					features.ClassicalPreemptionCandidateOrderCache: cacheEnabled,
				})
				ctx, log := utiltesting.ContextWithLog(t)
				cl := utiltesting.NewClientBuilder().
					WithLists(&kueue.WorkloadList{Items: tc.admitted}, &kueue.LocalQueueList{Items: tc.localQueues}).
					Build()
				afsConfig := &config.AdmissionFairSharing{}
				cqCache := schdcache.New(cl, schdcache.WithAdmissionFairSharing(afsConfig))
				cqCache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("default").Obj())
				for _, cohort := range tc.cohorts {
					if err := cqCache.AddOrUpdateCohort(cohort); err != nil {
						t.Fatalf("Couldn't add Cohort to cache: %v", err)
					}
				}
				for _, cq := range tc.clusterQueues {
					if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
						t.Fatalf("Couldn't add ClusterQueue to cache: %v", err)
					}
				}
				ledger := queueafs.NewAfsUsageLedger()
				ledger.SetForTest(utilqueue.LocalQueueReference("default/lq1"),
					corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10")}, now)
				ledger.SetForTest(utilqueue.LocalQueueReference("default/lq2"),
					corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}, now)
				snapshot, err := cqCache.Snapshot(ctx, schdcache.WithAfsUsageLedger(ledger))
				if err != nil {
					t.Fatalf("unexpected error while building snapshot: %v", err)
				}
				preemptor := New(cl, workload.Ordering{}, &utiltesting.EventRecorder{}, nil,
					afs.Enabled(afsConfig), clocktesting.NewFakeClock(now), nil,
					preemptexpectations.New(), nil, nil)

				wlInfo := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
					Request(gpu, "1").Request(corev1.ResourceCPU, "1").Obj())
				wlInfo.ClusterQueue = "p"
				assignment := singlePodSetAssignment(flavorassigner.ResourceAssignment{
					gpu:                &flavorassigner.FlavorAssignment{Name: "default", Mode: flavorassigner.Preempt},
					corev1.ResourceCPU: &flavorassigner.FlavorAssignment{Name: "default", Mode: flavorassigner.Preempt},
				})
				strategies := preemptor.GetPreemptionStrategyIterator(ctx, *wlInfo, snapshot, assignment)
				got := utilslices.Map(preemptor.GetTargetsWithStrategy(ctx, strategies), func(t **Target) string {
					return (*t).WorkloadInfo.Obj.Name
				})
				slices.Sort(got)
				if diff := cmp.Diff(tc.wantTargets, got); diff != "" {
					t.Errorf("Unexpected targets (-want,+got):\n%s", diff)
				}
			})
		}
	}
}
