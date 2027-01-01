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

package failover

import (
	"context"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/scheduler"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/limits"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltestingalpha "sigs.k8s.io/kueue/pkg/util/testing/v1alpha1"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

const (
	// The lease is long compared to the time the test allows for admission
	// after the takeover, so a replica that needs a requeue after the lease
	// duration to learn about a Cohort fails the test.
	leaseDuration = 30 * time.Second
	renewDeadline = 20 * time.Second
	retryPeriod   = time.Second
)

type replica struct {
	mgr    manager.Manager
	cache  *schdcache.Cache
	cancel context.CancelFunc
	done   chan struct{}
	// limits is the in-memory state of the PreemptionLimits, set only when the
	// replica starts withPreemptionLimits.
	limits *limits.PreemptionLimitTracker
}

type replicaOptions struct {
	preemptionLimitPruneInterval time.Duration
}

type replicaOption func(*replicaOptions)

// withPreemptionLimits starts the replica the way the manager binary does with
// the ConfigurablePreemptionLimits feature gate: with its own tracker and a
// RoleTracker, so that the PreemptionLimit controller can tell a follower from
// the leader. Enable the feature gates before starting the replica.
func withPreemptionLimits(pruneInterval time.Duration) replicaOption {
	return func(o *replicaOptions) {
		o.preemptionLimitPruneInterval = pruneInterval
	}
}

func startReplica(name, leaderElectionID string, opts ...replicaOption) *replica {
	var replicaOpts replicaOptions
	for _, opt := range opts {
		opt(&replicaOpts)
	}

	mgr, err := ctrl.NewManager(cfg, manager.Options{
		Scheme:                        k8sClient.Scheme(),
		Metrics:                       metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:        "0",
		LeaderElection:                true,
		LeaderElectionID:              leaderElectionID,
		LeaderElectionNamespace:       metav1.NamespaceDefault,
		LeaderElectionReleaseOnCancel: true,
		LeaseDuration:                 new(leaseDuration),
		RenewDeadline:                 new(renewDeadline),
		RetryPeriod:                   new(retryPeriod),
		Controller:                    crconfig.Controller{SkipNameValidation: new(true)},
	})
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "replica", name)

	replicaCtx, cancel := context.WithCancel(ctx)
	gomega.Expect(indexer.Setup(replicaCtx, mgr.GetFieldIndexer())).To(gomega.Succeed())

	controllersCfg := &config.Configuration{}
	mgr.GetScheme().Default(controllersCfg)
	controllersCfg.LeaderElection.LeaderElect = new(true)
	controllersCfg.LeaderElection.LeaseDuration = metav1.Duration{Duration: leaseDuration}

	preemptionExpectations := preemptexpectations.New()
	cCache := schdcache.New(mgr.GetClient())
	queues := integration.NewManager(replicaCtx, mgr.GetClient(), cCache,
		qcache.WithPreemptionExpectations(preemptionExpectations))
	setupOpts := core.SetupControllersOpts{PreemptionExpectations: preemptionExpectations}
	schedulerOpts := []scheduler.Option{scheduler.WithPreemptionExpectations(preemptionExpectations)}
	var limitTracker *limits.PreemptionLimitTracker
	if replicaOpts.preemptionLimitPruneInterval > 0 {
		limitTracker = limits.NewPreemptionLimitTracker()
		roleTracker := roletracker.NewRoleTracker(mgr.Elected())
		go roleTracker.Start(replicaCtx, ginkgo.GinkgoLogr)
		setupOpts.RoleTracker = roleTracker
		setupOpts.PreemptionLimitTracker = limitTracker
		setupOpts.PreemptionLimitPruneInterval = replicaOpts.preemptionLimitPruneInterval
		schedulerOpts = append(schedulerOpts,
			scheduler.WithRoleTracker(roleTracker),
			scheduler.WithPreemptionLimitTracker(limitTracker),
		)
	}
	failedCtrl, err := core.SetupControllers(mgr, queues, cCache, controllersCfg, setupOpts)
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "replica", name, "controller", failedCtrl)
	sched := scheduler.New(queues, cCache, mgr.GetClient(), mgr.GetEventRecorder(constants.AdmissionName), schedulerOpts...)
	gomega.Expect(mgr.Add(sched)).To(gomega.Succeed())

	r := &replica{mgr: mgr, cache: cCache, cancel: cancel, done: make(chan struct{}), limits: limitTracker}
	go func() {
		defer close(r.done)
		defer ginkgo.GinkgoRecover()
		gomega.Expect(mgr.Start(replicaCtx)).To(gomega.Succeed(), "replica", name)
	}()
	return r
}

