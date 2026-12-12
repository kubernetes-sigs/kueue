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
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-base/featuregate"
	clocktesting "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"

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

// fsFallbackPreemptorCQ is the ClusterQueue of the incoming workload in the fallback fixtures.
const fsFallbackPreemptorCQ kueue.ClusterQueueReference = "p"

// fsFallbackWl describes an admitted workload of a fallback fixture.
type fsFallbackWl struct {
	name, cq, cpu string
	prio          int32
}

// fsFallbackTree returns the ClusterQueue tree the fallback cases share: p and s in org-a, x in org-b, all under root.
func fsFallbackTree(rootQuota, pQuota string, pDefaultWeight bool, withinClusterQueue kueue.PreemptionPolicy) ([]*kueue.ClusterQueue, []*kueue.Cohort) {
	p := utiltestingapi.MakeClusterQueue(string(fsFallbackPreemptorCQ)).
		Cohort("org-a").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, pQuota).Obj()).
		Preemption(kueue.ClusterQueuePreemption{
			WithinClusterQueue:  withinClusterQueue,
			ReclaimWithinCohort: kueue.PreemptionPolicyAny,
		})
	if !pDefaultWeight {
		p = p.FairWeight(resource.MustParse("5"))
	}
	clusterQueues := []*kueue.ClusterQueue{
		p.Obj(),
		utiltestingapi.MakeClusterQueue("s").
			Cohort("org-a").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
			Obj(),
		utiltestingapi.MakeClusterQueue("x").
			Cohort("org-b").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
			Obj(),
	}
	cohorts := []*kueue.Cohort{
		utiltestingapi.MakeCohort("root").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, rootQuota).Obj()).
			Obj(),
		utiltestingapi.MakeCohort("org-a").Parent("root").Obj(),
		utiltestingapi.MakeCohort("org-b").Parent("root").Obj(),
	}
	return clusterQueues, cohorts
}

// fsFallbackAdmitted builds the admitted workloads of a fallback fixture.
func fsFallbackAdmitted(now time.Time, wls []fsFallbackWl) []kueue.Workload {
	admitted := make([]kueue.Workload, 0, len(wls))
	for _, wl := range wls {
		admitted = append(admitted, *utiltestingapi.MakeWorkload(wl.name, "").
			Request(corev1.ResourceCPU, wl.cpu).
			Priority(wl.prio).
			SimpleReserveQuota(kueue.ClusterQueueReference(wl.cq), "default", now).
			Obj())
	}
	return admitted
}

// fsFallbackIncoming builds the incoming workload of a fallback fixture.
func fsFallbackIncoming(cpu string) *kueue.Workload {
	return utiltestingapi.MakeWorkload("p_high", "").Request(corev1.ResourceCPU, cpu).Priority(10).Obj()
}

// fsFallbackReproWls are the admitted workloads of the reproduced failure: two in p, one in s, two in x.
var fsFallbackReproWls = []fsFallbackWl{
	{name: "p_low", cq: "p", cpu: "4", prio: 1},
	{name: "p_mid", cq: "p", cpu: "4", prio: 2},
	{name: "s1", cq: "s", cpu: "3", prio: 0},
	{name: "x1", cq: "x", cpu: "4", prio: 0},
	{name: "x2", cq: "x", cpu: "9", prio: 1},
}

// fsRejectedPlanStrategies are the fair sharing strategies that reproduce the rejected plan.
var fsRejectedPlanStrategies = []config.PreemptionStrategy{config.LessThanInitialShare}

// fsDefaultsRejectedTree returns p and q in one flat cohort, where the default strategies pick a plan the final check rejects.
func fsDefaultsRejectedTree() ([]*kueue.ClusterQueue, []*kueue.Cohort) {
	makeCQ := func(name string) *kueue.ClusterQueue {
		return utiltestingapi.MakeClusterQueue(name).
			Cohort("all").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "50").Obj()).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
			}).
			Obj()
	}
	return []*kueue.ClusterQueue{makeCQ(string(fsFallbackPreemptorCQ)), makeCQ("q")},
		[]*kueue.Cohort{utiltestingapi.MakeCohort("all").Obj()}
}

// fsDefaultsRejectedWls are the admitted workloads of the default-strategies fixture: two in p and one borrowing in q.
var fsDefaultsRejectedWls = []fsFallbackWl{
	{name: "p1", cq: "p", cpu: "20", prio: 0},
	{name: "p2", cq: "p", cpu: "20", prio: 0},
	{name: "t", cq: "q", cpu: "60", prio: 0},
}

// teamCQs and teamCohorts build the tree from #10131: a root Cohort with
// three team Cohorts, each with a guaranteed and a borrowing ClusterQueue.
func teamCQs() []*kueue.ClusterQueue {
	var cqs []*kueue.ClusterQueue
	for team, quota := range map[string]string{"team-a": "2", "team-b": "2", "team-c": "8"} {
		cqs = append(cqs,
			utiltestingapi.MakeClusterQueue(team+"-guaranteed").
				Cohort(kueue.CohortReference(team)).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, quota, "0").Obj()).
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyNever,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				Obj(),
			utiltestingapi.MakeClusterQueue(team+"-borrowing").
				Cohort(kueue.CohortReference(team)).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "0").Obj()).
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				Obj(),
		)
	}
	return cqs
}

func teamCohorts() []*kueue.Cohort {
	return []*kueue.Cohort{
		utiltestingapi.MakeCohort("team-a").Parent("root").Obj(),
		utiltestingapi.MakeCohort("team-b").Parent("root").Obj(),
		utiltestingapi.MakeCohort("team-c").Parent("root").Obj(),
	}
}

