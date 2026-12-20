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

package integration

import (
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/cmd/experimental/kueue-priority-booster/pkg/config"
	boostctrl "sigs.k8s.io/kueue/cmd/experimental/kueue-priority-booster/pkg/controller"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("PriorityBoostReconciler envtest with RoundRobin ordering", ginkgo.Serial, ginkgo.Ordered, func() {
	var (
		ns                *corev1.Namespace
		wl                *kueue.Workload
		previousYieldTime metav1.Time
	)

	ginkgo.BeforeAll(func() {
		fwk.StartManager(ctx, cfg, managerSetupWithOptions(boostctrl.WithOrdering(config.RoundRobin)))
	})

	ginkgo.AfterAll(func() {
		fwk.StopManager(ctx)
	})

	ginkgo.BeforeEach(func() {
		ns = &corev1.Namespace{
			GenerateName: "round-robin-",
		}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())

		previousYieldTime = metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
		wl = utiltestingapi.MakeWorkload("wl", ns.Name).
			Request(corev1.ResourceCPU, "1").
			YieldTime(previousYieldTime.Time).
			Obj()
		gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())
	})

	ginkgo.AfterEach(func() {
		if ns != nil {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			ns = nil
		}
	})

	ginkgo.Context("with the negative boost after the interval", func() {
		ginkgo.BeforeEach(func() {
			ginkgo.By("admitting the workload before the interval", func() {
				admittedAt := time.Now().Add(-integrationTimeSharingWindow - 10*time.Second)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					workload.SetQuotaReservation(wl, utiltestingapi.MakeAdmission("cq").Obj(), testingclock.NewFakeClock(admittedAt))
					workload.SyncAdmittedCondition(wl, admittedAt)
					g.Expect(k8sClient.Status().Update(ctx, wl)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("waiting for the negative boost after the interval", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					g.Expect(wl.Spec.PriorityBoost).To(gomega.HaveValue(gomega.Equal(-integrationNegativeBoost)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("sets the requeue time as the yield time when the workload preempted after its interval returns to the queue", func() {
			requeuedAt := time.Now().Truncate(time.Second)

			ginkgo.By("preempting the workload and releasing its quota", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					workload.SetEvictedCondition(wl, requeuedAt.Add(-30*time.Second), kueue.WorkloadEvictedByPreemption, "Preempted by test")
					workload.ReleaseQuotaAfterEviction(wl, apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted), true, requeuedAt)
					g.Expect(k8sClient.Status().Update(ctx, wl)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking that the booster removes the negative boost and writes the yield time", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					g.Expect(wl.Spec.PriorityBoost).To(gomega.BeNil())
					g.Expect(wl.Spec.YieldTime).NotTo(gomega.BeNil())
					g.Expect(wl.Spec.YieldTime.Time).To(gomega.BeTemporally("==", requeuedAt))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("keeps the yield time when Kueue reserves quota again before the booster removes the negative boost", func() {
			ginkgo.By("preempting the workload and reserving quota again in one update", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					now := time.Now()
					workload.SetEvictedCondition(wl, now, kueue.WorkloadEvictedByPreemption, "Preempted by test")
					workload.ReleaseQuotaAfterEviction(wl, apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted), true, now)
					workload.SetQuotaReservation(wl, utiltestingapi.MakeAdmission("cq").Obj(), testingclock.NewFakeClock(now))
					workload.SyncAdmittedCondition(wl, now)
					g.Expect(k8sClient.Status().Update(ctx, wl)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking that the booster removes the negative boost and keeps the yield time", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					g.Expect(wl.Spec.PriorityBoost).To(gomega.BeNil())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					g.Expect(wl.Spec.YieldTime).NotTo(gomega.BeNil())
					g.Expect(wl.Spec.YieldTime.Time).To(gomega.BeTemporally("==", previousYieldTime.Time))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})
	})
})