func (r *replica) stop() {
	if r == nil {
		return
	}
	r.cancel()
	gomega.Eventually(r.done, behavioral.LongTimeout).Should(gomega.BeClosed())
}

func (r *replica) elected() bool {
	select {
	case <-r.mgr.Elected():
		return true
	default:
		return false
	}
}

var _ = ginkgo.Describe("Leader failover", func() {
	var (
		leader, follower *replica
		ns               *corev1.Namespace
		flavor           *kueue.ResourceFlavor
		cohort           *kueue.Cohort
		cq               *kueue.ClusterQueue
		lq               *kueue.LocalQueue
	)

	ginkgo.AfterEach(func() {
		// The objects carry finalizers, so delete them while a replica runs.
		gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohort, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
	})

	// A follower gets Cohort events but does not run the Cohort Reconcile,
	// which requeues itself after the lease duration instead. The new leader
	// has to know the explicit Cohort and its quota when it takes the lease,
	// or a ClusterQueue that only borrows from it cannot admit anything.
	ginkgo.It("should admit from the quota of an explicit Cohort right after a takeover", func() {
		leader = startReplica("first", "kueue-failover-test")
		ginkgo.DeferCleanup(leader.stop)
		gomega.Eventually(leader.elected, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.BeTrue())
		follower = startReplica("second", "kueue-failover-test")
		ginkgo.DeferCleanup(follower.stop)

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "failover-")
		flavor = utiltestingapi.MakeResourceFlavor("failover-flavor").Obj()
		behavioral.MustCreate(ctx, k8sClient, flavor)
		cohort = utiltestingapi.MakeCohort("failover-root").ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavor.Name).Resource(corev1.ResourceCPU, "4").Obj(),
		).Obj()
		behavioral.MustCreate(ctx, k8sClient, cohort)
		cq = utiltestingapi.MakeClusterQueue("failover-borrower").
			Cohort(kueue.CohortReference(cohort.Name)).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).Resource(corev1.ResourceCPU, "0").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)
		lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)

		ginkgo.By("admitting a workload on the first leader", func() {
			wl := utiltestingapi.MakeWorkload("before", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl)
		})

		ginkgo.By("waiting until the follower has the ClusterQueue active in its cache", func() {
			gomega.Expect(follower.elected()).To(gomega.BeFalse())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(follower.cache.ClusterQueueActive(kueue.ClusterQueueReference(cq.Name))).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("stopping the leader and admitting a workload on the new leader", func() {
			leader.stop()
			stopped := time.Now()
			wl := utiltestingapi.MakeWorkload("after", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			gomega.Eventually(follower.elected, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.BeTrue())
			elected := time.Since(stopped)
			gomega.Eventually(func(g gomega.Gomega) {
				got := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), got)).To(gomega.Succeed())
				g.Expect(got.Status.Admission).NotTo(gomega.BeNil())
			}, leaseDuration/3, behavioral.ShortInterval).Should(gomega.Succeed())
			ginkgo.GinkgoLogr.Info("Admitted after the takeover", "elected", elected, "admitted", time.Since(stopped))
		})

		ginkgo.By("keeping a workload pending that fits only if the first reservation was lost", func() {
			wl := utiltestingapi.MakeWorkload("too-big", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Request(corev1.ResourceCPU, "3").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
		})
	})
})

