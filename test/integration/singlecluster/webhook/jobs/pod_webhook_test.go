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

package jobs

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobcontroller "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	podcontroller "sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/util/kubeversion"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/test/util/behavioral"
	behavioralintegration "sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("Pod Webhook", func() {
	var ns *corev1.Namespace

	ginkgo.When("with manageJobsWithoutQueueName disabled", func() {
		ginkgo.BeforeEach(func() {
			discoveryClient, err := discovery.NewDiscoveryClientForConfig(cfg)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			serverVersionFetcher = kubeversion.NewServerVersionFetcher(discoveryClient)
			err = serverVersionFetcher.FetchServerVersion()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nsSelector := &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      corev1.LabelMetadataName,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   []string{"kube-system", "kueue-system"},
					},
				},
			}
			mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			fwk.StartManagerForSpec(ctx, cfg, managerSetup(
				podcontroller.SetupWebhook,
				jobframework.WithManageJobsWithoutQueueName(false),
				jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
				jobframework.WithKubeServerVersion(serverVersionFetcher),
			))
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "pod-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		})

		ginkgo.When("The queue-name label is set", func() {
			var (
				pod       *corev1.Pod
				lookupKey types.NamespacedName
			)

			ginkgo.BeforeEach(func() {
				pod = testingpod.MakePod("pod-with-queue-name", ns.Name).Queue("user-queue").Obj()
				lookupKey = types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}
			})

			ginkgo.It("Should inject scheduling gate, 'managed' label and finalizer into created pod", func() {
				behavioral.MustCreate(ctx, k8sClient, pod)

				createdPod := &corev1.Pod{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdPod.Spec.SchedulingGates).To(
					gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
					"Pod should have scheduling gate",
				)

				gomega.Expect(createdPod.Labels).To(
					gomega.HaveKeyWithValue(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue),
					"Pod should have the label",
				)

				gomega.Expect(createdPod.Finalizers).To(gomega.ContainElement(constants.ManagedByKueueLabelKey),
					"Pod should have finalizer set")
			})

			ginkgo.It("Should skip a Pod created in the forbidden 'kube-system' namespace", func() {
				pod.Namespace = "kube-system"
				behavioral.MustCreate(ctx, k8sClient, pod)

				lookupKey := types.NamespacedName{Name: pod.Name, Namespace: "kube-system"}
				createdPod := &corev1.Pod{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdPod.Spec.SchedulingGates).NotTo(
					gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
					"Pod shouldn't have scheduling gate",
				)

				gomega.Expect(createdPod.Labels).NotTo(
					gomega.HaveKeyWithValue(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue),
					"Pod shouldn't have the label",
				)

				gomega.Expect(createdPod.Finalizers).NotTo(gomega.ContainElement(constants.ManagedByKueueLabelKey),
					"Pod shouldn't have finalizer set")
			})
		})

		ginkgo.When("The queue-name label is not set", func() {
			var (
				pod       *corev1.Pod
				lookupKey types.NamespacedName
			)

			ginkgo.BeforeEach(func() {
				pod = testingpod.MakePod("pod-with-queue-name", ns.Name).Obj()
				lookupKey = types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}
			})

			ginkgo.It("Should not inject scheduling gate, 'managed' label and finalizer into created pod", func() {
				behavioral.MustCreate(ctx, k8sClient, pod)

				createdPod := &corev1.Pod{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdPod.Spec.SchedulingGates).NotTo(
					gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
					"Pod shouldn't have scheduling gate",
				)

				gomega.Expect(createdPod.Labels).NotTo(
					gomega.HaveKeyWithValue(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue),
					"Pod shouldn't have the label",
				)

				gomega.Expect(createdPod.Finalizers).NotTo(gomega.ContainElement(constants.ManagedByKueueLabelKey),
					"Pod shouldn't have finalizer set")
			})
		})
	})

	ginkgo.When("the pod is owned by a job", func() {
		var parentJob *batchv1.Job

		ginkgo.BeforeEach(func() {
			discoveryClient, err := discovery.NewDiscoveryClientForConfig(cfg)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			serverVersionFetcher = kubeversion.NewServerVersionFetcher(discoveryClient)
			err = serverVersionFetcher.FetchServerVersion()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			fwk.StartManagerForSpec(ctx, cfg, managerSetup(
				// The Job webhook is set up next to the Pod one because the parent Jobs
				// created below are otherwise rejected by the mjob.kb.io webhook config.
				func(mgr ctrl.Manager, opts ...jobframework.Option) error {
					if err := podcontroller.SetupWebhook(mgr, opts...); err != nil {
						return err
					}
					return jobcontroller.SetupWebhook(mgr, opts...)
				},
				jobframework.WithManageJobsWithoutQueueName(false),
				jobframework.WithKubeServerVersion(serverVersionFetcher),
			))
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "pod-owner-")

			parentJob = testingjob.MakeJob("parent-job", ns.Name).Queue("user-queue").Obj()
			behavioral.MustCreate(ctx, k8sClient, parentJob)
			// Re-read the parent job to pick up the UID assigned by the API server.
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentJob), parentJob)).To(gomega.Succeed())
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		})

		ginkgo.It("Should manage the pod when the ownerReference UID doesn't match the parent job", func() {
			pod := testingpod.MakePod("pod-with-mismatched-owner-uid", ns.Name).
				Queue("user-queue").
				OwnerReference(parentJob.Name, batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj()
			pod.OwnerReferences[0].UID = parentJob.UID + "-mismatched"
			behavioral.MustCreate(ctx, k8sClient, pod)

			createdPod := &corev1.Pod{}
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), createdPod)).To(gomega.Succeed())

			gomega.Expect(createdPod.Spec.SchedulingGates).To(
				gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
				"Pod should have scheduling gate",
			)

			gomega.Expect(createdPod.Labels).To(
				gomega.HaveKeyWithValue(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue),
				"Pod should have the label",
			)

			gomega.Expect(createdPod.Finalizers).To(gomega.ContainElement(constants.ManagedByKueueLabelKey),
				"Pod should have finalizer set")
		})

		ginkgo.It("Should not manage the pod when the ownerReference UID matches the parent job", func() {
			pod := testingpod.MakePod("pod-with-matching-owner-uid", ns.Name).
				Queue("user-queue").
				OwnerReference(parentJob.Name, batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj()
			pod.OwnerReferences[0].UID = parentJob.UID
			behavioral.MustCreate(ctx, k8sClient, pod)

			createdPod := &corev1.Pod{}
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), createdPod)).To(gomega.Succeed())

			gomega.Expect(createdPod.Spec.SchedulingGates).NotTo(
				gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
				"Pod shouldn't have scheduling gate",
			)

			gomega.Expect(createdPod.Labels).NotTo(
				gomega.HaveKeyWithValue(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue),
				"Pod shouldn't have the label",
			)

			gomega.Expect(createdPod.Finalizers).NotTo(gomega.ContainElement(constants.ManagedByKueueLabelKey),
				"Pod shouldn't have finalizer set")
		})
	})

	ginkgo.When("with manageJobsWithoutQueueName enabled", func() {
		ginkgo.BeforeEach(func() {
			discoveryClient, err := discovery.NewDiscoveryClientForConfig(cfg)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			serverVersionFetcher = kubeversion.NewServerVersionFetcher(discoveryClient)
			err = serverVersionFetcher.FetchServerVersion()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nsSelector := &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      corev1.LabelMetadataName,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   []string{"kube-system", "kueue-system"},
					},
				},
			}
			mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			fwk.StartManagerForSpec(ctx, cfg, managerSetup(
				podcontroller.SetupWebhook,
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
				jobframework.WithKubeServerVersion(serverVersionFetcher),
			))
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "pod-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		})

		ginkgo.When("The queue-name label is not set", func() {
			var pod *corev1.Pod

			ginkgo.BeforeEach(func() {
				pod = testingpod.MakePod("pod-integration", ns.Name).Obj()
			})

			ginkgo.It("Should inject scheduling gate, 'managed' label and finalizer into created pod", func() {
				behavioral.MustCreate(ctx, k8sClient, pod)

				lookupKey := types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}
				createdPod := &corev1.Pod{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdPod.Spec.SchedulingGates).To(
					gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
					"Pod should have scheduling gate",
				)

				gomega.Expect(createdPod.Labels).To(
					gomega.HaveKeyWithValue(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue),
					"Pod should have the label",
				)

				gomega.Expect(createdPod.Finalizers).To(gomega.ContainElement(constants.ManagedByKueueLabelKey),
					"Pod should have finalizer set")
			})

			ginkgo.It("Should skip a Pod created in the forbidden 'kube-system' namespace", func() {
				pod.Namespace = "kube-system"
				behavioral.MustCreate(ctx, k8sClient, pod)

				lookupKey := types.NamespacedName{Name: pod.Name, Namespace: "kube-system"}
				createdPod := &corev1.Pod{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdPod.Spec.SchedulingGates).NotTo(
					gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
					"Pod shouldn't have scheduling gate",
				)

				gomega.Expect(createdPod.Labels).NotTo(
					gomega.HaveKeyWithValue(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue),
					"Pod shouldn't have the label",
				)

				gomega.Expect(createdPod.Finalizers).NotTo(gomega.ContainElement(constants.ManagedByKueueLabelKey),
					"Pod shouldn't have finalizer set")
			})
		})
	})

	ginkgo.When("with matchConditions matching Kueue Pod markers", func() {
		const usesKueueExpression = `(has(object.metadata.labels) && ('kueue.x-k8s.io/queue-name' in object.metadata.labels || 'kueue.x-k8s.io/managed' in object.metadata.labels || 'kueue.x-k8s.io/pod-group-name' in object.metadata.labels))` +
			` || (has(object.metadata.annotations) && ('kueue.x-k8s.io/pod-suspending-parent' in object.metadata.annotations || 'kueue.x-k8s.io/pod-group-name' in object.metadata.annotations))` +
			` || (oldObject != null && ((has(oldObject.metadata.labels) && ('kueue.x-k8s.io/queue-name' in oldObject.metadata.labels || 'kueue.x-k8s.io/managed' in oldObject.metadata.labels || 'kueue.x-k8s.io/pod-group-name' in oldObject.metadata.labels)) || (has(oldObject.metadata.annotations) && ('kueue.x-k8s.io/pod-suspending-parent' in oldObject.metadata.annotations || 'kueue.x-k8s.io/pod-group-name' in oldObject.metadata.annotations))))`

		ginkgo.BeforeEach(func() {
			discoveryClient, err := discovery.NewDiscoveryClientForConfig(cfg)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			serverVersionFetcher = kubeversion.NewServerVersionFetcher(discoveryClient)
			gomega.Expect(serverVersionFetcher.FetchServerVersion()).To(gomega.Succeed())
			nsSelector := &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      corev1.LabelMetadataName,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   []string{"kube-system", "kueue-system"},
					},
				},
			}
			mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			fwk.StartManagerForSpec(ctx, cfg, managerSetup(
				podcontroller.SetupWebhook,
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
				jobframework.WithKubeServerVersion(serverVersionFetcher),
			))
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "pod-match-")

			matchConditions := []admissionregistrationv1.MatchCondition{
				{
					Name:       "uses-kueue",
					Expression: usesKueueExpression,
				},
			}

			gomega.Eventually(func(g gomega.Gomega) {
				mwh := &admissionregistrationv1.MutatingWebhookConfiguration{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "mutating-webhook-configuration"}, mwh)).To(gomega.Succeed())
				for i := range mwh.Webhooks {
					if mwh.Webhooks[i].Name == "mpod.kb.io" {
						mwh.Webhooks[i].MatchConditions = matchConditions
					}
				}
				g.Expect(k8sClient.Update(ctx, mwh)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				vwh := &admissionregistrationv1.ValidatingWebhookConfiguration{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "validating-webhook-configuration"}, vwh)).To(gomega.Succeed())
				for i := range vwh.Webhooks {
					if vwh.Webhooks[i].Name == "vpod.kb.io" {
						vwh.Webhooks[i].MatchConditions = matchConditions
					}
				}
				g.Expect(k8sClient.Update(ctx, vwh)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.DeferCleanup(func() {
				gomega.Eventually(func(g gomega.Gomega) {
					mwh := &admissionregistrationv1.MutatingWebhookConfiguration{}
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "mutating-webhook-configuration"}, mwh)).To(gomega.Succeed())
					for i := range mwh.Webhooks {
						if mwh.Webhooks[i].Name == "mpod.kb.io" {
							mwh.Webhooks[i].MatchConditions = nil
						}
					}
					g.Expect(k8sClient.Update(ctx, mwh)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Eventually(func(g gomega.Gomega) {
					vwh := &admissionregistrationv1.ValidatingWebhookConfiguration{}
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "validating-webhook-configuration"}, vwh)).To(gomega.Succeed())
					for i := range vwh.Webhooks {
						if vwh.Webhooks[i].Name == "vpod.kb.io" {
							vwh.Webhooks[i].MatchConditions = nil
						}
					}
					g.Expect(k8sClient.Update(ctx, vwh)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Eventually(func(g gomega.Gomega) {
					mutatedProbe := testingpod.MakePod("probe-mutated", "default").Obj()
					g.Expect(k8sClient.Create(ctx, mutatedProbe, client.DryRunAll)).To(gomega.Succeed())
					g.Expect(mutatedProbe.Spec.SchedulingGates).To(
						gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
					)
					validatedProbe := testingpod.MakePod("probe-validated", "default").
						Annotation(constants.AdmissionGatedByAnnotation, "invalid gate").
						Obj()
					g.Expect(k8sClient.Create(ctx, validatedProbe, client.DryRunAll)).To(
						behavioralintegration.BeForbiddenErrorWithMessage(constants.AdmissionGatedByAnnotation),
					)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			gomega.Eventually(func(g gomega.Gomega) {
				probe := testingpod.MakePod("probe-active", "default").
					Annotation(constants.AdmissionGatedByAnnotation, "invalid gate").
					Obj()
				g.Expect(k8sClient.Create(ctx, probe, client.DryRunAll)).To(gomega.Succeed())
				g.Expect(probe.Spec.SchedulingGates).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		})

		ginkgo.It("Should skip Pods without Kueue markers even with manageJobsWithoutQueueName enabled", func() {
			pod := testingpod.MakePod("unmarked-pod", ns.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, pod)

			createdPod := &corev1.Pod{}
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), createdPod)).To(gomega.Succeed())
			gomega.Expect(createdPod.Spec.SchedulingGates).NotTo(
				gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
			)
			gomega.Expect(createdPod.Labels).NotTo(gomega.HaveKey(constants.ManagedByKueueLabelKey))
		})

		ginkgo.It("Should gate a parent-suspended Pod without queue-name and validate updates that strip parent or managed markers", func() {
			pod := testingpod.MakePod("child-pod", ns.Name).
				SuspendedByParent("statefulset").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, pod)

			createdPod := &corev1.Pod{}
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), createdPod)).To(gomega.Succeed())
			gomega.Expect(createdPod.Spec.SchedulingGates).To(
				gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
			)

			// Removing pod-suspending-parent on a Pod without queue-name still matches oldObject in vpod.kb.io.
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), createdPod)).To(gomega.Succeed())
				delete(createdPod.Annotations, podconstants.SuspendedByParentAnnotation)
				if createdPod.Labels == nil {
					createdPod.Labels = make(map[string]string)
				}
				createdPod.Labels[constants.ManagedByKueueLabelKey] = "false"
				g.Expect(k8sClient.Update(ctx, createdPod)).To(
					behavioralintegration.BeForbiddenErrorWithMessage("managed label value can only be 'true'"),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			// Once reconciled with managed=true, removing pod-suspending-parent in step 1 still leaves step 2 matched via managed.
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), createdPod)).To(gomega.Succeed())
				if createdPod.Labels == nil {
					createdPod.Labels = make(map[string]string)
				}
				createdPod.Labels[constants.ManagedByKueueLabelKey] = constants.ManagedByKueueLabelValue
				delete(createdPod.Annotations, podconstants.SuspendedByParentAnnotation)
				g.Expect(k8sClient.Update(ctx, createdPod)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), createdPod)).To(gomega.Succeed())
				createdPod.Labels[constants.ManagedByKueueLabelKey] = "false"
				g.Expect(k8sClient.Update(ctx, createdPod)).To(
					behavioralintegration.BeForbiddenErrorWithMessage("managed label value can only be 'true'"),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should validate Pods carrying only pod-group-name annotation", func() {
			pod := testingpod.MakePod("group-pod", ns.Name).
				GroupNameAnnotation("victim-group").
				GroupTotalCount("not-a-number").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, pod)).To(
				behavioralintegration.BeForbiddenErrorWithMessage("strconv.Atoi"),
			)
		})
	})
})
