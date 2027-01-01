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
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/capacitybuffer/autoscaling.x-k8s.io/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/capacitybuffer"
	"sigs.k8s.io/kueue/pkg/features"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("CapacityBuffer with the CapacityBuffer API installed after startup", ginkgo.Label("controller:capacitybuffer", "area:admissionchecks", "feature:capacitybuffer"), func() {
	ginkgo.It("Should set up the capacity buffer controller once the CapacityBuffer CRD is installed", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.CapacityBufferACC, true)

		// A dedicated control plane without the autoscaler CRDs, so that the
		// CapacityBuffer CRD can be installed while the manager runs.
		lateFwk := &framework.Framework{WebhookPath: behavioral.WebhookPath}
		lateCfg := lateFwk.Init()
		ginkgo.DeferCleanup(lateFwk.Teardown)
		ctx, k8sClient := lateFwk.SetupClient(lateCfg)
		lateFwk.StartManager(ctx, lateCfg, managerSetup)
		ginkgo.DeferCleanup(lateFwk.StopManager, ctx)

		ns := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "capacity-buffer-late-api-")
		cbc := &kueuealpha.CapacityBufferConfig{
			Name: "cb-config",
			Spec: kueuealpha.CapacityBufferConfigSpec{ManagedResources: []corev1.ResourceName{corev1.ResourceCPU}},
		}
		ac := utiltestingapi.MakeAdmissionCheck("ac-capacity-buffer").
			ControllerName(kueuealpha.CapacityBufferControllerName).
			Parameters(kueuealpha.SchemeGroupVersion.Group, "CapacityBufferConfig", cbc.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, ac)
		rf := utiltestingapi.MakeResourceFlavor("rf").Obj()
		behavioral.MustCreate(ctx, k8sClient, rf)
		cq := utiltestingapi.MakeClusterQueue("cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf.Name).Resource(corev1.ResourceCPU, "5").Obj()).
			AdmissionChecks(kueue.AdmissionCheckReference(ac.Name)).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)
		lq := utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)

		ginkgo.By("Checking that the admission check is not active while the API is not served", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				got := &kueue.AdmissionCheck{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ac), got)).To(gomega.Succeed())
				g.Expect(apimeta.FindStatusCondition(got.Status.Conditions, kueue.AdmissionCheckActive)).To(gomega.BeNil())
			}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the Ungater removes the CapacityBuffer gate while the API is not served", func() {
			pod := testingpod.MakePod("gated-before", ns.Name).Gate(kueuealpha.CapacityBufferSchedulingGate).Obj()
			behavioral.MustCreate(ctx, k8sClient, pod)
			gomega.Eventually(func(g gomega.Gomega) {
				got := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), got)).To(gomega.Succeed())
				g.Expect(utilpod.HasGate(got, kueuealpha.CapacityBufferSchedulingGate)).To(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Installing the CapacityBuffer CRD", func() {
			_, err := envtest.InstallCRDs(lateCfg, envtest.CRDInstallOptions{
				Paths:              []string{filepath.Join(behavioral.AutoscalerCrds, "autoscaling.x-k8s.io_capacitybuffers.yaml")},
				ErrorIfPathMissing: true,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.By("Checking that the controller marks the admission check inactive while its config is missing", func() {
			// The controller finds the API on its next poll, which backs off to a few tens of seconds.
			gomega.Eventually(func(g gomega.Gomega) {
				readAc := &kueue.AdmissionCheck{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ac), readAc)).To(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionFalse(readAc.Status.Conditions, kueue.AdmissionCheckActive)).To(gomega.BeTrue())
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Creating the config after the controller set up its indexes", func() {
			behavioral.MustCreate(ctx, k8sClient, cbc)
		})

		ginkgo.By("Checking that the admission check and the queues become active", func() {
			behavioral.ExpectAdmissionChecksToBeActive(ctx, k8sClient, ac)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)
			behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
		})

		ginkgo.By("Checking that the Ungater keeps the CapacityBuffer gate once the controller runs", func() {
			pod := testingpod.MakePod("gated-after", ns.Name).Gate(kueuealpha.CapacityBufferSchedulingGate).Obj()
			behavioral.MustCreate(ctx, k8sClient, pod)
			gomega.Consistently(func(g gomega.Gomega) {
				got := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), got)).To(gomega.Succeed())
				g.Expect(utilpod.HasGate(got, kueuealpha.CapacityBufferSchedulingGate)).To(gomega.BeTrue())
			}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
		})

		wl := utiltestingapi.MakeWorkload("wl", ns.Name).
			Queue(kueue.LocalQueueName(lq.Name)).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Image("image").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)

		ginkgo.By("Setting the quota reservation to the workload", func() {
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wl), utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1").
					Count(1).
					Obj()).
				Obj())
		})

		ginkgo.By("Checking that the CapacityBuffer is created", func() {
			key := types.NamespacedName{
				Namespace: ns.Name,
				Name:      capacitybuffer.CapacityBufferName(wl.Name, kueue.AdmissionCheckReference(ac.Name), kueue.DefaultPodSetName),
			}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, key, &autoscaling.CapacityBuffer{})).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})
