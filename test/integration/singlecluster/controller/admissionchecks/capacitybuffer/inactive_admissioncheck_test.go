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

package capacitybuffer

import (
	"context"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/capacitybuffer"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/scheduler"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/webhooks"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

// gateDisabledSetup starts what Kueue runs with the CapacityBufferACC feature
// gate disabled: the core controllers, the scheduler, and the reconciler that
// marks the CapacityBuffer AdmissionChecks inactive.
func gateDisabledSetup(ctx context.Context, mgr manager.Manager) {
	ginkgo.GinkgoHelper()
	err := indexer.Setup(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	failedWebhook, err := webhooks.Setup(mgr, nil)
	gomega.Expect(err).ToNot(gomega.HaveOccurred(), "webhook", failedWebhook)

	controllersCfg := &config.Configuration{}
	mgr.GetScheme().Default(controllersCfg)

	cCache := schdcache.New(mgr.GetClient())
	preemptionExpectations := preemptexpectations.New()
	queues := integration.NewManager(ctx, mgr.GetClient(), cCache, qcache.WithPreemptionExpectations(preemptionExpectations))

	failedCtrl, err := core.SetupControllers(
		mgr,
		queues,
		cCache,
		controllersCfg,
		core.SetupControllersOpts{PreemptionExpectations: preemptionExpectations},
	)
	gomega.Expect(err).ToNot(gomega.HaveOccurred(), "controller", failedCtrl)

	err = capacitybuffer.SetupInactiveAdmissionCheckReconciler(mgr, nil)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	sched := scheduler.New(
		queues,
		cCache,
		mgr.GetClient(),
		mgr.GetEventRecorder(constants.AdmissionName),
		scheduler.WithPreemptionExpectations(preemptionExpectations),
	)
	err = mgr.Add(sched)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
}

// gateEnabledSetup starts the CapacityBuffer controller, as Kueue does with the
// CapacityBufferACC feature gate enabled, and calls the setup of the reconciler
// that marks the checks inactive, which Kueue calls regardless of the gate.
func gateEnabledSetup(ctx context.Context, mgr manager.Manager) {
	ginkgo.GinkgoHelper()
	managerSetup(ctx, mgr)

	err := capacitybuffer.SetupInactiveAdmissionCheckReconciler(mgr, nil)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
}

var _ = ginkgo.Describe("CapacityBuffer inactive admission check reconciler", ginkgo.Label("controller:capacitybuffer", "area:admissionchecks", "feature:capacitybuffer"), func() {
	ginkgo.When("The CapacityBufferACC feature gate is disabled", func() {
		var (
			ns *corev1.Namespace
			ac *kueue.AdmissionCheck
			rf *kueue.ResourceFlavor
			cq *kueue.ClusterQueue
			lq *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.CapacityBufferACC, false)

			// The CapacityBuffer controller set the check active before the gate was disabled.
			ac = utiltestingapi.MakeAdmissionCheck("ac-capacity-buffer").
				ControllerName(kueuealpha.CapacityBufferControllerName).
				Parameters(kueuealpha.SchemeGroupVersion.Group, "CapacityBufferConfig", "cb-config").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, ac)
			behavioral.SetAdmissionCheckActive(ctx, k8sClient, ac, metav1.ConditionTrue)

			fwk.StartManagerForSpec(ctx, cfg, gateDisabledSetup)

			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "capacity-buffer-gate-disabled-")
			rf = utiltestingapi.MakeResourceFlavor("default-flavor").Obj()
			behavioral.MustCreate(ctx, k8sClient, rf)
			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf.Name).Resource(corev1.ResourceCPU, "1").Obj()).
				AdmissionChecks(kueue.AdmissionCheckReference(ac.Name)).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac, true)
		})

		ginkgo.It("Should mark an active admission check inactive so that its ClusterQueue admits no workloads", func() {
			ginkgo.By("Checking that the admission check is inactive", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					got := &kueue.AdmissionCheck{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ac), got)).To(gomega.Succeed())
					g.Expect(got.Status.Conditions).To(gomega.BeComparableTo([]metav1.Condition{{
						Type:    kueue.AdmissionCheckActive,
						Status:  metav1.ConditionFalse,
						Reason:  "FeatureGateDisabled",
						Message: "The CapacityBufferACC feature gate is disabled",
					}}, behavioral.IgnoreConditionTimestampsAndObservedGeneration))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that the ClusterQueue is inactive", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					got := &kueue.ClusterQueue{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), got)).To(gomega.Succeed())
					g.Expect(got.Status.Conditions).To(gomega.BeComparableTo([]metav1.Condition{{
						Type:    kueue.ClusterQueueActive,
						Status:  metav1.ConditionFalse,
						Reason:  "AdmissionCheckInactive",
						Message: "Can't admit new workloads: references inactive AdmissionCheck(s): ac-capacity-buffer.",
					}}, behavioral.IgnoreConditionTimestampsAndObservedGeneration))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").
				Obj()
			ginkgo.By("Creating a workload", func() {
				behavioral.MustCreate(ctx, k8sClient, wl)
			})

			ginkgo.By("Checking that the workload does not reserve quota", func() {
				behavioral.ExpectWorkloadsToBeFrozen(ctx, k8sClient, cq.Name, wl)
				gomega.Consistently(func(g gomega.Gomega) {
					got := &kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), got)).To(gomega.Succeed())
					g.Expect(workload.HasQuotaReservation(got)).To(gomega.BeFalse())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("The CapacityBufferACC feature gate is enabled", func() {
		var (
			cbc *kueuealpha.CapacityBufferConfig
			ac  *kueue.AdmissionCheck
		)

		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.CapacityBufferACC, true)
			fwk.StartManagerForSpec(ctx, cfg, gateEnabledSetup)

			cbc = &kueuealpha.CapacityBufferConfig{Name: "cb-config"}
			behavioral.MustCreate(ctx, k8sClient, cbc)
			ac = utiltestingapi.MakeAdmissionCheck("ac-capacity-buffer").
				ControllerName(kueuealpha.CapacityBufferControllerName).
				Parameters(kueuealpha.SchemeGroupVersion.Group, "CapacityBufferConfig", cbc.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, ac)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cbc, true)
		})

		ginkgo.It("Should leave the admission check active", func() {
			behavioral.ExpectAdmissionChecksToBeActive(ctx, k8sClient, ac)
			gomega.Consistently(func(g gomega.Gomega) {
				got := &kueue.AdmissionCheck{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ac), got)).To(gomega.Succeed())
				g.Expect(got.Status.Conditions).To(gomega.BeComparableTo([]metav1.Condition{{
					Type:    kueue.AdmissionCheckActive,
					Status:  metav1.ConditionTrue,
					Reason:  "Active",
					Message: "The admission check is active",
				}}, behavioral.IgnoreConditionTimestampsAndObservedGeneration))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})
})