func TestFairPreemptions(t *testing.T) {
	now := time.Now()
	flavors := []*kueue.ResourceFlavor{
		utiltestingapi.MakeResourceFlavor("default").Obj(),
	}
	baseCQs := []*kueue.ClusterQueue{
		utiltestingapi.MakeClusterQueue("a").
			Cohort("all").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "3").Obj()).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				BorrowWithinCohort: &kueue.BorrowWithinCohort{
					Policy:               kueue.BorrowWithinCohortPolicyLowerPriority,
					MaxPriorityThreshold: new(int32(-3)),
				},
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("b").
			Cohort("all").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "3").Obj()).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				BorrowWithinCohort: &kueue.BorrowWithinCohort{
					Policy:               kueue.BorrowWithinCohortPolicyLowerPriority,
					MaxPriorityThreshold: new(int32(-3)),
				},
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("c").
			Cohort("all").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "3").Obj()).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				BorrowWithinCohort: &kueue.BorrowWithinCohort{
					Policy:               kueue.BorrowWithinCohortPolicyLowerPriority,
					MaxPriorityThreshold: new(int32(-3)),
				},
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("preemptible").
			Cohort("all").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "0").Obj()).
			Obj(),
	}
	unitWl := *utiltestingapi.MakeWorkload("unit", "").Request(corev1.ResourceCPU, "1")
	// Fixtures for the within-ClusterQueue fallback, which runs only after a fitting plan is rejected.
	fallbackCQs, fallbackCohorts := fsFallbackTree("24", "0", false, kueue.PreemptionPolicyLowerPriority)
	largerVictimCQs, largerVictimCohorts := fsFallbackTree("20", "0", false, kueue.PreemptionPolicyLowerPriority)
	borrowingCQs, borrowingCohorts := fsFallbackTree("118", "0", false, kueue.PreemptionPolicyLowerPriority)
	boundCQs, boundCohorts := fsFallbackTree("15", "0", false, kueue.PreemptionPolicyLowerPriority)
	neverCQs, neverCohorts := fsFallbackTree("24", "0", false, kueue.PreemptionPolicyNever)
	defaultsRejectedCQs, defaultsRejectedCohorts := fsDefaultsRejectedTree()
	cases := map[string]struct {
		clusterQueues    []*kueue.ClusterQueue
		cohorts          []*kueue.Cohort
		flavors          []*kueue.ResourceFlavor
		assignmentFlavor kueue.ResourceFlavorReference
		assignment       flavorassigner.Assignment
		strategies       []config.PreemptionStrategy
		admitted         []kueue.Workload
		incoming         *kueue.Workload
		targetCQ         kueue.ClusterQueueReference
		wantPreempted    sets.Set[string]
		featureGates     map[featuregate.Feature]bool
		// admissionFairSharing enables AdmissionFairSharing, with the usage of
		// each LocalQueue in localQueueUsage, keyed by "namespace/name".
		admissionFairSharing *config.AdmissionFairSharing
		localQueues          []kueue.LocalQueue
		localQueueUsage      map[string]corev1.ResourceList
		// runs repeats the preemption, for results that could depend on map
		// iteration order.
		runs int
	}{
		"reclaim nominal from user using the most": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b4").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b5").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("c1").SimpleReserveQuota("c", "default", now).Obj(),
			},
			incoming:      unitWl.Clone().Name("c_incoming").Obj(),
			targetCQ:      "c",
			wantPreempted: sets.New(targetKeyReason("/b1", kueue.InCohortReclamationReason)),
		},
		"can reclaim from queue using less, if taking the latest workload from user using the most isn't enough": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").Request(corev1.ResourceCPU, "3").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("a2", "").Request(corev1.ResourceCPU, "1").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "2").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b2", "").Request(corev1.ResourceCPU, "3").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("c_incoming", "").Request(corev1.ResourceCPU, "3").SimpleReserveQuota("a", "default", now).Obj(),
			targetCQ:      "c",
			wantPreempted: sets.New(targetKeyReason("/a1", kueue.InCohortReclamationReason)), // attempts to preempt b1, but it's not enough.
		},
		"reclaim borrowable quota from user using the most": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b4").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b5").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("c1").SimpleReserveQuota("c", "default", now).Obj(),
			},
			incoming:      unitWl.Clone().Name("a_incoming").Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New(targetKeyReason("/b1", kueue.InCohortFairSharingReason)),
		},
		"preempt one from each CQ borrowing": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").Request(corev1.ResourceCPU, "0.5").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("a2", "").Request(corev1.ResourceCPU, "0.5").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("a3", "").Request(corev1.ResourceCPU, "3").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "0.5").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b2", "").Request(corev1.ResourceCPU, "0.5").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b3", "").Request(corev1.ResourceCPU, "3").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("c_incoming", "").Request(corev1.ResourceCPU, "2").Obj(),
			targetCQ: "c",
			wantPreempted: sets.New(
				targetKeyReason("/a1", kueue.InCohortReclamationReason),
				targetKeyReason("/b1", kueue.InCohortReclamationReason),
			),
		},
		"can't preempt when everyone under nominal": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("c1").SimpleReserveQuota("c", "default", now).Obj(),
				*unitWl.Clone().Name("c2").SimpleReserveQuota("c", "default", now).Obj(),
				*unitWl.Clone().Name("c3").SimpleReserveQuota("c", "default", now).Obj(),
			},
			incoming: unitWl.Clone().Name("c_incoming").Obj(),
			targetCQ: "c",
		},
		"can't preempt when it would switch the imbalance": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b4").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b5").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "2").Obj(),
			targetCQ: "a",
		},
		"can preempt lower priority workloads from same CQ": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1_low").Priority(-1).SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2_low").Priority(-1).SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a4").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b4").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b5").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "2").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/a1_low", kueue.InClusterQueueReason),
				targetKeyReason("/a2_low", kueue.InClusterQueueReason),
			),
		},
		"can preempt a combination of same CQ and highest user": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a_low").Priority(-1).SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b4").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b5").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b6").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "2").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/a_low", kueue.InClusterQueueReason),
				targetKeyReason("/b1", kueue.InCohortFairSharingReason),
			),
		},
		"preempt huge workload if there is no other option, as long as the target CQ gets a lower share": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "9").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "2").Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New(targetKeyReason("/b1", kueue.InCohortReclamationReason)),
		},
		"can't preempt huge workload if the incoming is also huge": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").Request(corev1.ResourceCPU, "2").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "7").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "5").Obj(),
			targetCQ: "a",
		},
		"can't preempt 2 smaller workloads if the incoming is huge": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "2").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b2", "").Request(corev1.ResourceCPU, "2").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b3", "").Request(corev1.ResourceCPU, "3").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "6").Obj(),
			targetCQ: "a",
		},
		"preempt from target and others even if over nominal": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1_low", "").Priority(-1).Request(corev1.ResourceCPU, "2").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("a2_low", "").Priority(-1).Request(corev1.ResourceCPU, "1").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "3").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b2", "").Request(corev1.ResourceCPU, "3").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "4").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/a1_low", kueue.InClusterQueueReason),
				targetKeyReason("/b1", kueue.InCohortFairSharingReason),
			),
		},
		"prefer to preempt workloads that don't make the target CQ have the biggest share": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "2").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b2", "").Request(corev1.ResourceCPU, "1").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b3", "").Request(corev1.ResourceCPU, "2").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("c1", "").Request(corev1.ResourceCPU, "1").SimpleReserveQuota("c", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "3.5").Obj(),
			targetCQ: "a",
			// It would have been possible to preempt "/b1" under rule S2-b, but S2-a was possible first.
			wantPreempted: sets.New(targetKeyReason("/b2", kueue.InCohortFairSharingReason)),
		},
		"preempt from different cluster queues if the end result has a smaller max share": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "2").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b2", "").Request(corev1.ResourceCPU, "2.5").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("c1", "").Request(corev1.ResourceCPU, "2").SimpleReserveQuota("c", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("c2", "").Request(corev1.ResourceCPU, "2.5").SimpleReserveQuota("c", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "3.5").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/b1", kueue.InCohortFairSharingReason),
				targetKeyReason("/c1", kueue.InCohortFairSharingReason),
			),
		},
		"scenario above does not flap": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").Request(corev1.ResourceCPU, "3.5").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b2", "").Request(corev1.ResourceCPU, "2.5").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("c2", "").Request(corev1.ResourceCPU, "2.5").SimpleReserveQuota("c", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("b_incoming", "").Request(corev1.ResourceCPU, "2").Obj(),
			targetCQ: "b",
		},
		"cannot preempt if it would make the candidate CQ go under nominal after preempting one element": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "3").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b2", "").Request(corev1.ResourceCPU, "3").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("c1", "").Request(corev1.ResourceCPU, "3").SimpleReserveQuota("c", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "4").Obj(),
			targetCQ: "a",
		},
		// preemption.borrowWithinCohort does not affect how
		// we handle Fair Sharing preemptions. Lower priority
		// workloads are not preempted unless
		// DominantResourceShare value indicates that they
		// should be preempted.
		"workloads under priority threshold not capriciously preempted": {
			clusterQueues: baseCQs,
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("preemptible1").Priority(-3).SimpleReserveQuota("preemptible", "default", now).Obj(),
				*unitWl.Clone().Name("preemptible2").Priority(-3).SimpleReserveQuota("preemptible", "default", now).Obj(),
				*unitWl.Clone().Name("preemptible3").Priority(-3).SimpleReserveQuota("preemptible", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "2").Obj(),
			targetCQ:      "a",
			wantPreempted: nil,
		},
		"preempt lower priority first, even if big": {
			clusterQueues: baseCQs,
			strategies:    []config.PreemptionStrategy{config.LessThanInitialShare},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").Request(corev1.ResourceCPU, "3").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b_low", "").Priority(0).Request(corev1.ResourceCPU, "5").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b_high", "").Priority(1).Request(corev1.ResourceCPU, "1").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "1").Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New(targetKeyReason("/b_low", kueue.InCohortFairSharingReason)),
		},
		"preempt workload that doesn't transfer the imbalance, even if high priority": {
			clusterQueues: baseCQs,
			strategies:    []config.PreemptionStrategy{config.LessThanOrEqualToFinalShare},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").Request(corev1.ResourceCPU, "3").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b_low", "").Priority(0).Request(corev1.ResourceCPU, "5").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b_high", "").Priority(1).Request(corev1.ResourceCPU, "1").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "1").Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New(targetKeyReason("/b_high", kueue.InCohortFairSharingReason)),
		},
		"CQ with higher weight can preempt more": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					FairWeight(resource.MustParse("2")).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("c").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b4").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b5").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b6").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "2").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/b1", kueue.InCohortFairSharingReason),
				targetKeyReason("/b2", kueue.InCohortFairSharingReason),
			),
		},
		"can preempt anything borrowing from CQ with 0 weight": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					FairWeight(resource.MustParse("0")).
					Obj(),
				utiltestingapi.MakeClusterQueue("c").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b4").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b5").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b6").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "3").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/b1", kueue.InCohortFairSharingReason),
				targetKeyReason("/b2", kueue.InCohortFairSharingReason),
				targetKeyReason("/b3", kueue.InCohortFairSharingReason),
			),
		},
		"can't preempt nominal from CQ with 0 weight": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					FairWeight(resource.MustParse("0")).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: unitWl.Clone().Name("a_incoming").Obj(),
			targetCQ: "a",
		},
		"can't preempt nominal from Cohort with 0 weight": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("left-cq").
					Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("right-cq").
					Cohort("right-cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					FairWeight(resource.MustParse("0")).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("right-cohort").
					FairWeight(resource.MustParse("0")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Parent("root").Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("right-1").SimpleReserveQuota("right-cq", "default", now).Obj(),
			},
			incoming:      unitWl.Clone().Name("left-1").Obj(),
			wantPreempted: sets.New[string](),
			targetCQ:      "left-cq",
		},
		// The tree from #10131: three team Cohorts under one root, each with a
		// guaranteed ClusterQueue that doesn't borrow and a borrowing ClusterQueue
		// with no quota. team-a and team-b each borrow 2 from the root, and team-c
		// stays within its quota. Preempting one of the borrowing workloads of
		// team-a or team-b is enough for the incoming workload, and team-b's has the
		// lower priority.
		"hierarchical: reclaim from the lower priority workload of equally unfair Cohorts": {
			clusterQueues: teamCQs(),
			cohorts:       teamCohorts(),
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a-high", "").Request(corev1.ResourceCPU, "4").Priority(2).SimpleReserveQuota("team-a-borrowing", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b-normal", "").Request(corev1.ResourceCPU, "4").Priority(1).SimpleReserveQuota("team-b-borrowing", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("c-low", "").Request(corev1.ResourceCPU, "4").Priority(0).SimpleReserveQuota("team-c-borrowing", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("c-incoming", "").Request(corev1.ResourceCPU, "4").Obj(),
			targetCQ:      "team-c-guaranteed",
			wantPreempted: sets.New(targetKeyReason("/b-normal", kueue.InCohortReclamationReason)),
			runs:          100,
		},
		// The next scheduling cycle after a-high was chosen, while its eviction is
		// in progress: choosing b-normal now would preempt one workload more than
		// needed.
		"hierarchical: reclaim from the workload already being evicted in equally unfair Cohorts": {
			clusterQueues: teamCQs(),
			cohorts:       teamCohorts(),
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a-high", "").Request(corev1.ResourceCPU, "4").Priority(2).SimpleReserveQuota("team-a-borrowing", "default", now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadEvictedByPreemption,
						LastTransitionTime: metav1.NewTime(now),
					}).Obj(),
				*utiltestingapi.MakeWorkload("b-normal", "").Request(corev1.ResourceCPU, "4").Priority(1).SimpleReserveQuota("team-b-borrowing", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("c-low", "").Request(corev1.ResourceCPU, "4").Priority(0).SimpleReserveQuota("team-c-borrowing", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("c-incoming", "").Request(corev1.ResourceCPU, "4").Obj(),
			targetCQ:      "team-c-guaranteed",
			wantPreempted: sets.New(targetKeyReason("/a-high", kueue.InCohortReclamationReason)),
			runs:          100,
		},
		"can preempt within cluster queue when no cohort": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
			},
			incoming: unitWl.Clone().Name("a_incoming").Priority(1000).Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/a1", kueue.InClusterQueueReason),
			),
		},
		// Each Cohort provides 5 capacity, while each CQ
		// provides 1 capacity.
		//
		// Here is a representation of the tree the 3 tuple
		// is: (Usage,Quota,SubtreeQuota)
		//
		//                ROOT(20,5,20)
		//             /       |         \
		//       LEFT(5,5,7)  c(5,1,1)   RIGHT(10,5,7)
		//       /       \               /      \
		//     a(0,1,1)    b(5,1,1)   d(5,1,1)    e(5,1,1)
		//
		// We show how ClusterQueue a is able to preempt
		// workloads in all of these ClusterQueues.  We set
		// FairWeight of a, and LEFT, to 2.0, to make this
		// possible.  We set FairWeight of e to 0.99, to make
		// preemptions deterministic
		"hierarchical preemption": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("LEFT").
					FairWeight(resource.MustParse("2")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("LEFT").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("c").
					Cohort("ROOT").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("d").
					Cohort("RIGHT").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("e").
					Cohort("RIGHT").
					// for determinism, we slightly prefer preemptions from e
					// compared to d.
					FairWeight(resource.MustParse("0.99")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("ROOT").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "5").Obj()).
					Obj(),
				utiltestingapi.MakeCohort("LEFT").
					FairWeight(resource.MustParse("2")).
					Parent("ROOT").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "5").Obj()).
					Obj(),
				utiltestingapi.MakeCohort("RIGHT").
					Parent("ROOT").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "5").Obj()).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("b1").Priority(1).SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").Priority(2).SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").Priority(3).SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b4").Priority(4).SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b5").Priority(5).SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("c1").Priority(1).SimpleReserveQuota("c", "default", now).Obj(),
				*unitWl.Clone().Name("c2").Priority(2).SimpleReserveQuota("c", "default", now).Obj(),
				*unitWl.Clone().Name("c3").Priority(3).SimpleReserveQuota("c", "default", now).Obj(),
				*unitWl.Clone().Name("c4").Priority(4).SimpleReserveQuota("c", "default", now).Obj(),
				*unitWl.Clone().Name("c5").Priority(5).SimpleReserveQuota("c", "default", now).Obj(),
				*unitWl.Clone().Name("d1").Priority(1).SimpleReserveQuota("d", "default", now).Obj(),
				*unitWl.Clone().Name("d2").Priority(2).SimpleReserveQuota("d", "default", now).Obj(),
				*unitWl.Clone().Name("d3").Priority(3).SimpleReserveQuota("d", "default", now).Obj(),
				*unitWl.Clone().Name("d4").Priority(4).SimpleReserveQuota("d", "default", now).Obj(),
				*unitWl.Clone().Name("d5").Priority(5).SimpleReserveQuota("d", "default", now).Obj(),
				*unitWl.Clone().Name("e1").Priority(1).SimpleReserveQuota("e", "default", now).Obj(),
				*unitWl.Clone().Name("e2").Priority(2).SimpleReserveQuota("e", "default", now).Obj(),
				*unitWl.Clone().Name("e3").Priority(3).SimpleReserveQuota("e", "default", now).Obj(),
				*unitWl.Clone().Name("e4").Priority(4).SimpleReserveQuota("e", "default", now).Obj(),
				*unitWl.Clone().Name("e5").Priority(5).SimpleReserveQuota("e", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("unit", "").Request(corev1.ResourceCPU, "5").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/b1", kueue.InCohortFairSharingReason),
				targetKeyReason("/b2", kueue.InCohortFairSharingReason),
				targetKeyReason("/c1", kueue.InCohortFairSharingReason),
				targetKeyReason("/c2", kueue.InCohortFairSharingReason),
				targetKeyReason("/e1", kueue.InCohortFairSharingReason)),
		},
		// though ClusterQueue b is borrowing, its Cohort is not,
		// and therefore it cannot be preempted.
		//             ROOT
		//           /      \
		//       a(3,5,5)   RIGHT(1,1,1)
		//                        \
		//                         b(1,0,0)
		//
		// incoming workload to a, of size 5, must
		// preempt its own workloads, despite its fair weight
		// being high, and RIGHT/b having a low weight.
		"borrowing cq in non-borrowing cohort is protected": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("ROOT").
					FairWeight(resource.MustParse("10")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "5").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("RIGHT").
					FairWeight(resource.MustParse("0.1")).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("ROOT").Obj(),
				utiltestingapi.MakeCohort("RIGHT").Parent("ROOT").
					FairWeight(resource.MustParse("0.1")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").Priority(-1).SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").Priority(-1).SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").Priority(-1).SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").Priority(-1).SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("unit", "").Request(corev1.ResourceCPU, "5").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/a1", kueue.InClusterQueueReason),
				targetKeyReason("/a2", kueue.InClusterQueueReason),
				targetKeyReason("/a3", kueue.InClusterQueueReason),
			),
		},
		// Preempting the small workload would bring
		// RIGHT to a DRS of 0, and we can't even consider the
		// higher priority workload. incoming workload to a,
		// of size 4, must preempt its own workloads
		//             ROOT
		//           /      \
		//       a(3,5,5)   RIGHT(4,3,3)
		//                        \
		//                         b(4,0,0)
		//
		"forced to preempt within clusterqueue because borrowing workload too important": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("ROOT").
					FairWeight(resource.MustParse("10")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "5").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("RIGHT").
					FairWeight(resource.MustParse("0.1")).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("ROOT").Obj(),
				utiltestingapi.MakeCohort("RIGHT").Parent("ROOT").
					FairWeight(resource.MustParse("0.1")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "3").Obj()).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").Priority(-1).SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").Priority(-1).SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").Priority(-1).SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b1", "").Priority(100).Request(corev1.ResourceCPU, "4").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("unit", "").Request(corev1.ResourceCPU, "4").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/a1", kueue.InClusterQueueReason),
				targetKeyReason("/a2", kueue.InClusterQueueReason),
				targetKeyReason("/a3", kueue.InClusterQueueReason),
			),
		},
		//                      ROOT
		//                    /   |   \
		//                   A    B    C
		//                   |    |    |
		//                   AA   BB   CC
		//                   |    |    |
		//                  AAA  BBB  CCC
		//                   |    |    |
		//                   a    b   CCCC
		// cq-a wants capacity, cq-b uses capacity, and
		// Cohort-CCCC provides capacity
		//
		// Organization A is more important than organization
		// B, indicated by relative FairSharing value, so the
		// preemption is possible.
		"deep preemption": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("AAA").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("BBB").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("ROOT").Obj(),
				utiltestingapi.MakeCohort("A").Parent("ROOT").
					// we are comparing
					// almostLCAs=(A,B). In order
					// for the preemption to
					// occur, we indicate that A
					// is more important than B.
					FairWeight(resource.MustParse("1.01")).
					Obj(),
				utiltestingapi.MakeCohort("AA").Parent("A").
					Obj(),
				utiltestingapi.MakeCohort("AAA").Parent("AA").
					Obj(),
				utiltestingapi.MakeCohort("B").Parent("ROOT").
					FairWeight(resource.MustParse("0.99")).
					Obj(),
				utiltestingapi.MakeCohort("BB").Parent("B").
					Obj(),
				utiltestingapi.MakeCohort("BBB").Parent("BB").
					Obj(),
				utiltestingapi.MakeCohort("C").Parent("ROOT").
					Obj(),
				utiltestingapi.MakeCohort("CC").Parent("C").
					Obj(),
				utiltestingapi.MakeCohort("CCC").Parent("CC").
					Obj(),
				utiltestingapi.MakeCohort("CCCC").Parent("CCC").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			admitted: []kueue.Workload{
				unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Workload,
			},
			incoming: unitWl.Clone().Name("a1").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/b1", kueue.InCohortFairSharingReason),
			),
		},
		"cq with zero weight can reclaim nominal quota": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("ROOT").
					FairWeight(resource.MustParse("0.0")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("ROOT").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					FairWeight(resource.MustParse("1.0")).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: unitWl.Clone().Name("a1").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/b1", kueue.InCohortReclamationReason),
			),
		},
		"cohort with zero weight can reclaim nominal quota": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("A").
					FairWeight(resource.MustParse("0.0")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("ROOT").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					FairWeight(resource.MustParse("1.0")).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("A").
					Parent("ROOT").
					FairWeight(resource.MustParse("0.0")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: unitWl.Clone().Name("a1").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/b1", kueue.InCohortReclamationReason),
			),
		},
		// q1 uses AdmissionFairSharing, so its victim is the Workload from the
		// LocalQueue with the highest usage (a), even though b has a lower
		// priority. c in q2 has a priority between theirs, which must not
		// change the order within q1.
		"AdmissionFairSharing picks the victim in a ClusterQueue by LocalQueue usage, whatever the other ClusterQueues hold": {
			admissionFairSharing: &config.AdmissionFairSharing{},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("p").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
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
			},
			localQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq1", "default").ClusterQueue("q1").Obj(),
				*utiltestingapi.MakeLocalQueue("lq2", "default").ClusterQueue("q1").Obj(),
			},
			localQueueUsage: map[string]corev1.ResourceList{
				"default/lq1": {corev1.ResourceCPU: resource.MustParse("10")},
				"default/lq2": {corev1.ResourceCPU: resource.MustParse("1")},
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a", "default").Queue("lq1").Priority(5).Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q1", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b", "default").Queue("lq2").Priority(0).Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q1", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("c", "default").Priority(3).Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q2", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p_incoming", "default").Request(corev1.ResourceCPU, "1").Obj(),
			targetCQ:      "p",
			wantPreempted: sets.New(targetKeyReason("default/a", kueue.InCohortReclamationReason)),
			runs:          300,
		},
		// Same as above with the gate off: LocalQueue usage is ignored, so b,
		// with the lowest priority, is the victim in q1.
		"without AdmissionFairSharing, the victim in a ClusterQueue is picked by priority": {
			featureGates:         map[featuregate.Feature]bool{features.AdmissionFairSharing: false},
			admissionFairSharing: &config.AdmissionFairSharing{},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("p").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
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
			},
			localQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq1", "default").ClusterQueue("q1").Obj(),
				*utiltestingapi.MakeLocalQueue("lq2", "default").ClusterQueue("q1").Obj(),
			},
			localQueueUsage: map[string]corev1.ResourceList{
				"default/lq1": {corev1.ResourceCPU: resource.MustParse("10")},
				"default/lq2": {corev1.ResourceCPU: resource.MustParse("1")},
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a", "default").Queue("lq1").Priority(5).Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q1", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b", "default").Queue("lq2").Priority(0).Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q1", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("c", "default").Priority(3).Request(corev1.ResourceCPU, "1").SimpleReserveQuota("q2", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p_incoming", "default").Request(corev1.ResourceCPU, "1").Obj(),
			targetCQ:      "p",
			wantPreempted: sets.New(targetKeyReason("default/b", kueue.InCohortReclamationReason)),
		},
		// CQ "a" lost flavor "y" from its quota while a1 kept running on it, so
		// all of a1's usage is borrowed from "b". "b" needs its nominal quota back.
		"reclaim nominal quota from a ClusterQueue whose usage is on a flavor removed from its quota": {
			flavors: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("x").Obj(),
				utiltestingapi.MakeResourceFlavor("y").Obj(),
			},
			assignmentFlavor: "y",
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("x").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("y").
						Resource(corev1.ResourceCPU, "10").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").Request(corev1.ResourceCPU, "10").SimpleReserveQuota("a", "y", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("b_incoming", "").Request(corev1.ResourceCPU, "8").Obj(),
			targetCQ:      "b",
			wantPreempted: sets.New(targetKeyReason("/a1", kueue.InCohortReclamationReason)),
		},
		// CQ "a": 3 CPU nominal on premium, 0 on cheap.
		// CQ "b": 0 CPU nominal on premium, 6 on cheap.
		//
		// Admitted state:
		//   a: 2 premium (within nominal) + 5 cheap (borrowed) → high DRS
		//   b: 1 premium (borrowed from a's lendable) → low DRS
		//
		// Incoming: a wants 1 premium CPU (within nominal: 2+1=3 <= 3).
		// Without nominal-first: DRS(a) > DRS(b) → preemption blocked.
		// With nominal-first: a is within nominal for premium → preemption allowed.
		"nominal first: workload fitting within nominal can preempt despite high aggregate DRS": {
			flavors: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("premium").Obj(),
				utiltestingapi.MakeResourceFlavor("cheap").Obj(),
			},
			assignmentFlavor: "premium",
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("all").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("premium").Resource(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakeFlavorQuotas("cheap").Resource(corev1.ResourceCPU, "0").Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					FlavorFungibility(kueue.FlavorFungibility{
						WhenCanBorrow:  kueue.MayStopSearch,
						WhenCanPreempt: kueue.MayStopSearch,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("all").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("premium").Resource(corev1.ResourceCPU, "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("cheap").Resource(corev1.ResourceCPU, "6").Obj(),
					).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a_prem1").SimpleReserveQuota("a", "premium", now).Obj(),
				*unitWl.Clone().Name("a_prem2").SimpleReserveQuota("a", "premium", now).Obj(),
				*unitWl.Clone().Name("a_cheap1").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("a_cheap2").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("a_cheap3").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("a_cheap4").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("a_cheap5").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("b_prem1").SimpleReserveQuota("b", "premium", now).Obj(),
			},
			incoming:      unitWl.Clone().Name("a_incoming").Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New(targetKeyReason("/b_prem1", kueue.InCohortReclamationReason)),
		},
		// The preemptor has a fair weight of 0 and borrows, so its share is
		// +Inf. The target borrows on a non-zero weight, so its share is
		// finite. CompareDRS ranks the preemptor above the target no matter
		// which of the target's workloads is removed, so neither strategy can
		// pass and no target is returned.
		"zero weight borrowing preemptor cannot preempt from a borrowing CQ with a non-zero weight": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("all").
					FairWeight(resource.MustParse("0")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("all").
					FairWeight(resource.MustParse("1")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming:      unitWl.Clone().Name("a_incoming").Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New[string](),
		},
		// Both the preemptor and the target have a fair weight of 0 and
		// borrow, so both shares are +Inf. CompareDRS falls back to the
		// unweighted ratios in that case, and a candidate can win, so the
		// tournament must still run.
		"zero weight borrowing preemptor can preempt from a borrowing CQ which also has zero weight": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").Obj()).Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("all").
					FairWeight(resource.MustParse("0")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("all").
					FairWeight(resource.MustParse("0")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "2").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/b1", kueue.InCohortFairSharingReason),
			),
		},
		// Same shape as the case above, with non-zero fair weights on both
		// sides. Neither share is +Inf, so the early exit must not trigger
		// and the outcome is the same.
		"non-zero weight borrowing preemptor preempts from a borrowing CQ": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").Obj()).Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("all").
					FairWeight(resource.MustParse("1")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("all").
					FairWeight(resource.MustParse("1")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "2").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/b1", kueue.InCohortFairSharingReason),
			),
		},
		// Hierarchy:
		//
		//	ROOT ── A (weight 0, 1 CPU) ── p (weight 1, 2 CPU, preemptor)
		//	     │                      └─ y (weight 1, 2 CPU)
		//	     └─ x (weight 1, 1 CPU)
		//
		// The preemptor's almostLCA is p for target y, and A for target x.
		// A borrows on a zero weight, so its share is +Inf and no candidate
		// in x can pass the first strategy. The candidates from x must still
		// be kept for the second strategy: the first strategy visits A's
		// subtree first, and once y1 is preempted A stops borrowing, which
		// brings A's share down to 0 and lets a candidate from x win.
		"candidates skipped by the first strategy are still available to the second strategy": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("A").
					Parent("ROOT").
					FairWeight(resource.MustParse("0")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("p").
					Cohort("A").
					FairWeight(resource.MustParse("1")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "2").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("y").
					Cohort("A").
					FairWeight(resource.MustParse("1")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "2").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("x").
					Cohort("ROOT").
					FairWeight(resource.MustParse("1")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("p1", "").Request(corev1.ResourceCPU, "2").SimpleReserveQuota("p", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("y1", "").Request(corev1.ResourceCPU, "2").SimpleReserveQuota("y", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("y2", "").Request(corev1.ResourceCPU, "2").SimpleReserveQuota("y", "default", now).Obj(),
				*unitWl.Clone().Name("x1").SimpleReserveQuota("x", "default", now).Obj(),
				*unitWl.Clone().Name("x2").SimpleReserveQuota("x", "default", now).Obj(),
			},
			incoming: unitWl.Clone().Name("p_incoming").Obj(),
			targetCQ: "p",
			wantPreempted: sets.New(
				targetKeyReason("/y1", kueue.InCohortFairSharingReason),
				targetKeyReason("/x1", kueue.InCohortFairSharingReason),
			),
		},
		// The case when workloads from preemptor's CQ have lower priority, so all the other
		// workloads are processed first, but none are considered fair by DRS.
		// Later, once the preemptor's workloads are preempted, now workloads from
		// other CQs are considered fair to be preempted by DRS.
		"can admit after preempting workloads from the preemptor's CQ with lower processing priority": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("left-a").
					Cohort("left").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyAny,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("right-b").
					Cohort("right").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyAny,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("right-c").
					Cohort("right").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyAny,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "15").Obj()).
					Obj(),
				utiltestingapi.MakeCohort("left").
					Parent("root").
					FairWeight(resource.MustParse("20")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
				utiltestingapi.MakeCohort("right").
					Parent("root").
					FairWeight(resource.MustParse("10")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
			},
			strategies: []config.PreemptionStrategy{config.LessThanOrEqualToFinalShare},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").Request(corev1.ResourceCPU, "1").SimpleReserveQuota("left-a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("a2", "").Request(corev1.ResourceCPU, "1").SimpleReserveQuota("left-a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("a3", "").Request(corev1.ResourceCPU, "1").SimpleReserveQuota("left-a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "1").SimpleReserveQuota("right-b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b2", "").Request(corev1.ResourceCPU, "1").SimpleReserveQuota("right-b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b3", "").Request(corev1.ResourceCPU, "1").SimpleReserveQuota("right-b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b4", "").Request(corev1.ResourceCPU, "1").SimpleReserveQuota("right-b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b5", "").Request(corev1.ResourceCPU, "1").SimpleReserveQuota("right-b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b6", "").Request(corev1.ResourceCPU, "1").SimpleReserveQuota("right-b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("c1", "").Request(corev1.ResourceCPU, "1").SimpleReserveQuota("right-c", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").Request(corev1.ResourceCPU, "10").Obj(),
			targetCQ: "left-a",
			// Detailed scenario:
			// * Workloads from CQs "right-b" and "right-c" are processed first because of fairWeights.
			// * Initially workloads from "right" cohort doesn't satisfy the strategy because
			//   DRS of preemptor's is large (because of fairWright).
			// * The fair preemption algorithm removes workloads from preemptor's CQ "left-a" without
			//   considering the strategy (because they are from the same CQ), so preemptor's DRS decreases.
			//   (preempted: a1, a2, a3)
			// * Now, workloads from CQs "right-b" and "right-c" satisfy the fairness condition by the strategy.
			// * Workloads from the "right-b" CQ are preempted because they had larger DRS than workloads from "right-c" CQ.
			//   (preempted: b1, b2)
			wantPreempted: sets.New(
				targetKeyReason("/a1", kueue.InClusterQueueReason),
				targetKeyReason("/a2", kueue.InClusterQueueReason),
				targetKeyReason("/a3", kueue.InClusterQueueReason),
				targetKeyReason("/b1", kueue.InCohortFairSharingReason),
				targetKeyReason("/b2", kueue.InCohortFairSharingReason),
			),
			featureGates: map[featuregate.Feature]bool{features.FairSharingReevaluatePreemptionCandidates: true},
		},
		"do not preempt workloads within nominal quota when CQ is borrowing on an uncontested flavor": {
			flavors: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("contested").Obj(),
				utiltestingapi.MakeResourceFlavor("uncontested").Obj(),
			},
			assignmentFlavor: "contested",
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("preemptor").
					Cohort("all").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("contested").Resource(corev1.ResourceCPU, "4").Obj(),
						*utiltestingapi.MakeFlavorQuotas("uncontested").Resource(corev1.ResourceCPU, "0").Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("victim").
					Cohort("all").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("contested").Resource(corev1.ResourceCPU, "2").Obj(),
						*utiltestingapi.MakeFlavorQuotas("uncontested").Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("lender").
					Cohort("all").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("contested").Resource(corev1.ResourceCPU, "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("uncontested").Resource(corev1.ResourceCPU, "8").Obj(),
					).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("v_contested1").SimpleReserveQuota("victim", "contested", now).Obj(),
				*unitWl.Clone().Name("v_contested2").SimpleReserveQuota("victim", "contested", now).Obj(),
				*unitWl.Clone().Name("v_contested3").SimpleReserveQuota("victim", "contested", now).Obj(),
				*utiltestingapi.MakeWorkload("v_uncontested", "").Request(corev1.ResourceCPU, "10").SimpleReserveQuota("victim", "uncontested", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p_incoming", "").Request(corev1.ResourceCPU, "5").Obj(),
			targetCQ:      "preemptor",
			wantPreempted: sets.New[string](),
		},
		"hierarchical cohort borrowing internally does not allow preemption on non-borrowed contested resource (issue #16666)": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("cohort-a").Parent("root").Obj(),
				utiltestingapi.MakeCohort("cohort-b").Parent("root").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a-train").
					Cohort("cohort-a").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceName("gpu-x"), "8").
							Resource(corev1.ResourceName("gpu-y"), "8").Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyNever,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						BorrowWithinCohort: &kueue.BorrowWithinCohort{
							Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
						},
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b-owner").
					Cohort("cohort-b").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceName("gpu-x"), "8").
							Resource(corev1.ResourceName("gpu-y"), "0").Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						BorrowWithinCohort: &kueue.BorrowWithinCohort{
							Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
						},
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b-inf").
					Cohort("cohort-b").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceName("gpu-x"), "0").
							Resource(corev1.ResourceName("gpu-y"), "0").Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						BorrowWithinCohort: &kueue.BorrowWithinCohort{
							Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
						},
					}).
					Obj(),
			},
			strategies: []config.PreemptionStrategy{config.LessThanOrEqualToFinalShare},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b-owner-wl", "").
					Priority(0).
					Request(corev1.ResourceName("gpu-y"), "6").
					SimpleReserveQuota("b-owner", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b-inf-wl1", "").
					Priority(0).
					Request(corev1.ResourceName("gpu-x"), "4").
					SimpleReserveQuota("b-inf", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b-inf-wl2", "").
					Priority(0).
					Request(corev1.ResourceName("gpu-x"), "4").
					SimpleReserveQuota("b-inf", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("a-train-wl", "").
					Priority(0).
					Request(corev1.ResourceName("gpu-x"), "6").
					SimpleReserveQuota("a-train", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a-incoming", "").
				Priority(100).
				Request(corev1.ResourceName("gpu-x"), "4").Obj(),
			targetCQ: "a-train",
			assignment: singlePodSetAssignment(
				flavorassigner.ResourceAssignment{
					corev1.ResourceName("gpu-x"): &flavorassigner.FlavorAssignment{
						Name: "default", Mode: flavorassigner.Preempt,
					},
				},
			),
			wantPreempted: nil,
		},
		// During candidate selection, removing p_small (30 CPU in qp) drops qp's
		// simulated usage from 90 to 60 (DRS 0.1), which makes t_hero (70 CPU in qt,
		// DRS 0.2) pass LessThanInitialShare. Once t_hero is removed, p_hero (60 CPU)
		// fits even with p_small restored by fillBackWorkloads. In the resulting state
		// (p_small + p_hero = 90 CPU, DRS 0.4), preempting t_hero (oldShare 0.2,
		// newShare 0) violates both FairSharing strategies and must be discarded.
		"intra-CQ candidate restored by fillBackWorkloads invalidates cross-CQ LessThanInitialShare preemption": {
			strategies: []config.PreemptionStrategy{config.LessThanOrEqualToFinalShare, config.LessThanInitialShare},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("qp").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "50").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerOrNewerEqualPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("qt").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "50").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerOrNewerEqualPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("p_small", "ns").Request(corev1.ResourceCPU, "30").Priority(0).Creation(now).SimpleReserveQuota("qp", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("t_hero", "ns").Request(corev1.ResourceCPU, "70").Priority(0).Creation(now).SimpleReserveQuota("qt", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p_hero", "ns").Request(corev1.ResourceCPU, "60").Priority(10).Creation(now.Add(-time.Hour)).Obj(),
			targetCQ:      "qp",
			wantPreempted: nil,
		},
		// With FairSharingReevaluatePreemptionCandidates enabled and only
		// LessThanOrEqualToFinalShare configured:
		// 1. Initially qp (20+50=70 CPU, DRS 0.2) preempts t1 (10 CPU in qt,
		//    reducing qt from 80 to 70 CPU, DRS 0.2). t2 (70 CPU) fails S2-a
		//    because removing it drops qt to 0 CPU (DRS 0 < 0.2).
		// 2. Next, p_small (20 CPU in qp) is removed (in-CQ), dropping qp to
		//    50 CPU (DRS 0).
		// 3. On re-evaluation, t2 (70 CPU in qt) now passes S2-a (0 <= 0).
		// 4. fillBackWorkloads restores both p_small and t1 because p_hero (50 CPU)
		//    fits alongside them once t2 (70 CPU) is removed.
		// 5. Against the final state (qp at 70 CPU, DRS 0.2; qt at 10 CPU, DRS 0),
		//    t2 no longer satisfies LessThanOrEqualToFinalShare and must be discarded.
		"intra-CQ candidate restored by fillBackWorkloads invalidates re-evaluated LessThanOrEqualToFinalShare preemption": {
			strategies: []config.PreemptionStrategy{config.LessThanOrEqualToFinalShare},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("qp").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "50").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerOrNewerEqualPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("qt").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "50").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerOrNewerEqualPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("p_small", "ns").Request(corev1.ResourceCPU, "20").Priority(0).Creation(now).SimpleReserveQuota("qp", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("t1", "ns").Request(corev1.ResourceCPU, "10").Priority(0).Creation(now.Add(time.Minute)).SimpleReserveQuota("qt", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("t2", "ns").Request(corev1.ResourceCPU, "70").Priority(0).Creation(now).SimpleReserveQuota("qt", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p_hero", "ns").Request(corev1.ResourceCPU, "50").Priority(10).Creation(now.Add(-time.Hour)).Obj(),
			targetCQ:      "qp",
			wantPreempted: nil,
			featureGates:  map[featuregate.Feature]bool{features.FairSharingReevaluatePreemptionCandidates: true},
		},
		// Positive own-deflation case:
		// 1. Initially qp (30+60=90 CPU, DRS 0.4) cannot preempt from qt (40+30=70 CPU, DRS 0.2).
		// 2. Evicting p_small (30 CPU, in-CQ) lowers qp's simulated usage to 60 CPU (DRS 0.1).
		// 3. Under LessThanInitialShare, qp (DRS 0.1) can now fairly preempt t_small (30 CPU)
		//    from qt (initial DRS 0.2).
		// 4. Unlike the loop scenario, fillBackWorkloads cannot restore p_small (30 CPU) because
		//    t_keep (40 CPU) + p_hero (60 CPU) = 100 CPU leaves no spare capacity.
		// 5. In the final state, qp is at 60 CPU (DRS 0.1) and qt was at 70 CPU (DRS 0.2), so
		//    verifyFairSharingTargets confirms the preemption is fair.
		"intra-CQ eviction that stays evicted legitimately lowers preemptor DRS for cross-CQ preemption": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("qp").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "50").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerOrNewerEqualPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("qt").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "50").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerOrNewerEqualPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("p_small", "ns").Request(corev1.ResourceCPU, "30").Priority(0).Creation(now).SimpleReserveQuota("qp", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("t_keep", "ns").Request(corev1.ResourceCPU, "40").Priority(5).Creation(now).SimpleReserveQuota("qt", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("t_small", "ns").Request(corev1.ResourceCPU, "30").Priority(0).Creation(now).SimpleReserveQuota("qt", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("p_hero", "ns").Request(corev1.ResourceCPU, "60").Priority(10).Creation(now.Add(-time.Hour)).Obj(),
			targetCQ: "qp",
			wantPreempted: sets.New(
				targetKeyReason("ns/p_small", kueue.InClusterQueueReason),
				targetKeyReason("ns/t_small", kueue.InCohortFairSharingReason),
			),
		},
		// Nested cohort hierarchy where AlmostLCAs(qp, qt) are CohortSnapshots (cohort-p, cohort-t)
		// under a shared root cohort rather than the ClusterQueueSnapshots directly.
		"nested cohorts: intra-CQ candidate restored by fillBackWorkloads invalidates cross-cohort preemption": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("cohort-p").Parent("root").Obj(),
				utiltestingapi.MakeCohort("cohort-t").Parent("root").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("qp").
					Cohort("cohort-p").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "50").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerOrNewerEqualPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("qt").
					Cohort("cohort-t").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "50").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerOrNewerEqualPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("p_small", "ns").Request(corev1.ResourceCPU, "30").Priority(0).Creation(now).SimpleReserveQuota("qp", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("t_hero", "ns").Request(corev1.ResourceCPU, "70").Priority(0).Creation(now).SimpleReserveQuota("qt", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p_hero", "ns").Request(corev1.ResourceCPU, "60").Priority(10).Creation(now.Add(-time.Hour)).Obj(),
			targetCQ:      "qp",
			wantPreempted: nil,
		},
		"intra-CQ candidate restored by fillBackWorkloads invalidates re-evaluated LessThanOrEqualToFinalShare preemption (feature gate disabled preserves legacy preemption)": {
			strategies: []config.PreemptionStrategy{config.LessThanOrEqualToFinalShare},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("qp").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "50").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerOrNewerEqualPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("qt").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "50").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerOrNewerEqualPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("p_small", "ns").Request(corev1.ResourceCPU, "20").Priority(0).Creation(now).SimpleReserveQuota("qp", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("t1", "ns").Request(corev1.ResourceCPU, "10").Priority(0).Creation(now.Add(time.Minute)).SimpleReserveQuota("qt", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("t2", "ns").Request(corev1.ResourceCPU, "70").Priority(0).Creation(now).SimpleReserveQuota("qt", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p_hero", "ns").Request(corev1.ResourceCPU, "50").Priority(10).Creation(now.Add(-time.Hour)).Obj(),
			targetCQ:      "qp",
			wantPreempted: sets.New(targetKeyReason("ns/t2", kueue.InCohortReclamationReason)),
			featureGates: map[featuregate.Feature]bool{
				features.FairSharingReevaluatePreemptionCandidates: true,
				features.FairSharingVerifyFinalTargets:             false,
			},
		},
		//                 ROOT
		//             /          \
		//  cohort-a (3 premium)   b (0 premium, 6 cheap)
		//           |
		//           a (0 premium, 0 cheap)
		//
		// Admitted state:
		//   a: 2 premium + 5 cheap (a borrows both flavors; cohort-a only
		//      borrows cheap)
		//   b: 1 premium (borrowed from cohort-a's lendable premium quota)
		//
		// Incoming: a wants 1 premium CPU. Although a itself borrows premium,
		// cohort-a remains within its 3 premium CPUs. It can therefore reclaim
		// that premium CPU from b regardless of cohort-a's cheap-resource DRS.
		"nominal first: cohort nominal quota can preempt despite high aggregate DRS": {
			flavors: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("premium").Obj(),
				utiltestingapi.MakeResourceFlavor("cheap").Obj(),
			},
			assignmentFlavor: "premium",
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("cohort-a").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("premium").Resource(corev1.ResourceCPU, "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("cheap").Resource(corev1.ResourceCPU, "0").Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					FlavorFungibility(kueue.FlavorFungibility{
						WhenCanBorrow:  kueue.MayStopSearch,
						WhenCanPreempt: kueue.MayStopSearch,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("premium").Resource(corev1.ResourceCPU, "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("cheap").Resource(corev1.ResourceCPU, "6").Obj(),
					).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("cohort-a").
					Parent("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("premium").Resource(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakeFlavorQuotas("cheap").Resource(corev1.ResourceCPU, "0").Obj(),
					).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a_prem1").SimpleReserveQuota("a", "premium", now).Obj(),
				*unitWl.Clone().Name("a_prem2").SimpleReserveQuota("a", "premium", now).Obj(),
				*unitWl.Clone().Name("a_cheap1").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("a_cheap2").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("a_cheap3").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("a_cheap4").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("a_cheap5").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("b_prem1").SimpleReserveQuota("b", "premium", now).Obj(),
			},
			incoming:      unitWl.Clone().Name("a_incoming").Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New(targetKeyReason("/b_prem1", kueue.InCohortReclamationReason)),
		},
		//                 ROOT (1 premium)
		//             /          \
		//  cohort-a (3 premium)   b (0 premium, 6 cheap)
		//           |
		//           a (0 premium, 0 cheap)
		//
		// The boundary counterpart of the case above. Admitted state:
		//   a: 3 premium (cohort-a exactly at its nominal) + 5 cheap
		//      (borrowed, inflating cohort-a's DRS)
		//   b: 1 premium (borrowed from ROOT's own premium quota)
		//
		// Incoming: a wants 1 more premium CPU. cohort-a, a's AlmostLCA with
		// b, would be at 4 against a nominal of 3, so a has no nominal claim.
		// The preemption must fall back to the DRS strategies, which
		// cohort-a's cheap borrowing loses, so nothing is preempted.
		"nominal first: preemptor exceeding cohort nominal quota cannot preempt on DRS alone": {
			flavors: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("premium").Obj(),
				utiltestingapi.MakeResourceFlavor("cheap").Obj(),
			},
			assignmentFlavor: "premium",
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("cohort-a").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("premium").Resource(corev1.ResourceCPU, "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("cheap").Resource(corev1.ResourceCPU, "0").Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					FlavorFungibility(kueue.FlavorFungibility{
						WhenCanBorrow:  kueue.MayStopSearch,
						WhenCanPreempt: kueue.MayStopSearch,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("premium").Resource(corev1.ResourceCPU, "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("cheap").Resource(corev1.ResourceCPU, "6").Obj(),
					).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("premium").Resource(corev1.ResourceCPU, "1").Obj(),
					).Obj(),
				utiltestingapi.MakeCohort("cohort-a").
					Parent("root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("premium").Resource(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakeFlavorQuotas("cheap").Resource(corev1.ResourceCPU, "0").Obj(),
					).
					Obj(),
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a_prem1").SimpleReserveQuota("a", "premium", now).Obj(),
				*unitWl.Clone().Name("a_prem2").SimpleReserveQuota("a", "premium", now).Obj(),
				*unitWl.Clone().Name("a_prem3").SimpleReserveQuota("a", "premium", now).Obj(),
				*unitWl.Clone().Name("a_cheap1").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("a_cheap2").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("a_cheap3").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("a_cheap4").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("a_cheap5").SimpleReserveQuota("a", "cheap", now).Obj(),
				*unitWl.Clone().Name("b_prem1").SimpleReserveQuota("b", "premium", now).Obj(),
			},
			incoming:      unitWl.Clone().Name("a_incoming").Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New[string](),
		},
		// cohort-l is within its nominal quota with p_incoming, but the tournament
		// compares cohort-ap (a's AlmostLCA with b) against b, and both borrow with
		// cohort-ap at the higher DRS. Preempting b_wl would only see it
		// re-admitted ahead of p_incoming in the next cycle.
		"nominal first: no claim when the AlmostLCA borrows, even if a lower cohort is within nominal": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("cohort-l").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("s").
					Cohort("cohort-ap").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("cohort-ap").Parent("root").Obj(),
				utiltestingapi.MakeCohort("cohort-l").
					Parent("cohort-ap").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj()).
					Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("s_wl", "").Request(corev1.ResourceCPU, "3").Priority(100).SimpleReserveQuota("s", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b_wl", "").Request(corev1.ResourceCPU, "5").Priority(0).SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p_incoming", "").Request(corev1.ResourceCPU, "3").Priority(50).Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New[string](),
		},
		// Same loop with the quota on the ClusterQueue: a is within its own
		// nominal quota, but cohort-ap (a's AlmostLCA with b) borrows.
		"nominal first: ClusterQueue within nominal has no claim when its AlmostLCA borrows": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("cohort-ap").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("s").
					Cohort("cohort-ap").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("cohort-ap").Parent("root").Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("s_wl", "").Request(corev1.ResourceCPU, "3").Priority(100).SimpleReserveQuota("s", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b_wl", "").Request(corev1.ResourceCPU, "5").Priority(0).SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p_incoming", "").Request(corev1.ResourceCPU, "3").Priority(50).Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New[string](),
		},
		"ReclaimOnly: reclaim nominal quota from a borrowing ClusterQueue": {
			clusterQueues: baseCQs,
			strategies:    []config.PreemptionStrategy{config.ReclaimOnly},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b4").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b5").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("c1").SimpleReserveQuota("c", "default", now).Obj(),
			},
			incoming:      unitWl.Clone().Name("c_incoming").Obj(),
			targetCQ:      "c",
			wantPreempted: sets.New(targetKeyReason("/b1", kueue.InCohortReclamationReason)),
		},
		"ReclaimOnly: no preemption when the preemptor would borrow, even if it has a lower share": {
			clusterQueues: baseCQs,
			strategies:    []config.PreemptionStrategy{config.ReclaimOnly},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "6").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming:      unitWl.Clone().Name("a_incoming").Obj(),
			targetCQ:      "a",
			wantPreempted: nil,
		},
		"ReclaimOnly: no preemption when the preemptor is within nominal on one resource and would borrow on the other": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").
						Resource(corev1.ResourceMemory, "3Gi").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "3").
						Resource(corev1.ResourceMemory, "3Gi").Obj()).
					Obj(),
			},
			strategies: []config.PreemptionStrategy{config.ReclaimOnly},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b1", "").
					Request(corev1.ResourceCPU, "5").
					Request(corev1.ResourceMemory, "2Gi").
					SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("a_incoming", "").
				Request(corev1.ResourceCPU, "4").
				Request(corev1.ResourceMemory, "2Gi").Obj(),
			targetCQ: "a",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default", Mode: flavorassigner.Preempt,
				},
				corev1.ResourceMemory: &flavorassigner.FlavorAssignment{
					Name: "default", Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: nil,
		},
		"ReclaimOnly: preempt lower priority workloads in the preemptor ClusterQueue": {
			clusterQueues: baseCQs,
			strategies:    []config.PreemptionStrategy{config.ReclaimOnly},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").Priority(-1).SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "6").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming:      unitWl.Clone().Name("a_incoming").Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New(targetKeyReason("/a1", kueue.InClusterQueueReason)),
		},
		// root
		// ├── cohort-c   (no quota)
		// │   ├── a      10 CPU   P: 10 (pending)
		// │   └── s       0 CPU   S: 4  (admitted)
		// └── t           0 CPU   T: 6  (admitted)
		//
		// Reclaiming from t, which is farther from a, is only possible once
		// s has been reclaimed and cohort-c is back within its nominal quota.
		"ReclaimOnly: nested cohorts reclaim from a farther ClusterQueue once a closer one is reclaimed": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("cohort-c").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("s").
					Cohort("cohort-c").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("t").
					Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("cohort-c").Parent("root").Obj(),
			},
			strategies: []config.PreemptionStrategy{config.ReclaimOnly},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("s1", "").Request(corev1.ResourceCPU, "4").SimpleReserveQuota("s", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("t1", "").Request(corev1.ResourceCPU, "6").SimpleReserveQuota("t", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("p", "").Request(corev1.ResourceCPU, "10").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/s1", kueue.InCohortReclamationReason),
				targetKeyReason("/t1", kueue.InCohortReclamationReason),
			),
		},
		// cohort-c
		// ├── a   4 CPU   L: 2 (admitted, low priority)
		// │               P: 3 (pending)
		// └── b   2 CPU   B: 4 (admitted)
		//
		// a would borrow with P admitted, so B can only be reclaimed once
		// L is preempted within a.
		"ReclaimOnly: reclaim after preempting within the preemptor ClusterQueue": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("cohort-c").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("cohort-c").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			strategies: []config.PreemptionStrategy{config.ReclaimOnly},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("l1", "").Request(corev1.ResourceCPU, "2").Priority(-1).SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "4").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("p", "").Request(corev1.ResourceCPU, "3").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/l1", kueue.InClusterQueueReason),
				targetKeyReason("/b1", kueue.InCohortReclamationReason),
			),
		},
		// root
		// ├── cohort-c   (no quota)
		// │   ├── a      10 CPU   P: 8 (pending)
		// │   └── s       0 CPU   S: 4 (admitted)
		// └── t           2 CPU   T: 6 (admitted)
		//
		// t is farther, but cohort-c would borrow with P admitted, so T is
		// only reclaimed after S. P can use its nominal quota.
		"ReclaimOnly: revisit a farther ClusterQueue after reclaiming from a closer one": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("cohort-c").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("s").
					Cohort("cohort-c").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("t").
					Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("cohort-c").Parent("root").Obj(),
			},
			strategies: []config.PreemptionStrategy{config.ReclaimOnly},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("s1", "").Request(corev1.ResourceCPU, "4").SimpleReserveQuota("s", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("t1", "").Request(corev1.ResourceCPU, "6").SimpleReserveQuota("t", "default", now).Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("p", "").Request(corev1.ResourceCPU, "8").Obj(),
			targetCQ: "a",
			wantPreempted: sets.New(
				targetKeyReason("/s1", kueue.InCohortReclamationReason),
				targetKeyReason("/t1", kueue.InCohortReclamationReason),
			),
		},
		// root
		// ├── cohort-c   (no quota)
		// │   ├── a      4 CPU   P: 2 (pending)
		// │   └── b      0 CPU   B: 2 (admitted)
		// └── t          0 CPU   T: 2 (admitted)
		//
		// Both B and T can be reclaimed, and one of them is enough. The
		// farthest ClusterQueue is reclaimed from first.
		"ReclaimOnly: reclaim from the farthest ClusterQueue first": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("cohort-c").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("cohort-c").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("t").
					Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("cohort-c").Parent("root").Obj(),
			},
			strategies: []config.PreemptionStrategy{config.ReclaimOnly},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "2").SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("t1", "").Request(corev1.ResourceCPU, "2").SimpleReserveQuota("t", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p", "").Request(corev1.ResourceCPU, "2").Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New(targetKeyReason("/t1", kueue.InCohortReclamationReason)),
		},
		// root
		// ├── a          4 CPU   P: 4 (pending)
		// └── cohort-d   (no quota)
		//     ├── u      2 CPU   U: 2 (admitted, low priority)
		//     └── v      2 CPU   V: 4 (admitted)
		//
		// cohort-d is borrowing, but u is within its nominal quota, so U
		// is protected even though it would be preempted first otherwise.
		"ReclaimOnly: a ClusterQueue within nominal quota below the AlmostLCA is protected": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("u").
					Cohort("cohort-d").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("v").
					Cohort("cohort-d").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("cohort-d").Parent("root").Obj(),
			},
			strategies: []config.PreemptionStrategy{config.ReclaimOnly},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("u1", "").Request(corev1.ResourceCPU, "2").Priority(-1).SimpleReserveQuota("u", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("v1", "").Request(corev1.ResourceCPU, "4").SimpleReserveQuota("v", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p", "").Request(corev1.ResourceCPU, "4").Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New(targetKeyReason("/v1", kueue.InCohortReclamationReason)),
		},
		// ReclaimOnly ignores FairSharingPreemptWithinNominal and
		// FairSharingVerifyFinalTargets, so turning them off changes nothing.
		"ReclaimOnly: reclaim nominal quota from a borrowing ClusterQueue with the share gates disabled": {
			clusterQueues: baseCQs,
			strategies:    []config.PreemptionStrategy{config.ReclaimOnly},
			featureGates: map[featuregate.Feature]bool{
				features.FairSharingPreemptWithinNominal: false,
				features.FairSharingVerifyFinalTargets:   false,
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b3").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b4").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b5").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("c1").SimpleReserveQuota("c", "default", now).Obj(),
			},
			incoming:      unitWl.Clone().Name("c_incoming").Obj(),
			targetCQ:      "c",
			wantPreempted: sets.New(targetKeyReason("/b1", kueue.InCohortReclamationReason)),
		},
		"ReclaimOnly: no preemption when the preemptor would borrow, with the share gates disabled": {
			clusterQueues: baseCQs,
			strategies:    []config.PreemptionStrategy{config.ReclaimOnly},
			featureGates: map[featuregate.Feature]bool{
				features.FairSharingPreemptWithinNominal: false,
				features.FairSharingVerifyFinalTargets:   false,
			},
			admitted: []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a2").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("a3").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b1", "").Request(corev1.ResourceCPU, "6").SimpleReserveQuota("b", "default", now).Obj(),
			},
			incoming:      unitWl.Clone().Name("a_incoming").Obj(),
			targetCQ:      "a",
			wantPreempted: nil,
		},
		// root
		// ├── cohort-c
		// │   ├── p   0 CPU   P: 3 (pending)
		// │   └── q   4 CPU
		// └── t       0 CPU   T: 4 (admitted)
		//
		// p borrows, but cohort-c stays within its subtree nominal quota with P
		// admitted, so T is reclaimed.
		"ReclaimOnly: a preemptor ClusterQueue with zero nominal quota reclaims from outside its Cohort while the Cohort stays within nominal quota": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("p").
					Cohort("cohort-c").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("q").
					Cohort("cohort-c").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("t").
					Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("cohort-c").Parent("root").Obj(),
			},
			strategies: []config.PreemptionStrategy{config.ReclaimOnly},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("t1", "").Request(corev1.ResourceCPU, "4").SimpleReserveQuota("t", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p", "").Request(corev1.ResourceCPU, "3").Obj(),
			targetCQ:      "p",
			wantPreempted: sets.New(targetKeyReason("/t1", kueue.InCohortReclamationReason)),
		},
		// root
		// ├── parent
		// │   ├── cohort-c
		// │   │   └── a   2 CPU   P: 4 (pending)
		// │   └── b       4 CPU
		// └── t           0 CPU   T: 4 (admitted)
		//
		// cohort-c borrows with P admitted, but parent stays within its subtree
		// nominal quota, so T outside parent is reclaimed.
		"ReclaimOnly: the immediate Cohort borrows, the parent Cohort is within nominal quota, and a ClusterQueue outside the parent is reclaimed": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("cohort-c").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("parent").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("t").
					Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("parent").Parent("root").Obj(),
				utiltestingapi.MakeCohort("cohort-c").Parent("parent").Obj(),
			},
			strategies: []config.PreemptionStrategy{config.ReclaimOnly},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("t1", "").Request(corev1.ResourceCPU, "4").SimpleReserveQuota("t", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p", "").Request(corev1.ResourceCPU, "4").Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New(targetKeyReason("/t1", kueue.InCohortReclamationReason)),
		},
		// all
		// ├── a   4 CPU, 2 GPU   A: 2 CPU (admitted), P: 2 CPU (pending)
		// ├── b   4 CPU, 0 GPU   B: 2 CPU + 2 GPU (admitted, low priority)
		// └── c   0 CPU, 0 GPU   C: 4 CPU (admitted)
		//
		// b borrows only GPU, so it is not reclaimed for P, which needs CPU,
		// even though B has the lowest priority. C borrows CPU and is reclaimed.
		"ReclaimOnly: a target that borrows only GPU is not reclaimed when the preemptor needs CPU": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Resource(corev1.ResourceName("gpu"), "2").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Resource(corev1.ResourceName("gpu"), "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("c").
					Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Resource(corev1.ResourceName("gpu"), "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			strategies: []config.PreemptionStrategy{config.ReclaimOnly},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").Request(corev1.ResourceCPU, "2").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("b1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "2").
					Request(corev1.ResourceName("gpu"), "2").
					SimpleReserveQuota("b", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("c1", "").Request(corev1.ResourceCPU, "4").SimpleReserveQuota("c", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p", "").Request(corev1.ResourceCPU, "2").Obj(),
			targetCQ:      "a",
			wantPreempted: sets.New(targetKeyReason("/c1", kueue.InCohortReclamationReason)),
		},
		"ReclaimOnly: nested cohorts don't reclaim when the preemptor's cohort would borrow": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("cohort-c").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("s").
					Cohort("cohort-c").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("t").
					Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("cohort-c").Parent("root").Obj(),
			},
			strategies: []config.PreemptionStrategy{config.ReclaimOnly},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").Request(corev1.ResourceCPU, "8").SimpleReserveQuota("a", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("s1", "").Request(corev1.ResourceCPU, "4").Priority(10).SimpleReserveQuota("s", "default", now).Obj(),
				*utiltestingapi.MakeWorkload("t1", "").Request(corev1.ResourceCPU, "8").SimpleReserveQuota("t", "default", now).Obj(),
			},
			incoming:      utiltestingapi.MakeWorkload("p", "").Request(corev1.ResourceCPU, "4").Obj(),
			targetCQ:      "a",
			wantPreempted: nil,
		},
		// Verification rejects a plan that fits, so without the fallback the incoming workload gets no targets.
		"fair sharing targets rejected, fallback disabled: nothing is preempted": {
			clusterQueues: fallbackCQs,
			cohorts:       fallbackCohorts,
			admitted:      fsFallbackAdmitted(now, fsFallbackReproWls),
			incoming:      fsFallbackIncoming("4"),
			strategies:    fsRejectedPlanStrategies,
			targetCQ:      fsFallbackPreemptorCQ,
			featureGates:  map[featuregate.Feature]bool{features.FairSharingPreemptWithinClusterQueueFallback: false},
			wantPreempted: sets.New[string](),
		},
		// With the default strategies the final check rejects the plan that fits, and the own workloads make room.
		"default fair sharing strategies, fallback disabled: nothing is preempted": {
			clusterQueues: defaultsRejectedCQs,
			cohorts:       defaultsRejectedCohorts,
			admitted:      fsFallbackAdmitted(now, fsDefaultsRejectedWls),
			incoming:      fsFallbackIncoming("30"),
			targetCQ:      fsFallbackPreemptorCQ,
			featureGates:  map[featuregate.Feature]bool{features.FairSharingPreemptWithinClusterQueueFallback: false},
			wantPreempted: sets.New[string](),
		},
		"default fair sharing strategies, fallback enabled: the own workloads are preempted": {
			clusterQueues: defaultsRejectedCQs,
			cohorts:       defaultsRejectedCohorts,
			admitted:      fsFallbackAdmitted(now, fsDefaultsRejectedWls),
			incoming:      fsFallbackIncoming("30"),
			targetCQ:      fsFallbackPreemptorCQ,
			featureGates:  map[featuregate.Feature]bool{features.FairSharingPreemptWithinClusterQueueFallback: true},
			wantPreempted: sets.New(
				targetKeyReason("/p1", kueue.InClusterQueueReason),
				targetKeyReason("/p2", kueue.InClusterQueueReason),
			),
		},
		// The own workload is the same size as the incoming one.
		"fair sharing targets rejected, fallback preempts the lowest-priority own workload of the same size": {
			clusterQueues: fallbackCQs,
			cohorts:       fallbackCohorts,
			admitted:      fsFallbackAdmitted(now, fsFallbackReproWls),
			incoming:      fsFallbackIncoming("4"),
			strategies:    fsRejectedPlanStrategies,
			targetCQ:      fsFallbackPreemptorCQ,
			featureGates:  map[featuregate.Feature]bool{features.FairSharingPreemptWithinClusterQueueFallback: true},
			wantPreempted: sets.New(targetKeyReason("/p_low", kueue.InClusterQueueReason)),
		},
		// The own workload is larger than the incoming one.
		"fair sharing targets rejected, fallback preempts a larger own workload": {
			clusterQueues: largerVictimCQs,
			cohorts:       largerVictimCohorts,
			admitted: fsFallbackAdmitted(now, []fsFallbackWl{
				{name: "p_low", cq: "p", cpu: "6", prio: 1},
				{name: "s1", cq: "s", cpu: "3", prio: 0},
				{name: "x1", cq: "x", cpu: "4", prio: 0},
				{name: "x2", cq: "x", cpu: "7", prio: 1},
			}),
			incoming:      fsFallbackIncoming("4"),
			strategies:    fsRejectedPlanStrategies,
			targetCQ:      fsFallbackPreemptorCQ,
			featureGates:  map[featuregate.Feature]bool{features.FairSharingPreemptWithinClusterQueueFallback: true},
			wantPreempted: sets.New(targetKeyReason("/p_low", kueue.InClusterQueueReason)),
		},
		// The own workload is smaller, and the preemptor borrows the rest from unused quota.
		"fair sharing targets rejected, fallback preempts a smaller own workload of a borrowing preemptor": {
			clusterQueues: borrowingCQs,
			cohorts:       borrowingCohorts,
			admitted: fsFallbackAdmitted(now, []fsFallbackWl{
				{name: "p_low", cq: "p", cpu: "20", prio: 1},
				{name: "s1", cq: "s", cpu: "13", prio: 0},
				{name: "x1", cq: "x", cpu: "20", prio: 0},
				{name: "x2", cq: "x", cpu: "45", prio: 1},
			}),
			incoming:      fsFallbackIncoming("40"),
			strategies:    fsRejectedPlanStrategies,
			targetCQ:      fsFallbackPreemptorCQ,
			featureGates:  map[featuregate.Feature]bool{features.FairSharingPreemptWithinClusterQueueFallback: true},
			wantPreempted: sets.New(targetKeyReason("/p_low", kueue.InClusterQueueReason)),
		},
		// The own workloads free 3 CPU and the incoming workload needs 4, so the fallback finds no targets either.
		"fair sharing targets rejected, own workloads do not free enough: nothing is preempted": {
			clusterQueues: boundCQs,
			cohorts:       boundCohorts,
			admitted: fsFallbackAdmitted(now, []fsFallbackWl{
				{name: "p_low", cq: "p", cpu: "1", prio: 1},
				{name: "p_mid", cq: "p", cpu: "2", prio: 2},
				{name: "s1", cq: "s", cpu: "3", prio: 0},
				{name: "x1", cq: "x", cpu: "4", prio: 0},
				{name: "x2", cq: "x", cpu: "5", prio: 1},
			}),
			incoming:      fsFallbackIncoming("4"),
			strategies:    fsRejectedPlanStrategies,
			targetCQ:      fsFallbackPreemptorCQ,
			featureGates:  map[featuregate.Feature]bool{features.FairSharingPreemptWithinClusterQueueFallback: true},
			wantPreempted: sets.New[string](),
		},
		// The fair sharing search runs out of candidates before the workload fits, so verification never runs.
		"fair sharing targets not rejected because nothing fits: no fallback": {
			clusterQueues: fallbackCQs,
			cohorts:       fallbackCohorts,
			admitted:      fsFallbackAdmitted(now, fsFallbackReproWls),
			incoming:      fsFallbackIncoming("40"),
			strategies:    fsRejectedPlanStrategies,
			targetCQ:      fsFallbackPreemptorCQ,
			featureGates:  map[featuregate.Feature]bool{features.FairSharingPreemptWithinClusterQueueFallback: true},
			wantPreempted: sets.New[string](),
		},
		// The preemptor ClusterQueue forbids preempting its own workloads, so the fallback has no candidates.
		"fair sharing targets rejected, no fallback when withinClusterQueue is Never": {
			clusterQueues: neverCQs,
			cohorts:       neverCohorts,
			admitted:      fsFallbackAdmitted(now, fsFallbackReproWls),
			incoming:      fsFallbackIncoming("4"),
			strategies:    fsRejectedPlanStrategies,
			targetCQ:      fsFallbackPreemptorCQ,
			featureGates:  map[featuregate.Feature]bool{features.FairSharingPreemptWithinClusterQueueFallback: true},
			wantPreempted: sets.New[string](),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			ctx, log := utiltesting.ContextWithLog(t)
			// Set name as UID so that candidates sorting is predictable.
			for i := range tc.admitted {
				tc.admitted[i].UID = types.UID(tc.admitted[i].Name)
			}
			cl := utiltesting.NewClientBuilder().
				WithLists(&kueue.WorkloadList{Items: tc.admitted}, &kueue.LocalQueueList{Items: tc.localQueues}).
				Build()
			var cacheOpts []schdcache.Option
			var snapshotOpts []schdcache.SnapshotOption
			if tc.admissionFairSharing != nil {
				cacheOpts = append(cacheOpts, schdcache.WithAdmissionFairSharing(tc.admissionFairSharing))
				ledger := queueafs.NewAfsUsageLedger()
				for lqKey, usage := range tc.localQueueUsage {
					ledger.SetForTest(utilqueue.LocalQueueReference(lqKey), usage, now)
				}
				snapshotOpts = append(snapshotOpts, schdcache.WithAfsUsageLedger(ledger))
			}
			cqCache := schdcache.New(cl, cacheOpts...)
			flvs := flavors
			if tc.flavors != nil {
				flvs = tc.flavors
			}
			for _, flv := range flvs {
				cqCache.AddOrUpdateResourceFlavor(log, flv)
			}
			for _, cq := range tc.clusterQueues {
				if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Couldn't add ClusterQueue to cache: %v", err)
				}
			}
			for _, cohort := range tc.cohorts {
				if err := cqCache.AddOrUpdateCohort(cohort); err != nil {
					t.Fatalf("Couldn't add Cohort to cache: %v", err)
				}
			}

			recorder := &utiltesting.EventRecorder{}
			preemptor := New(cl, workload.Ordering{}, recorder, &config.FairSharing{
				PreemptionStrategies: tc.strategies,
			}, afs.Enabled(tc.admissionFairSharing), clocktesting.NewFakeClock(now), nil, preemptexpectations.New(), nil, nil)

			beforeSnapshot, err := cqCache.Snapshot(ctx, snapshotOpts...)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			snapshotWorkingCopy, err := cqCache.Snapshot(ctx, snapshotOpts...)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			flavorName := kueue.ResourceFlavorReference("default")
			if tc.assignmentFlavor != "" {
				flavorName = tc.assignmentFlavor
			}
			wlInfo := workload.NewInfo(log, tc.incoming)
			wlInfo.ClusterQueue = tc.targetCQ
			assignment := singlePodSetAssignment(
				flavorassigner.ResourceAssignment{
					corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
						Name: flavorName, Mode: flavorassigner.Preempt,
					},
				},
			)
			if len(tc.assignment.PodSets) > 0 {
				assignment = tc.assignment
			}
			// Each run iterates the snapshot's maps again, so a result that
			// depends on their order shows up within the runs.
			for run := range max(tc.runs, 1) {
				strategies := preemptor.GetPreemptionStrategyIterator(ctx, *wlInfo, snapshotWorkingCopy, assignment, WithNodeFeasibilityEvaluator(snapshotWorkingCopy.NativeNodeEvaluator))
				targets := preemptor.GetTargetsWithStrategy(ctx, strategies)
				gotTargets := sets.New(utilslices.Map(targets, func(t **Target) string {
					return targetKeyReason(workload.Key((*t).WorkloadInfo.Obj), (*t).Reason)
				})...)
				if diff := cmp.Diff(tc.wantPreempted, gotTargets, cmpopts.EquateEmpty()); diff != "" {
					t.Fatalf("Issued preemptions in run %d (-want,+got):\n%s", run, diff)
				}
			}

			if diff := cmp.Diff(beforeSnapshot, snapshotWorkingCopy, snapCmpOpts); diff != "" {
				t.Errorf("Snapshot was modified (-initial,+end):\n%s", diff)
			}
		})
	}
}