var _ = ginkgo.Describe("Cohort cycle on a follower", func() {
	var (
		leader, follower *replica
		flavor           *kueue.ResourceFlavor
		cohortA, cohortB *kueue.Cohort
		cq               *kueue.ClusterQueue
	)

	ginkgo.BeforeEach(func() {
		leader = startReplica("first", "kueue-failover-cycle-test")
		ginkgo.DeferCleanup(leader.stop)
		gomega.Eventually(leader.elected, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.BeTrue())
		follower = startReplica("second", "kueue-failover-cycle-test")
		ginkgo.DeferCleanup(follower.stop)
	})

	ginkgo.AfterEach(func() {
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohortA, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohortB, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
	})

	// The suite runs without webhooks, so the API accepts a Cohort cycle. The
	// follower has to learn about the cycle, and about its resolution, from
	// the Cohort events alone, because only the leader runs Reconcile.
	ginkgo.It("should track a Cohort cycle and its resolution without the leader's Reconcile", func() {
		flavor = utiltestingapi.MakeResourceFlavor("cycle-flavor").Obj()
		behavioral.MustCreate(ctx, k8sClient, flavor)
		cq = utiltestingapi.MakeClusterQueue("cycle-cq").
			Cohort("cycle-a").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).Resource(corev1.ResourceCPU, "1").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)

		ginkgo.By("waiting until the follower has the ClusterQueue active in its cache", func() {
			gomega.Expect(follower.elected()).To(gomega.BeFalse())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(follower.cache.ClusterQueueActive(kueue.ClusterQueueReference(cq.Name))).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("creating a Cohort cycle above the ClusterQueue", func() {
			cohortA = utiltestingapi.MakeCohort("cycle-a").Parent("cycle-b").Obj()
			behavioral.MustCreate(ctx, k8sClient, cohortA)
			cohortB = utiltestingapi.MakeCohort("cycle-b").Parent("cycle-a").Obj()
			behavioral.MustCreate(ctx, k8sClient, cohortB)
		})

		ginkgo.By("checking that both replicas deactivate the ClusterQueue", func() {
			gomega.Expect(follower.elected()).To(gomega.BeFalse())
			for _, r := range []*replica{follower, leader} {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(r.cache.ClusterQueueActive(kueue.ClusterQueueReference(cq.Name))).To(gomega.BeFalse())
				}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())
			}
		})

		ginkgo.By("breaking the cycle", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cohortB), cohortB)).To(gomega.Succeed())
				cohortB.Spec.ParentName = ""
				g.Expect(k8sClient.Update(ctx, cohortB)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("checking that both replicas reactivate the ClusterQueue", func() {
			gomega.Expect(follower.elected()).To(gomega.BeFalse())
			for _, r := range []*replica{follower, leader} {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(r.cache.ClusterQueueActive(kueue.ClusterQueueReference(cq.Name))).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())
			}
		})
	})
})

var _ = ginkgo.Describe("PreemptionLimit on a follower", func() {
	var (
		leader, follower *replica
		limit            *kueuealpha.PreemptionLimit
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ConfigurablePreemptions, true)
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ConfigurablePreemptionLimits, true)
		leader = startReplica("first", "kueue-failover-limit-test", withPreemptionLimits(time.Second))
		ginkgo.DeferCleanup(leader.stop)
		gomega.Eventually(leader.elected, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.BeTrue())
		follower = startReplica("second", "kueue-failover-limit-test", withPreemptionLimits(time.Second))
		ginkgo.DeferCleanup(follower.stop)
	})

	ginkgo.AfterEach(func() {
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, limit, true)
	})

	// The scheduler of a new leader limits preemptions only for the
	// PreemptionLimits that are in its tracker. A follower has to fill the
	// tracker before it is elected, and only the leader reports the status.
	ginkgo.It("should track a PreemptionLimit before the takeover and report its status after it", func() {
		limitRef := policy.PreemptionLimitReference("failover-limit")
		limit = utiltestingalpha.MakePreemptionLimit(string(limitRef), kueuealpha.GlobalLimitAggregation).
			Limit(1).
			WindowSeconds(3600).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, limit)

		ginkgo.By("tracking the PreemptionLimit on the follower", func() {
			gomega.Expect(follower.elected()).To(gomega.BeFalse())
			// Counts is nil for a PreemptionLimit that is not tracked.
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(follower.limits.Counts(time.Now(), limitRef)).NotTo(gomega.BeNil())
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())
			gomega.Expect(follower.elected()).To(gomega.BeFalse())
		})

		ginkgo.By("reporting the status from the leader", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				got := &kueuealpha.PreemptionLimit{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(limit), got)).To(gomega.Succeed())
				g.Expect(got.Status.Window).NotTo(gomega.BeNil())
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("reporting the status from the new leader after the takeover", func() {
			// stop returns once the first leader has exited, so it cannot update the
			// status any more and a newer update has to come from the new leader.
			leader.stop()
			stopped := &kueuealpha.PreemptionLimit{}
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(limit), stopped)).To(gomega.Succeed())
			gomega.Expect(stopped.Status.Window).NotTo(gomega.BeNil())

			gomega.Eventually(follower.elected, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.BeTrue())
			gomega.Expect(follower.limits.Counts(time.Now(), limitRef)).NotTo(gomega.BeNil())
			gomega.Eventually(func(g gomega.Gomega) {
				got := &kueuealpha.PreemptionLimit{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(limit), got)).To(gomega.Succeed())
				g.Expect(got.Status.Window).NotTo(gomega.BeNil())
				g.Expect(got.Status.Window.LastUpdateTime.Time).To(gomega.BeTemporally(">", stopped.Status.Window.LastUpdateTime.Time))
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})
})
