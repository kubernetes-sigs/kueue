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
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	utiltestingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("Root Cohort Fair Sharing", ginkgo.Label("feature:fairsharing"), func() {
	var (
		root   *kueue.Cohort
		child  *kueue.Cohort
		empty  *kueue.Cohort
		other  *kueue.Cohort
		flavor *kueue.ResourceFlavor
		cq     *kueue.ClusterQueue
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.RootCohortFairSharing, true)

		ginkgo.By("Enabling two independent roots while the global default remains disabled")
		root = utiltestingapi.MakeCohort("local-fs-root").FairSharingEnabled(true).Obj()
		behavioral.MustCreate(ctx, k8sClient, root)
		child = utiltestingapi.MakeCohort("local-fs-child").Parent("local-fs-root").Obj()
		behavioral.MustCreate(ctx, k8sClient, child)
		empty = utiltestingapi.MakeCohort("local-fs-empty").Parent("local-fs-root").Obj()
		behavioral.MustCreate(ctx, k8sClient, empty)
		other = utiltestingapi.MakeCohort("local-fs-other").FairSharingEnabled(true).Obj()
		behavioral.MustCreate(ctx, k8sClient, other)
		flavor = utiltestingapi.MakeResourceFlavor("local-fs-default").Obj()
		behavioral.MustCreate(ctx, k8sClient, flavor)
		cq = utiltestingapi.MakeClusterQueue("local-fs-cq").
			Cohort("local-fs-child").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).Resource("cpu", "1").Obj()).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

		ginkgo.By("Waiting for the enabled policy to reach descendant status and Cohort metrics")
		gomega.Eventually(func(g gomega.Gomega) {
			for _, cohort := range []*kueue.Cohort{root, child, empty} {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cohort), cohort)).To(gomega.Succeed())
				g.Expect(cohort.Status.FairSharing).To(gomega.BeComparableTo(&kueue.FairSharingStatus{}))
				g.Expect(utiltestingmetrics.CollectFilteredGaugeVec(metrics.CohortWeightedShare, map[string]string{"cohort": cohort.Name})).To(gomega.HaveLen(1))
			}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
			g.Expect(cq.Status.FairSharing).To(gomega.BeComparableTo(&kueue.FairSharingStatus{}))
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), other)).To(gomega.Succeed())
			g.Expect(other.Status.FairSharing).To(gomega.BeComparableTo(&kueue.FairSharingStatus{}))
			g.Expect(utiltestingmetrics.CollectFilteredGaugeVec(metrics.CohortWeightedShare, map[string]string{"cohort": other.Name})).To(gomega.HaveLen(1))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.AfterEach(func() {
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, empty, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, child, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, root, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, other, true)
	})

	ginkgo.It("should clear descendant status and existing Cohort metrics when the root is explicitly disabled", func() {
		ginkgo.By("Changing the enabled root to Disabled")
		before := root.DeepCopy()
		*root.Spec.FairSharing.Mode = kueue.CohortFairSharingDisabled
		gomega.Expect(k8sClient.Patch(ctx, root, client.MergeFrom(before))).To(gomega.Succeed())

		ginkgo.By("Observing cleanup in the changed tree while the unrelated root remains enabled")
		gomega.Eventually(func(g gomega.Gomega) {
			for _, cohort := range []*kueue.Cohort{root, child, empty} {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cohort), cohort)).To(gomega.Succeed())
				g.Expect(cohort.Status.FairSharing).To(gomega.BeNil(), "Cohort %s", cohort.Name)
				g.Expect(utiltestingmetrics.CollectFilteredGaugeVec(metrics.CohortWeightedShare, map[string]string{"cohort": cohort.Name})).To(gomega.BeEmpty())
			}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
			g.Expect(cq.Status.FairSharing).To(gomega.BeNil())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), other)).To(gomega.Succeed())
			g.Expect(other.Status.FairSharing).To(gomega.BeComparableTo(&kueue.FairSharingStatus{}))
			g.Expect(utiltestingmetrics.CollectFilteredGaugeVec(metrics.CohortWeightedShare, map[string]string{"cohort": other.Name})).To(gomega.HaveLen(1))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should restore the disabled global default when the Enabled override is removed", func() {
		ginkgo.By("Removing the Enabled override without replacing it with Disabled")
		before := root.DeepCopy()
		root.Spec.FairSharing.Mode = nil
		gomega.Expect(k8sClient.Patch(ctx, root, client.MergeFrom(before))).To(gomega.Succeed())

		ginkgo.By("Observing inherited global behavior and cleanup while the unrelated root remains enabled")
		gomega.Eventually(func(g gomega.Gomega) {
			for _, cohort := range []*kueue.Cohort{root, child, empty} {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cohort), cohort)).To(gomega.Succeed())
				g.Expect(cohort.Status.FairSharing).To(gomega.BeNil(), "Cohort %s", cohort.Name)
				g.Expect(utiltestingmetrics.CollectFilteredGaugeVec(metrics.CohortWeightedShare, map[string]string{"cohort": cohort.Name})).To(gomega.BeEmpty())
			}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
			g.Expect(cq.Status.FairSharing).To(gomega.BeNil())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), other)).To(gomega.Succeed())
			g.Expect(other.Status.FairSharing).To(gomega.BeComparableTo(&kueue.FairSharingStatus{}))
			g.Expect(utiltestingmetrics.CollectFilteredGaugeVec(metrics.CohortWeightedShare, map[string]string{"cohort": other.Name})).To(gomega.HaveLen(1))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should clear empty descendant status and metrics when the root is deleted", func() {
		ginkgo.By("Deleting the Enabled root and falling back to the global default")
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, root, true)

		gomega.Eventually(func(g gomega.Gomega) {
			for _, cohort := range []*kueue.Cohort{child, empty} {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cohort), cohort)).To(gomega.Succeed())
				g.Expect(cohort.Status.FairSharing).To(gomega.BeNil(), "Cohort %s", cohort.Name)
				g.Expect(utiltestingmetrics.CollectFilteredGaugeVec(metrics.CohortWeightedShare, map[string]string{"cohort": cohort.Name})).To(gomega.BeEmpty())
			}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
			g.Expect(cq.Status.FairSharing).To(gomega.BeNil())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), other)).To(gomega.Succeed())
			g.Expect(other.Status.FairSharing).To(gomega.BeComparableTo(&kueue.FairSharingStatus{}))
			g.Expect(utiltestingmetrics.CollectFilteredGaugeVec(metrics.CohortWeightedShare, map[string]string{"cohort": other.Name})).To(gomega.HaveLen(1))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should refresh empty descendants when their root moves under a Disabled root", func() {
		disabled := utiltestingapi.MakeCohort("local-fs-disabled").FairSharingEnabled(false).Obj()
		behavioral.MustCreate(ctx, k8sClient, disabled)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, disabled, true)
		})

		ginkgo.By("Removing the root override while moving the whole subtree")
		before := root.DeepCopy()
		root.Spec.ParentName = kueue.CohortReference(disabled.Name)
		root.Spec.FairSharing.Mode = nil
		gomega.Expect(k8sClient.Patch(ctx, root, client.MergeFrom(before))).To(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			for _, cohort := range []*kueue.Cohort{root, child, empty} {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cohort), cohort)).To(gomega.Succeed())
				g.Expect(cohort.Status.FairSharing).To(gomega.BeNil(), "Cohort %s", cohort.Name)
				g.Expect(utiltestingmetrics.CollectFilteredGaugeVec(metrics.CohortWeightedShare, map[string]string{"cohort": cohort.Name})).To(gomega.BeEmpty())
			}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
			g.Expect(cq.Status.FairSharing).To(gomega.BeNil())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), other)).To(gomega.Succeed())
			g.Expect(other.Status.FairSharing).To(gomega.BeComparableTo(&kueue.FairSharingStatus{}))
			g.Expect(utiltestingmetrics.CollectFilteredGaugeVec(metrics.CohortWeightedShare, map[string]string{"cohort": other.Name})).To(gomega.HaveLen(1))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
})