// TestFairPreemptionSkipsUnsatisfiableTournament checks that a target
// ClusterQueue whose candidates provably cannot pass either strategy is
// skipped without simulating each candidate, and that skipping it changes
// neither the targets chosen nor the progress of the ordering.
//
// Both cases use the same topology, differing only in the preemptor's fair
// weight. With a weight of 0 the borrowing preemptor's share is +Inf, so no
// candidate can win and the tournament is skipped. With a weight of 1 the
// share is finite and every candidate is simulated. The outcome is the same
// either way.
//
// The exact skipped-queue count is also a spin check. The ordering only stops
// yielding a ClusterQueue once its workloads are gone, so a skip which failed
// to consume them would yield the same ClusterQueue forever.
func TestFairPreemptionSkipsUnsatisfiableTournament(t *testing.T) {
	now := time.Now()
	unitWl := *utiltestingapi.MakeWorkload("unit", "").Request(corev1.ResourceCPU, "1")

	cases := map[string]struct {
		preemptorFairWeight     string
		wantFirstStrategyEvals  int
		wantSecondStrategyEvals int
		wantSkippedQueues       int
	}{
		"zero weight preemptor: share is +Inf and the tournament is skipped": {
			preemptorFairWeight:    "0",
			wantFirstStrategyEvals: 0,
			// The candidates are still handed to the second strategy, which
			// evaluates the target ClusterQueue once.
			wantSecondStrategyEvals: 1,
			wantSkippedQueues:       1,
		},
		"non-zero weight preemptor: share is finite so the tournament runs": {
			preemptorFairWeight: "1",
			// The first strategy collapses both candidate workloads of
			// ClusterQueue "b" into one log entry, so this is 1, not 2.
			wantFirstStrategyEvals:  1,
			wantSecondStrategyEvals: 1,
			wantSkippedQueues:       0,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, setupLog := utiltesting.ContextWithLog(t)
			// Count the FairSharing V(4) log entries. The first strategy logs
			// one collapsed entry per candidate ClusterQueue, carrying a
			// strategyEvaluations array (so its args include targetNewShare);
			// the second strategy logs the same message without it, and a
			// skipped tournament logs its own message. Counting them is how the
			// test sees the work was skipped.
			var firstStrategyEvals, secondStrategyEvals, skippedQueues int
			log := funcr.New(func(_, args string) {
				switch {
				case strings.Contains(args, "Skipping FairSharing strategy evaluation"):
					skippedQueues++
				case strings.Contains(args, "Evaluating FairSharing strategy") && strings.Contains(args, "targetNewShare"):
					firstStrategyEvals++
				case strings.Contains(args, "Evaluating FairSharing strategy"):
					secondStrategyEvals++
				}
			}, funcr.Options{Verbosity: 4})
			ctx := ctrl.LoggerInto(t.Context(), log)

			admitted := []kueue.Workload{
				*unitWl.Clone().Name("a1").SimpleReserveQuota("a", "default", now).Obj(),
				*unitWl.Clone().Name("b1").SimpleReserveQuota("b", "default", now).Obj(),
				*unitWl.Clone().Name("b2").SimpleReserveQuota("b", "default", now).Obj(),
			}
			for i := range admitted {
				admitted[i].UID = types.UID(admitted[i].Name)
			}
			cl := utiltesting.NewClientBuilder().
				WithLists(&kueue.WorkloadList{Items: admitted}).
				Build()
			cqCache := schdcache.New(cl)
			cqCache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("default").Obj())
			clusterQueues := []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("all").
					FairWeight(resource.MustParse(tc.preemptorFairWeight)).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("all").
					FairWeight(resource.MustParse("1")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			}
			for _, cq := range clusterQueues {
				if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Couldn't add ClusterQueue to cache: %v", err)
				}
			}
			snapshot, err := cqCache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}

			preemptor := New(cl, workload.Ordering{}, &utiltesting.EventRecorder{}, &config.FairSharing{},
				false, clocktesting.NewFakeClock(now), nil, preemptexpectations.New(), nil, nil)
			wlInfo := workload.NewInfo(setupLog, unitWl.Clone().Name("a_incoming").Obj())
			wlInfo.ClusterQueue = "a"
			strategies := preemptor.GetPreemptionStrategyIterator(ctx, *wlInfo, snapshot, singlePodSetAssignment(
				flavorassigner.ResourceAssignment{
					corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
						Name: "default", Mode: flavorassigner.Preempt,
					},
				},
			), WithNodeFeasibilityEvaluator(snapshot.NativeNodeEvaluator))
			targets := preemptor.GetTargetsWithStrategy(ctx, strategies)

			// The preemptor's share is at or above the target's either way, so
			// no candidate wins and nothing is preempted.
			if len(targets) != 0 {
				t.Errorf("Issued preemptions: got %d targets, want 0", len(targets))
			}
			if firstStrategyEvals != tc.wantFirstStrategyEvals {
				t.Errorf("First strategy candidate simulations: got %d, want %d",
					firstStrategyEvals, tc.wantFirstStrategyEvals)
			}
			if secondStrategyEvals != tc.wantSecondStrategyEvals {
				t.Errorf("Second strategy evaluations: got %d, want %d",
					secondStrategyEvals, tc.wantSecondStrategyEvals)
			}
			if skippedQueues != tc.wantSkippedQueues {
				t.Errorf("Skipped target ClusterQueues: got %d, want %d",
					skippedQueues, tc.wantSkippedQueues)
			}
		})
	}
}
