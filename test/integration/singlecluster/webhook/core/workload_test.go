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

package core

import (
	"fmt"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	gomegatypes "github.com/onsi/gomega/types"
	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var ns *corev1.Namespace

const (
	workloadName    = "workload-test"
	podSetsMaxItems = jobframework.MaxPodSets
	// The AllAtOnce dispatcher nominates all clusters of a MultiKueueConfig,
	// so the two limits need to match.
	nominatedClusterNamesMaxItems = multiKueueConfigClustersMaxItems
)

var _ = ginkgo.Describe("Workload defaulting webhook", func() {
	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup)
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.Context("When creating a Workload", func() {
		ginkgo.It("Should set default podSet name", func() {
			ginkgo.By("Creating a new Workload")
			// Not using the wrappers to avoid hiding any defaulting.
			workload := kueue.Workload{
				Name: workloadName, Namespace: ns.Name,
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet("", 1).
							Containers(corev1.Container{}).
							Obj(),
					},
				},
			}
			behavioral.MustCreate(ctx, k8sClient, &workload)

			created := &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      workload.Name,
				Namespace: workload.Namespace,
			}, created)).Should(gomega.Succeed())

			gomega.Expect(created.Spec.PodSets[0].Name).Should(gomega.Equal(kueue.DefaultPodSetName))
		})

		ginkgo.It("Shouldn't set podSet name if multiple", func() {
			ginkgo.By("Creating a new Workload")
			// Not using the wrappers to avoid hiding any defaulting.
			workload := kueue.Workload{
				Name: workloadName, Namespace: ns.Name,
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet("", 1).
							Containers(corev1.Container{}).
							Obj(),
						*utiltestingapi.MakePodSet("", 1).
							Containers(corev1.Container{}).
							Obj(),
					},
				},
			}
			gomega.Expect(k8sClient.Create(ctx, &workload)).Should(utiltesting.BeInvalidError())
		})
	})
})

var _ = ginkgo.Describe("Workload validating webhook", func() {
	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup)
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})
	now := time.Now().Truncate(time.Second)

	ginkgo.Context("When creating a Workload", func() {
		ginkgo.It("Should reject directly-created grouped legacy slicing when the gate is disabled", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASGroupedPodSetSlicing, false)
			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(integration.BeForbiddenErrorWithMessage("spec.podSets[0].topologyRequest.podSetGroupName"))
		})

		ginkgo.It("Should reject directly-created grouped multi-layer slicing when the gate is disabled", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASGroupedPodSetSlicing, false)
			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyConstraints(kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 2}).
						Obj(),
				).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(integration.BeForbiddenErrorWithMessage("spec.podSets[0].topologyRequest.podSetGroupName"))
		})

		ginkgo.DescribeTable("Should have valid PodSet when creating", func(podSetsCapacity int, podSetCount int, isInvalid bool) {
			podSets := make([]kueue.PodSet, podSetsCapacity)
			for i := range podSets {
				podSets[i] = *utiltestingapi.MakePodSet(kueue.NewPodSetReference(fmt.Sprintf("ps%d", i)), podSetCount).Obj()
			}
			workload := utiltestingapi.MakeWorkload(workloadName, ns.Name).PodSets(podSets...).Obj()
			err := k8sClient.Create(ctx, workload)
			if isInvalid {
				gomega.Expect(err).Should(utiltesting.BeInvalidError())
			} else {
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
			}
		},
			ginkgo.Entry("podSets count less than 1", 0, 1, true),
			ginkgo.Entry("podSets count at the maximum", podSetsMaxItems, 1, false),
			ginkgo.Entry("podSets count more than the maximum", podSetsMaxItems+1, 1, true),
			ginkgo.Entry("valid podSet, count can be 0", 3, 0, false),
			ginkgo.Entry("valid podSet", 3, 3, false),
		)

		ginkgo.DescribeTable("Should have valid values when creating", func(w func() *kueue.Workload, matcher gomegatypes.GomegaMatcher) {
			gomega.Expect(k8sClient.Create(ctx, w())).Should(matcher)
		},
			ginkgo.Entry("valid workload",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).PodSets(
						*utiltestingapi.MakePodSet("driver", 1).Obj(),
						*utiltestingapi.MakePodSet("workers", 100).Obj(),
					).Obj()
				},
				gomega.Succeed()),
			ginkgo.Entry("invalid podSet name",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).PodSets(
						*utiltestingapi.MakePodSet("@driver", 1).Obj(),
					).Obj()
				},
				utiltesting.BeInvalidError()),
			ginkgo.Entry("invalid priorityClassRef.name",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodPriorityClassRef("invalid_class").
						Priority(0).
						Obj()
				},
				utiltesting.BeInvalidError()),
			ginkgo.Entry("invalid priorityClassRef.group",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PriorityClassRef(&kueue.PriorityClassRef{
							Group: "test",
							Kind:  kueue.PodPriorityClassKind,
							Name:  "low",
						}).
						Priority(100).
						Obj()
				},
				utiltesting.BeInvalidError()),
			ginkgo.Entry("invalid priorityClassRef.kind",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PriorityClassRef(&kueue.PriorityClassRef{
							Group: kueue.PodPriorityClassGroup,
							Kind:  "test",
							Name:  "low",
						}).
						Priority(100).
						Obj()
				},
				utiltesting.BeInvalidError()),
			ginkgo.Entry("incompatible priorityClassRef.kind (scheduling.k8s.io)",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PriorityClassRef(&kueue.PriorityClassRef{
							Group: kueue.PodPriorityClassGroup,
							Kind:  kueue.WorkloadPriorityClassKind,
							Name:  "low",
						}).
						Priority(100).
						Obj()
				},
				utiltesting.BeInvalidError()),
			ginkgo.Entry("incompatible priorityClassRef.kind (kueue.x-k8s.io)",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PriorityClassRef(&kueue.PriorityClassRef{
							Group: kueue.WorkloadPriorityClassGroup,
							Kind:  kueue.PodPriorityClassKind,
							Name:  "low",
						}).
						Priority(100).
						Obj()
				},
				utiltesting.BeInvalidError()),
			ginkgo.Entry("omitted priorityClassRef is valid",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Priority(0).Obj()
				},
				gomega.Succeed()),
			ginkgo.Entry("priority should not be nil when priorityClassRef is set",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodPriorityClassRef("priority").
						Obj()
				},
				utiltesting.BeInvalidError()),
			ginkgo.Entry("invalid queueName",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						Queue("@invalid").
						Obj()
				},
				utiltesting.BeInvalidError()),
			ginkgo.Entry("should not request num-pods resource",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet("bad", 1).
								InitContainers(
									utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
										corev1.ResourcePods: "1",
									})...,
								).
								Containers(
									utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
										corev1.ResourcePods: "1",
									})...,
								).
								Obj(),
						).
						Obj()
				},
				utiltesting.BeForbiddenError()),
			ginkgo.Entry("should not limit num-pods resource",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet("bad", 1).
								Containers(corev1.Container{
									Resources: corev1.ResourceRequirements{
										Limits: corev1.ResourceList{
											corev1.ResourcePods: resource.MustParse("1"),
										},
									},
								}).
								Obj(),
						).
						Obj()
				},
				utiltesting.BeForbiddenError()),
			ginkgo.Entry("should not allow negative resource requests",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet("bad", 1).
								Containers(
									utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
										corev1.ResourceCPU: "-1",
									})...,
								).
								Obj(),
						).
						Obj()
				},
				utiltesting.BeForbiddenError()),
			ginkgo.Entry("should not allow negative pod-level resource requests",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet("bad", 1).
								PodLevelRequest(corev1.ResourceCPU, "-1").
								Obj(),
						).
						Obj()
				},
				utiltesting.BeForbiddenError()),
			ginkgo.Entry("empty podSetUpdates should be valid since it is optional",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						AdmissionChecks(kueue.AdmissionCheckState{}).
						Obj()
				},
				gomega.Succeed()),
			ginkgo.Entry("matched names in podSetUpdates with names in podSets",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet("first", 1).Obj(),
							*utiltestingapi.MakePodSet("second", 1).Obj(),
						).
						AdmissionChecks(
							kueue.AdmissionCheckState{
								PodSetUpdates: []kueue.PodSetUpdate{
									{
										Name:        "first",
										Labels:      map[string]string{"l1": "first"},
										Annotations: map[string]string{"foo": "bar"},
										Tolerations: []corev1.Toleration{
											{
												Key:               "t1",
												Operator:          corev1.TolerationOpEqual,
												Value:             "t1v",
												Effect:            corev1.TaintEffectNoExecute,
												TolerationSeconds: new(int64(5)),
											},
										},
										NodeSelector: map[string]string{"type": "first"},
									},
									{
										Name:        "second",
										Labels:      map[string]string{"l2": "second"},
										Annotations: map[string]string{"foo": "baz"},
										Tolerations: []corev1.Toleration{
											{
												Key:               "t2",
												Operator:          corev1.TolerationOpEqual,
												Value:             "t2v",
												Effect:            corev1.TaintEffectNoExecute,
												TolerationSeconds: new(int64(10)),
											},
										},
										NodeSelector: map[string]string{"type": "second"},
									},
								},
							},
						).
						Obj()
				},
				gomega.Succeed()),
			ginkgo.Entry("invalid podSet minCount (negative)",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet("ps1", 3).SetMinimumCount(-1).Obj(),
						).
						Obj()
				},
				utiltesting.BeInvalidError()),
			ginkgo.Entry("invalid podSet minCount (too big)",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet("ps1", 3).SetMinimumCount(4).Obj(),
						).
						Obj()
				},
				utiltesting.BeInvalidError()),
			ginkgo.Entry("valid podSet minCount (zero with count zero)",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet("ps1", 0).SetMinimumCount(0).Obj(),
						).
						Obj()
				},
				gomega.Succeed()),
			ginkgo.Entry("valid podSet minCount (zero with count greater than zero)",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet("ps1", 3).SetMinimumCount(0).Obj(),
						).
						Obj()
				},
				gomega.Succeed()),
			ginkgo.Entry("too many variable count podSets",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet("ps1", 3).SetMinimumCount(2).Obj(),
							*utiltestingapi.MakePodSet("ps2", 3).SetMinimumCount(1).Obj(),
						).
						Obj()
				},
				utiltesting.BeForbiddenError()),
			ginkgo.Entry("invalid maximumExexcutionTimeSeconds",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						MaximumExecutionTimeSeconds(0).
						Obj()
				},
				utiltesting.BeInvalidError()),
			ginkgo.Entry("valid maximumExexcutionTimeSeconds",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						MaximumExecutionTimeSeconds(1).
						Obj()
				},
				gomega.Succeed()),
		)

		ginkgo.DescribeTable("Should have valid values when setting Admission", func(w func() *kueue.Workload, a *kueue.Admission, matcher gomegatypes.GomegaMatcher) {
			wl := w()
			behavioral.MustCreate(ctx, k8sClient, wl)

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				err := workloadpatching.PatchAdmissionStatus(ctx, k8sClient, wl, behavioral.RealClock, func(wl *kueue.Workload) (bool, error) {
					return workload.SetQuotaReservation(wl, a, behavioral.RealClock), nil
				})
				g.Expect(err).Should(matcher)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		},
			ginkgo.Entry("invalid clusterQueue name",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						Obj()
				},
				utiltestingapi.MakeAdmission("@invalid").Obj(),
				utiltesting.BeInvalidError()),
			ginkgo.Entry("invalid podSet name in status assignment",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						Obj()
				},
				utiltestingapi.MakeAdmission("cluster-queue", "@invalid").Obj(),
				utiltesting.BeInvalidError()),
			ginkgo.Entry("mismatched names in admission with names in podSets",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet("main2", 1).Obj(),
							*utiltestingapi.MakePodSet("main1", 1).Obj(),
						).
						Obj()
				},
				utiltestingapi.MakeAdmission("cluster-queue", "main1", "main2", "main3").Obj(),
				utiltesting.BeInvalidError()),
			ginkgo.Entry("assignment usage should be divisible by count",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
								Request(corev1.ResourceCPU, "1").
								Obj(),
						).
						Obj()
				},
				utiltestingapi.MakeAdmission("cluster-queue").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "flv", "1").
						Count(3).
						Obj()).
					Obj(),
				utiltesting.BeForbiddenError()),
			ginkgo.Entry("Pending delayedTopologyRequest",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
								Request(corev1.ResourceCPU, "1").
								Obj(),
						).
						Obj()
				},
				utiltestingapi.MakeAdmission("cluster-queue").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "flv", "3").
						Count(3).
						DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
						Obj()).
					Obj(),
				gomega.Succeed()),
			ginkgo.Entry("Ready delayedTopologyRequest",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
								Request(corev1.ResourceCPU, "1").
								Obj(),
						).
						Obj()
				},
				utiltestingapi.MakeAdmission("cluster-queue").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "flv", "3").
						Count(3).
						DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
						Obj()).
					Obj(),
				gomega.Succeed()),
			ginkgo.Entry("invalid delayedTopologyRequest",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
								Request(corev1.ResourceCPU, "1").
								Obj(),
						).
						Obj()
				},
				utiltestingapi.MakeAdmission("cluster-queue").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "flv", "3").
						Count(3).
						DelayedTopologyRequest("invalid").
						Obj()).
					Obj(),
				utiltesting.BeInvalidError()),
		)

		ginkgo.DescribeTable("Should have valid values when setting AdmissionCheckState", func(w func() *kueue.Workload, acs kueue.AdmissionCheckState) {
			wl := w()
			behavioral.MustCreate(ctx, k8sClient, wl)

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, acs, behavioral.RealClock)
				g.Expect(k8sClient.Status().Update(ctx, wl)).Should(utiltesting.BeForbiddenError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		},
			ginkgo.Entry("mismatched names in podSetUpdates with names in podSets",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet("first", 1).Obj(),
							*utiltestingapi.MakePodSet("second", 1).Obj(),
						).
						Obj()
				},
				kueue.AdmissionCheckState{
					Name:          "check",
					State:         kueue.CheckStateReady,
					PodSetUpdates: []kueue.PodSetUpdate{{Name: "first"}, {Name: "third"}}},
			),
			ginkgo.Entry("invalid label name of podSetUpdate",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						Obj()
				},
				kueue.AdmissionCheckState{
					Name:          "check",
					State:         kueue.CheckStateReady,
					PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName, Labels: map[string]string{"@abc": "foo"}}}},
			),
			ginkgo.Entry("invalid node selector name of podSetUpdate",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						Obj()
				},
				kueue.AdmissionCheckState{
					Name:          "check",
					State:         kueue.CheckStateReady,
					PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName, NodeSelector: map[string]string{"@abc": "foo"}}}},
			),
			ginkgo.Entry("invalid label value of podSetUpdate",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						Obj()
				},
				kueue.AdmissionCheckState{
					Name:          "check",
					State:         kueue.CheckStateReady,
					PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName, Labels: map[string]string{"foo": "@abc"}}}},
			),
			ginkgo.Entry("two podSetUpdates for the same PodSet",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						Obj()
				},
				kueue.AdmissionCheckState{
					Name:          "check",
					State:         kueue.CheckStateReady,
					PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName}, {Name: kueue.DefaultPodSetName}}},
			),
		)

		ginkgo.It("invalid reclaimablePods", func() {
			ginkgo.By("Creating a new Workload")
			wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			reclaimablePods := []kueue.ReclaimablePod{{Name: "ps1", Count: 4}, {Name: "ps2", Count: 1}}
			expectUpdateReclaimablePodsBeForbiddenError(client.ObjectKeyFromObject(wl), reclaimablePods)
		})
	})

	ginkgo.Context("When updating a Workload", func() {
		var (
			updatedQueueWorkload  kueue.Workload
			finalQueueWorkload    kueue.Workload
			workloadPriorityClass *kueue.WorkloadPriorityClass
			priorityClass         *schedulingv1.PriorityClass
		)
		ginkgo.BeforeEach(func() {
			workloadPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("workload-priority-class").PriorityValue(200).Obj()
			priorityClass = utiltesting.MakePriorityClass("priority-class").PriorityValue(100).Obj()
			behavioral.MustCreate(ctx, k8sClient, workloadPriorityClass)
			behavioral.MustCreate(ctx, k8sClient, priorityClass)
		})
		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			gomega.Expect(k8sClient.Delete(ctx, workloadPriorityClass)).To(gomega.Succeed())
			gomega.Expect(k8sClient.Delete(ctx, priorityClass)).To(gomega.Succeed())
		})

		ginkgo.It("Should reject a new leader joining an existing sliced group when the gate is disabled", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASGroupedPodSetSlicing, true)
			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				PodSets(
					*utiltestingapi.MakePodSet("leader", 1).
						RequiredTopologyRequest("cloud.com/block").
						Obj(),
					*utiltestingapi.MakePodSet("workers", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASGroupedPodSetSlicing, false)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				wl.Spec.PodSets[0] = *utiltestingapi.MakePodSet("leader", 1).
					RequiredTopologyRequest("cloud.com/block").
					PodSetGroup("group").
					Obj()
				g.Expect(k8sClient.Update(ctx, wl)).To(integration.BeForbiddenErrorWithMessage("spec.podSets[0].topologyRequest.podSetGroupName"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should reject adding slicing to an existing group when the gate is disabled", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASGroupedPodSetSlicing, false)
			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				updated := utiltestingapi.MakePodSet("main", 4).
					RequiredTopologyRequest("cloud.com/block").
					PodSetGroup("group").
					SliceRequiredTopologyRequest("kubernetes.io/hostname").
					SliceSizeTopologyRequest(2).
					Obj()
				wl.Spec.PodSets = []kueue.PodSet{*updated}
				g.Expect(k8sClient.Update(ctx, wl)).To(integration.BeForbiddenErrorWithMessage("spec.podSets[0].topologyRequest.podSetGroupName"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should allow member reordering, status updates and finalizer removal after disabling grouped slicing", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASGroupedPodSetSlicing, true)
			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				Finalizers(kueue.ResourceInUseFinalizerName).
				PodSets(
					*utiltestingapi.MakePodSet("leader", 1).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						Obj(),
					*utiltestingapi.MakePodSet("workers", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASGroupedPodSetSlicing, false)

			ginkgo.By("reordering the same group members after disabling the gate")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				wl.Spec.PodSets[0], wl.Spec.PodSets[1] = wl.Spec.PodSets[1], wl.Spec.PodSets[0]
				g.Expect(k8sClient.Update(ctx, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("updating status with the group members unchanged")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&wl.Status.Conditions, metav1.Condition{
					Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "Succeeded", Message: "Finished", ObservedGeneration: wl.Generation,
				})
				g.Expect(k8sClient.Status().Update(ctx, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("removing the finalizer with the group members unchanged")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				wl.Finalizers = nil
				g.Expect(k8sClient.Update(ctx, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should refuse a status update reserving quota with no admission", func() {
			wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&wl.Status.Conditions, metav1.Condition{
					Type:               kueue.WorkloadQuotaReserved,
					Status:             metav1.ConditionTrue,
					Reason:             "Admitted",
					Message:            "admitted",
					LastTransitionTime: metav1.NewTime(time.Now()),
				})
				g.Expect(k8sClient.Status().Update(ctx, wl)).Should(utiltesting.BeForbiddenError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.DescribeTable("Validate Workload on update",
			func(w func() *kueue.Workload, setQuotaReservation bool, updateWl func(newWL *kueue.Workload), matcher gomegatypes.GomegaMatcher) {
				ginkgo.By("Creating a new Workload")
				workload := w()
				behavioral.MustCreate(ctx, k8sClient, workload)
				if setQuotaReservation {
					integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(workload), utiltestingapi.MakeAdmission("cq").Obj())
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, workload)
				}
				gomega.Eventually(func(g gomega.Gomega) {
					var newWL kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workload), &newWL)).To(gomega.Succeed())
					updateWl(&newWL)
					g.Expect(k8sClient.Update(ctx, &newWL)).Should(matcher)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			},
			ginkgo.Entry("podSets should not be updated when has quota reservation: count",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
				},
				true,
				func(newWL *kueue.Workload) {
					newWL.Spec.PodSets = []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Obj()}
				},
				utiltesting.BeForbiddenError(),
			),
			ginkgo.Entry("podSets should not be updated: podSpec",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
				},
				true,
				func(newWL *kueue.Workload) {
					newWL.Spec.PodSets = []kueue.PodSet{{
						Name:  kueue.DefaultPodSetName,
						Count: 1,
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{
										Name: "c-after",
										Resources: corev1.ResourceRequirements{
											Requests: make(corev1.ResourceList),
										},
									},
								},
							},
						},
					}}
				},
				utiltesting.BeForbiddenError(),
			),
			ginkgo.Entry("queueName can be updated when not admitted",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Queue("q1").Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.QueueName = "q2"
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("queueName can be updated when admitting",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.QueueName = "q"
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("queueName should not be updated once admitted",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Queue("q1").Obj()
				},
				true,
				func(newWL *kueue.Workload) {
					newWL.Spec.QueueName = "q2"
				},
				utiltesting.BeInvalidError(),
			),
			ginkgo.Entry("queueName can be updated when admission is reset",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Queue("q1").
						ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.QueueName = "q2"
					newWL.Status = kueue.WorkloadStatus{}
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("admission can be set",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Status = kueue.WorkloadStatus{
						Admission: utiltestingapi.MakeAdmission("cluster-queue").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment("on-demand", "5", "1").Obj()).Obj(),
						Conditions: []metav1.Condition{{
							Type:               kueue.WorkloadQuotaReserved,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(time.Now()),
							Reason:             "AdmittedByTest",
							Message:            "Admitted by ClusterQueue cluster-queue",
						}},
					}
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("admission can be unset",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cluster-queue").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment("on-demand", "5", "1").Obj()).Obj(), now,
					).Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Status = kueue.WorkloadStatus{}
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("should change other fields of admissionchecks when podSetUpdates is immutable",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet("first", 1).Obj(),
							*utiltestingapi.MakePodSet("second", 1).Obj(),
						).AdmissionChecks(
						kueue.AdmissionCheckState{
							Name:          "ac1",
							Message:       "old",
							PodSetUpdates: []kueue.PodSetUpdate{{Name: "first", Labels: map[string]string{"foo": "bar"}}, {Name: "second"}},
							State:         kueue.CheckStateReady,
						}).Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Status.AdmissionChecks = []kueue.AdmissionCheckState{
						{
							Name:               "ac1",
							Message:            "new",
							LastTransitionTime: metav1.NewTime(time.Now()),
							PodSetUpdates:      []kueue.PodSetUpdate{{Name: "first", Labels: map[string]string{"foo": "bar"}}, {Name: "second"}},
							State:              kueue.CheckStateReady,
						},
					}
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("updating podSets before setting reserve quota for workload",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.PodSets = []kueue.PodSet{
						{
							Name:  kueue.DefaultPodSetName,
							Count: 1,
							Template: corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{
									Containers: []corev1.Container{
										{
											Name: "c-after",
											Resources: corev1.ResourceRequirements{
												Requests: make(corev1.ResourceList),
											},
										},
									},
								},
							},
						},
					}
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("Should forbid the change of spec.podSet",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
				},
				true,
				func(newWL *kueue.Workload) {
					newWL.Spec.PodSets[0].Count = 10
				},
				utiltesting.BeForbiddenError(),
			),
			ginkgo.Entry("reclaimable pod count can go to 0 if the job is suspended",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodSets(
							*utiltestingapi.MakePodSet("ps1", 3).Obj(),
							*utiltestingapi.MakePodSet("ps2", 3).Obj(),
						).
						ReserveQuotaAt(
							utiltestingapi.MakeAdmission("cluster-queue").
								PodSets(kueue.PodSetAssignment{Name: "ps1"}, kueue.PodSetAssignment{Name: "ps2"}).
								Obj(), now,
						).
						ReclaimablePods(
							kueue.ReclaimablePod{Name: "ps1", Count: 2},
							kueue.ReclaimablePod{Name: "ps2", Count: 1},
						).
						Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Status.AdmissionChecks = []kueue.AdmissionCheckState{
						{
							PodSetUpdates: []kueue.PodSetUpdate{{Name: "ps1"}, {Name: "ps2"}},
							State:         kueue.CheckStateReady,
						},
					}
					newWL.Status.ReclaimablePods = []kueue.ReclaimablePod{
						{Name: "ps1", Count: 0},
						{Name: "ps2", Count: 1},
					}
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("can add maximum execution time when not admitted",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.MaximumExecutionTimeSeconds = new(int32(1))
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("can update maximum execution time when not admitted",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						MaximumExecutionTimeSeconds(1).
						Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					*newWL.Spec.MaximumExecutionTimeSeconds = 2
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("cannot add maximum execution time when admitted",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
				},
				true,
				func(newWL *kueue.Workload) {
					newWL.Spec.MaximumExecutionTimeSeconds = new(int32(1))
				},
				utiltesting.BeInvalidError(),
			),
			ginkgo.Entry("cannot update maximum execution time when admitted",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						MaximumExecutionTimeSeconds(1).
						Obj()
				},
				true,
				func(newWL *kueue.Workload) {
					*newWL.Spec.MaximumExecutionTimeSeconds = 2
				},
				utiltesting.BeInvalidError(),
			),
			ginkgo.Entry("Should allow to change priority when QuotaReserved=false",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.Priority = new(int32(10))
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("Should allow to change priority when QuotaReserved=true",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.Priority = new(int32(10))
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("Should allow to change priority with priorityClassRef when QuotaReserved=false",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						Priority(0).
						PodPriorityClassRef("low").
						Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.Priority = new(int32(10))
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("Should allow to change priority with priorityClassRef when QuotaReserved=true",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						Priority(0).
						PodPriorityClassRef("low").
						Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.Priority = new(int32(10))
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("can set workload priorityClassRef when QuotaReserved=false",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.PriorityClassRef = kueue.NewWorkloadPriorityClassRef("low")
					newWL.Spec.Priority = new(int32(100))
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("can't set workload priority class when QuotaReserved=true",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
				},
				true,
				func(newWL *kueue.Workload) {
					newWL.Spec.PriorityClassRef = kueue.NewWorkloadPriorityClassRef("low")
					newWL.Spec.Priority = new(int32(100))
				},
				utiltesting.BeInvalidError(),
			),
			ginkgo.Entry("can update workload priority class when QuotaReserved=false",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						WorkloadPriorityClassRef("high").
						Priority(1000).
						Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.PriorityClassRef.Name = "low"
					newWL.Spec.Priority = new(int32(100))
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("can update workload priority class when QuotaReserved=true",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						WorkloadPriorityClassRef("high").
						Priority(1000).
						Obj()
				},
				true,
				func(newWL *kueue.Workload) {
					newWL.Spec.PriorityClassRef.Name = "low"
					newWL.Spec.Priority = new(int32(100))
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("can delete workload priority class when QuotaReserved=false",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						WorkloadPriorityClassRef("high").
						Priority(1000).
						Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.PriorityClassRef = nil
					newWL.Spec.Priority = nil
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("can't delete workload priority class when quota reserved when QuotaReserved=true",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						WorkloadPriorityClassRef("high").
						Priority(1000).
						Obj()
				},
				true,
				func(newWL *kueue.Workload) {
					newWL.Spec.PriorityClassRef = nil
					newWL.Spec.Priority = nil
				},
				utiltesting.BeInvalidError(),
			),
			ginkgo.Entry("can set pod priority class QuotaReserved=false",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.PriorityClassRef = kueue.NewPodPriorityClassRef("low")
					newWL.Spec.Priority = new(int32(100))
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("can't set pod priority class when QuotaReserved=true",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
				},
				true,
				func(newWL *kueue.Workload) {
					newWL.Spec.PriorityClassRef = kueue.NewPodPriorityClassRef("low")
					newWL.Spec.Priority = new(int32(100))
				},
				utiltesting.BeInvalidError(),
			),
			ginkgo.Entry("can update pod priority class when QuotaReserved=false",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodPriorityClassRef("high").
						Priority(1000).
						Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.PriorityClassRef.Name = "low"
					newWL.Spec.Priority = new(int32(100))
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("can't update pod priority class when QuotaReserved=true",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodPriorityClassRef("high").
						Priority(1000).
						Obj()
				},
				true,
				func(newWL *kueue.Workload) {
					newWL.Spec.PriorityClassRef.Name = "low"
					newWL.Spec.Priority = new(int32(100))
				},
				utiltesting.BeInvalidError(),
			),
			ginkgo.Entry("can delete pod priority class when QuotaReserved=false",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodPriorityClassRef("high").
						Priority(1000).
						Obj()
				},
				false,
				func(newWL *kueue.Workload) {
					newWL.Spec.PriorityClassRef = nil
					newWL.Spec.Priority = nil
				},
				gomega.Succeed(),
			),
			ginkgo.Entry("can't delete pod priority class when QuotaReserved=true",
				func() *kueue.Workload {
					return utiltestingapi.MakeWorkload(workloadName, ns.Name).
						PodPriorityClassRef("high").
						Priority(1000).
						Obj()
				},
				true,
				func(newWL *kueue.Workload) {
					newWL.Spec.PriorityClassRef = nil
					newWL.Spec.Priority = nil
				},
				utiltesting.BeInvalidError(),
			),
		)

		ginkgo.It("Should forbid the change of spec.queueName of an admitted workload", func() {
			ginkgo.By("Creating and admitting a new Workload")
			workload := utiltestingapi.MakeWorkload(workloadName, ns.Name).Queue("queue1").Obj()
			behavioral.MustCreate(ctx, k8sClient, workload)
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(workload), utiltestingapi.MakeAdmission("cq").Obj())

			ginkgo.By("Updating queueName")
			gomega.Eventually(func(g gomega.Gomega) {
				var newWL kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workload), &newWL)).To(gomega.Succeed())
				newWL.Spec.QueueName = "queue2"
				g.Expect(k8sClient.Update(ctx, &newWL)).Should(utiltesting.BeInvalidError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		// Regression test for issue #12552.
		// https://github.com/kubernetes-sigs/kueue/issues/12552
		// The CEL rule guarding queueName immutability uses a ternary that short-
		// circuits to true whenever either side of the comparison lacks the field.
		// An attacker can bypass the check by removing queueName:
		//   PATCH remove /spec/queueName  → has(self.spec.queueName)==false  → true (allowed)
		// This operation must be rejected while QuotaReserved=True.
		ginkgo.It("Should prevent removing queueName on admitted workload (issue 12552)", func() {
			ginkgo.By("Creating and admitting a Workload with queueName 'queue1'")
			workload := utiltestingapi.MakeWorkload(workloadName, ns.Name).Queue("queue1").Obj()
			behavioral.MustCreate(ctx, k8sClient, workload)
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(workload), utiltestingapi.MakeAdmission("cq").Obj())

			ginkgo.By("Removing queueName from the admitted workload (must be rejected)")
			gomega.Eventually(func(g gomega.Gomega) {
				var wl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workload), &wl)).To(gomega.Succeed())
				wl.Spec.QueueName = "" // omitempty omits the field → has(self.spec.queueName)==false
				g.Expect(k8sClient.Update(ctx, &wl)).Should(utiltesting.BeInvalidError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should forbid the change of status.admission", func() {
			ginkgo.By("Creating a new Workload")
			workload := utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, workload)

			ginkgo.By("Admitting the Workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(workload), utiltestingapi.MakeAdmission("cluster-queue").Obj())
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, workload)
			})

			ginkgo.By("Updating queueName")
			gomega.Eventually(func(g gomega.Gomega) {
				var newWL kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workload), &newWL)).To(gomega.Succeed())
				g.Expect(newWL.Status.Admission).NotTo(gomega.BeNil())
				newWL.Status.Admission.ClusterQueue = "foo-cluster-queue"
				g.Expect(k8sClient.Status().Update(ctx, &newWL)).Should(utiltesting.BeForbiddenError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should have priority once priorityClassName is set", func() {
			ginkgo.By("Creating a new Workload")
			workload := utiltestingapi.MakeWorkload(workloadName, ns.Name).PodPriorityClassRef("priority").Obj()
			err := k8sClient.Create(ctx, workload)
			gomega.Expect(err).Should(utiltesting.BeInvalidError())
		})

		ginkgo.It("workload's priority should be mutable when referencing WorkloadPriorityClass", func() {
			ginkgo.By("creating workload")
			wl := utiltestingapi.MakeWorkload("wl", ns.Name).Queue("lq").Request(corev1.ResourceCPU, "1").
				WorkloadPriorityClassRef("workload-priority-class").
				Priority(200).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedQueueWorkload)).To(gomega.Succeed())
				g.Expect(updatedQueueWorkload.Status.Conditions).ShouldNot(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(updatedQueueWorkload.Spec.Priority).To(gomega.Equal(new(int32(200))))

			ginkgo.By("Updating workload's priority")
			// The controller sets the class value back afterwards, so only the update is checked.
			updatedQueueWorkload.Spec.Priority = new(int32(150))
			gomega.Expect(k8sClient.Update(ctx, &updatedQueueWorkload)).To(gomega.Succeed())
		})

		ginkgo.It("workload's priority should be mutable when referencing PriorityClass", func() {
			ginkgo.By("creating workload")
			wl := utiltestingapi.MakeWorkload("wl", ns.Name).Queue("lq").Request(corev1.ResourceCPU, "1").
				PodPriorityClassRef("priority-class").
				Priority(100).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedQueueWorkload)).To(gomega.Succeed())
				g.Expect(updatedQueueWorkload.Status.Conditions).ShouldNot(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(updatedQueueWorkload.Spec.Priority).To(gomega.Equal(new(int32(100))))

			ginkgo.By("Updating workload's priority")
			updatedPriority := int32(50)
			updatedQueueWorkload.Spec.Priority = &updatedPriority
			gomega.Expect(k8sClient.Update(ctx, &updatedQueueWorkload)).To(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&updatedQueueWorkload), &finalQueueWorkload)).To(gomega.Succeed())
				g.Expect(finalQueueWorkload.Spec.Priority).Should(gomega.Equal(&updatedPriority))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("admission should not be updated once set", func() {
			ginkgo.By("Creating a new Workload")
			workload := utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, workload)
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(workload), utiltestingapi.MakeAdmission("cluster-queue").Obj())

			ginkgo.By("Updating the workload setting admission")
			gomega.Eventually(func(g gomega.Gomega) {
				var newWL kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workload), &newWL)).To(gomega.Succeed())
				newWL.Status.Admission = utiltestingapi.MakeAdmission("cluster-queue").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment("on-demand", "5", "1").Obj()).
					Obj()
				g.Expect(k8sClient.Status().Update(ctx, &newWL)).Should(utiltesting.BeForbiddenError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("reclaimable pod count can change up", func() {
			ginkgo.By("Creating a new Workload")
			wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			integration.UpdateReclaimablePods(ctx, k8sClient, wl, []kueue.ReclaimablePod{{Name: "ps1", Count: 1}})

			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wl),
				utiltestingapi.MakeAdmission("cluster-queue").
					PodSets(
						kueue.PodSetAssignment{Name: "ps1"},
						kueue.PodSetAssignment{Name: "ps2"}).
					Obj())

			ginkgo.By("Updating reclaimable pods")
			reclaimablePods := []kueue.ReclaimablePod{{Name: "ps1", Count: 2}, {Name: "ps2", Count: 1}}
			integration.UpdateReclaimablePods(ctx, k8sClient, wl, reclaimablePods)
		})

		ginkgo.It("reclaimable pod count cannot change down", func() {
			ginkgo.By("Creating a new Workload")
			wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			reclaimablePods := []kueue.ReclaimablePod{{Name: "ps1", Count: 2}, {Name: "ps2", Count: 1}}
			integration.UpdateReclaimablePods(ctx, k8sClient, wl, reclaimablePods)

			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wl),
				utiltestingapi.MakeAdmission("cluster-queue").
					PodSets(
						kueue.PodSetAssignment{Name: "ps1"},
						kueue.PodSetAssignment{Name: "ps2"}).
					Obj())

			ginkgo.By("Updating reclaimable pods")
			expectUpdateReclaimablePodsBeForbiddenError(client.ObjectKeyFromObject(wl), []kueue.ReclaimablePod{{Name: "ps1", Count: 1}})
		})

		ginkgo.It("podSetUpdates should be immutable when state is ready", func() {
			ginkgo.By("Creating a new Workload")
			wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
				PodSets(
					*utiltestingapi.MakePodSet("first", 1).Obj(),
					*utiltestingapi.MakePodSet("second", 1).Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Setting admission check state")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, kueue.AdmissionCheckState{
					Name:               "ac1",
					Message:            "old",
					LastTransitionTime: metav1.NewTime(time.Now()),
					PodSetUpdates:      []kueue.PodSetUpdate{{Name: "first", Labels: map[string]string{"foo": "bar"}}, {Name: "second"}},
					State:              kueue.CheckStateReady,
				}, behavioral.RealClock)
				g.Expect(k8sClient.Status().Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Updating admission check state")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, kueue.AdmissionCheckState{
					Name:               "ac1",
					Message:            "new",
					LastTransitionTime: metav1.NewTime(time.Now()),
					PodSetUpdates:      []kueue.PodSetUpdate{{Name: "first", Labels: map[string]string{"foo": "baz"}}, {Name: "second"}},
					State:              kueue.CheckStateReady,
				}, behavioral.RealClock)
				g.Expect(k8sClient.Status().Update(ctx, wl)).Should(utiltesting.BeForbiddenError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should allow two podSetUpdates for the same PodSet when WorkloadValidateUniquePodSetUpdates is disabled", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadValidateUniquePodSetUpdates, false)

			ginkgo.By("Creating a new Workload")
			wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Setting admission check state with two podSetUpdates for the same PodSet")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, kueue.AdmissionCheckState{
					Name:          "check",
					State:         kueue.CheckStateReady,
					PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName}, {Name: kueue.DefaultPodSetName}},
				}, behavioral.RealClock)
				g.Expect(k8sClient.Status().Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should allow removing the finalizer from a Workload with unchanged repeated podSetUpdates", func() {
			ginkgo.By("Creating a new Workload with a finalizer")
			wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Storing two podSetUpdates for the same PodSet while WorkloadValidateUniquePodSetUpdates is disabled")
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadValidateUniquePodSetUpdates, false)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, kueue.AdmissionCheckState{
					Name:          "check",
					State:         kueue.CheckStateReady,
					PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName}, {Name: kueue.DefaultPodSetName}},
				}, behavioral.RealClock)
				g.Expect(k8sClient.Status().Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Removing the finalizer while WorkloadValidateUniquePodSetUpdates is enabled")
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadValidateUniquePodSetUpdates, true)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				wl.Finalizers = nil
				g.Expect(k8sClient.Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should allow updating a Workload with unchanged invalid podSet template metadata", func() {
			ginkgo.By("Creating a Workload with invalid podSet template metadata while WorkloadValidationForPodSetMetadata is disabled")
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadValidationForPodSetMetadata, false)
			wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Labels(map[string]string{"team": "invalid value with spaces"}).
					Annotations(map[string]string{"invalid/annotation/key": "val"}).
					Obj()).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadValidationForPodSetMetadata, true)

			ginkgo.By("Writing an Evicted condition")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&wl.Status.Conditions, metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  "ByTest",
					Message: "Evicted by test",
				})
				g.Expect(k8sClient.Status().Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Deactivating the Workload")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				wl.Spec.Active = new(false)
				g.Expect(k8sClient.Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Removing the finalizer")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				wl.Finalizers = nil
				g.Expect(k8sClient.Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should refuse changing invalid podSet template labels stored while WorkloadValidationForPodSetMetadata was disabled", func() {
			ginkgo.By("Creating a Workload with invalid podSet template labels while WorkloadValidationForPodSetMetadata is disabled")
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadValidationForPodSetMetadata, false)
			wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Labels(map[string]string{"team": "invalid value with spaces"}).
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadValidationForPodSetMetadata, true)

			ginkgo.By("Changing the labels to another invalid value")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				wl.Spec.PodSets[0].Template.Labels = map[string]string{"team": "another invalid value"}
				g.Expect(k8sClient.Update(ctx, wl)).Should(utiltesting.BeForbiddenError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should not allow workload podSets count increase even when ElasticJobsViaWorkloadSlices feature gate is enabled", func() {
			ginkgo.By("Creating a new Workload")
			wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Admitting the Workload")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				admission := utiltestingapi.MakeAdmission("default").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj()
				workload.SetQuotaReservation(wl, admission, behavioral.RealClock)
				wl.Status.Admission = admission

				g.Expect(k8sClient.Status().Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Updating PodSets count")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				wl.Spec.PodSets[0].Count++ // Increase from 1 -> 2.
				g.Expect(k8sClient.Update(ctx, wl)).Should(utiltesting.BeForbiddenError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
		ginkgo.It("Should allow workload podSets count decrease when ElasticJobsViaWorkloadSlices feature gate is enabled", func() {
			ginkgo.By("Creating a new Workload")
			wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 10).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Admitting the Workload")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				admission := utiltestingapi.MakeAdmission("default").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Count(10).
						Obj()).
					Obj()
				workload.SetQuotaReservation(wl, admission, behavioral.RealClock)
				wl.Status.Admission = admission

				g.Expect(k8sClient.Status().Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Updating PodSets count")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				wl.Spec.PodSets[0].Count = 5 // Decrease from 10 -> 5.
				g.Expect(k8sClient.Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should allow elastic workload reclaimable pod count to decrease after a scale-down below the admitted count", func() {
			// Regression for kueue#12958: after a Job scale-down the controller
			// lowers the workload's reclaimable pod counts in a follow-up status
			// update whose spec is already shrunk. The webhook used to reject
			// that update, so the stale count kept releasing quota for pods
			// removed by the scale-down. The scale-down is detected via the
			// admission count, which stays at the admitted size (20) while the
			// podSet is shrunk (10).
			ginkgo.By("Creating a new elastic Workload")
			wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 20).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Admitting the Workload at 20 pods")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				admission := utiltestingapi.MakeAdmission("default").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Count(20).
						Obj()).
					Obj()
				workload.SetQuotaReservation(wl, admission, behavioral.RealClock)
				wl.Status.Admission = admission

				g.Expect(k8sClient.Status().Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Reporting 9 reclaimable pods")
			integration.UpdateReclaimablePods(ctx, k8sClient, wl, []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 9}})

			ginkgo.By("Scaling the podSet down to 10 (admission count stays at 20)")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				wl.Spec.PodSets[0].Count = 10
				g.Expect(k8sClient.Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Decreasing the reclaimable pod count while the podSet (10) still exceeds it")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				wl.Status.ReclaimablePods = []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 0}}
				g.Expect(k8sClient.Status().Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Removing the reclaimable pod entry entirely")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				wl.Status.ReclaimablePods = nil
				g.Expect(k8sClient.Status().Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("Workload validating webhook ClusterName - Dispatcher AllAtOnce", func() {
	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup)
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})
	ginkgo.Context("When updating a Workload", func() {
		var (
			workloadPriorityClass *kueue.WorkloadPriorityClass
			priorityClass         *schedulingv1.PriorityClass
		)
		ginkgo.BeforeEach(func() {
			workloadPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("workload-priority-class").PriorityValue(200).Obj()
			priorityClass = utiltesting.MakePriorityClass("priority-class").PriorityValue(100).Obj()
			behavioral.MustCreate(ctx, k8sClient, workloadPriorityClass)
			behavioral.MustCreate(ctx, k8sClient, priorityClass)
		})
		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			gomega.Expect(k8sClient.Delete(ctx, workloadPriorityClass)).To(gomega.Succeed())
			gomega.Expect(k8sClient.Delete(ctx, priorityClass)).To(gomega.Succeed())
		})

		ginkgo.DescribeTable("Validate Workload status on update",
			func(setupWlStatus func(w *kueue.Workload), updateWlStatus func(w *kueue.Workload), setupMatcher, updateMatcher gomegatypes.GomegaMatcher) {
				ginkgo.By("Creating a new Workload")
				workload := utiltestingapi.MakeWorkloadWithGeneratedName(workloadName, ns.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, workload)

				gomega.Eventually(func(g gomega.Gomega) {
					var wl kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workload), &wl)).To(gomega.Succeed())
					setupWlStatus(&wl)
					g.Expect(k8sClient.Status().Update(ctx, &wl)).Should(setupMatcher)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Eventually(func(g gomega.Gomega) {
					var wl kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workload), &wl)).To(gomega.Succeed())
					updateWlStatus(&wl)
					g.Expect(k8sClient.Status().Update(ctx, &wl)).Should(updateMatcher)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			},
			ginkgo.Entry("Valid: ClusterName is in NominatedClusters",
				func(wl *kueue.Workload) {
					wl.Status.NominatedClusterNames = []string{"worker1", "worker2"}
					wl.Status.ClusterName = nil
				},
				func(wl *kueue.Workload) {
					wl.Status.NominatedClusterNames = nil
					wl.Status.ClusterName = new("worker2")
				},
				gomega.Succeed(),
				gomega.Succeed(),
			),
			ginkgo.Entry("Invalid: ClusterName is not in NominatedClusters",
				func(wl *kueue.Workload) {
					wl.Status.NominatedClusterNames = []string{"worker1", "worker2"}
					wl.Status.ClusterName = nil
				},
				func(wl *kueue.Workload) {
					wl.Status.NominatedClusterNames = nil
					wl.Status.ClusterName = new("worker3")
				},
				gomega.Succeed(),
				utiltesting.BeForbiddenError(),
			),
			ginkgo.Entry("Invalid: ClusterName is set when NominatedClusters is empty",
				func(wl *kueue.Workload) {
					wl.Status.NominatedClusterNames = nil
					wl.Status.ClusterName = nil
				},
				func(wl *kueue.Workload) {
					wl.Status.ClusterName = new("worker1")
					wl.Status.NominatedClusterNames = nil
				},
				gomega.Succeed(),
				utiltesting.BeForbiddenError(),
			),
			ginkgo.Entry("Invalid: ClusterName and NominatedClusters are mutually exclusive",
				func(wl *kueue.Workload) {},
				func(wl *kueue.Workload) {
					wl.Status.ClusterName = new("worker1")
					wl.Status.NominatedClusterNames = []string{"worker1", "worker2"}
				},
				gomega.Succeed(),
				utiltesting.BeInvalidError(),
			),
			ginkgo.Entry("Valid: neither ClusterName nor NominatedClusters is set",
				func(wl *kueue.Workload) {},
				func(wl *kueue.Workload) {
					wl.Status.ClusterName = nil
					wl.Status.NominatedClusterNames = nil
				},
				gomega.Succeed(),
				gomega.Succeed(),
			),
			ginkgo.Entry("Valid: NominatedClusters has the maximum number of clusters",
				func(wl *kueue.Workload) {},
				func(wl *kueue.Workload) {
					wl.Status.NominatedClusterNames = makeClusterNames(nominatedClusterNamesMaxItems)
				},
				gomega.Succeed(),
				gomega.Succeed(),
			),
			ginkgo.Entry("Invalid: NominatedClusters has too many clusters",
				func(wl *kueue.Workload) {},
				func(wl *kueue.Workload) {
					wl.Status.NominatedClusterNames = makeClusterNames(nominatedClusterNamesMaxItems + 1)
				},
				gomega.Succeed(),
				utiltesting.BeInvalidError(),
			),
		)
	})
})

var _ = ginkgo.Describe("Workload validating webhook ClusterName - Dispatcher Incremental", func() {
	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup)
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})
	ginkgo.Context("When updating a Workload", func() {
		var (
			workloadPriorityClass *kueue.WorkloadPriorityClass
			priorityClass         *schedulingv1.PriorityClass
		)
		ginkgo.BeforeEach(func() {
			workloadPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("workload-priority-class").PriorityValue(200).Obj()
			priorityClass = utiltesting.MakePriorityClass("priority-class").PriorityValue(100).Obj()
			behavioral.MustCreate(ctx, k8sClient, workloadPriorityClass)
			behavioral.MustCreate(ctx, k8sClient, priorityClass)
		})
		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			gomega.Expect(k8sClient.Delete(ctx, workloadPriorityClass)).To(gomega.Succeed())
			gomega.Expect(k8sClient.Delete(ctx, priorityClass)).To(gomega.Succeed())
		})

		ginkgo.DescribeTable("Validate Workload status on update",
			func(setupWlStatus func(w *kueue.Workload), updateWlStatus func(w *kueue.Workload), setupMatcher, updateMatcher gomegatypes.GomegaMatcher) {
				ginkgo.By("Creating a new Workload")
				workload := utiltestingapi.MakeWorkloadWithGeneratedName(workloadName, ns.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, workload)

				gomega.Eventually(func(g gomega.Gomega) {
					var wl kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workload), &wl)).To(gomega.Succeed())
					setupWlStatus(&wl)
					g.Expect(k8sClient.Status().Update(ctx, &wl)).Should(setupMatcher)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Eventually(func(g gomega.Gomega) {
					var wl kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workload), &wl)).To(gomega.Succeed())
					updateWlStatus(&wl)
					g.Expect(k8sClient.Status().Update(ctx, &wl)).Should(updateMatcher)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			},
			ginkgo.Entry("Valid: ClusterName is in NominatedClusters",
				func(wl *kueue.Workload) {
					wl.Status.NominatedClusterNames = []string{"worker1", "worker2"}
					wl.Status.ClusterName = nil
				},
				func(wl *kueue.Workload) {
					wl.Status.NominatedClusterNames = nil
					wl.Status.ClusterName = new("worker2")
				},
				gomega.Succeed(),
				gomega.Succeed(),
			),
			ginkgo.Entry("Invalid: ClusterName is not in NominatedClusters",
				func(wl *kueue.Workload) {
					wl.Status.NominatedClusterNames = []string{"worker1", "worker2"}
					wl.Status.ClusterName = nil
				},
				func(wl *kueue.Workload) {
					wl.Status.NominatedClusterNames = nil
					wl.Status.ClusterName = new("worker3")
				},
				gomega.Succeed(),
				utiltesting.BeForbiddenError(),
			),
			ginkgo.Entry("Invalid: ClusterName is changed",
				func(wl *kueue.Workload) {
					wl.Status.NominatedClusterNames = nil
					wl.Status.ClusterName = new("worker1")
				},
				func(wl *kueue.Workload) {
					wl.Status.NominatedClusterNames = nil
					wl.Status.ClusterName = new("worker2")
				},
				utiltesting.BeForbiddenError(),
				utiltesting.BeForbiddenError(),
			),
			ginkgo.Entry("Invalid: ClusterName is set when NominatedClusters is empty",
				func(wl *kueue.Workload) {
					wl.Status.NominatedClusterNames = nil
					wl.Status.ClusterName = nil
				},
				func(wl *kueue.Workload) {
					wl.Status.ClusterName = new("worker1")
					wl.Status.NominatedClusterNames = nil
				},
				gomega.Succeed(),
				utiltesting.BeForbiddenError(),
			),
			ginkgo.Entry("Invalid: ClusterName and NominatedClusters are mutually exclusive",
				func(wl *kueue.Workload) {},
				func(wl *kueue.Workload) {
					wl.Status.ClusterName = new("worker1")
					wl.Status.NominatedClusterNames = []string{"worker1", "worker2"}
				},
				gomega.Succeed(),
				utiltesting.BeInvalidError(),
			),
			ginkgo.Entry("Valid: neither ClusterName nor NominatedClusters is set",
				func(wl *kueue.Workload) {},
				func(wl *kueue.Workload) {
					wl.Status.ClusterName = nil
					wl.Status.NominatedClusterNames = nil
				},
				gomega.Succeed(),
				gomega.Succeed(),
			),
		)

		ginkgo.It("Should allow to set ClusterName without previous nominatedClusterNames when ElasticJobsViaWorkloadSlices feature gate is enabled", func() {
			ginkgo.By("Creating a new Workload")
			wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.NewReference(ns.Name, workloadName))).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("mimic scheduler by setting the status.clusterName during quota reservation")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				wl.Status.Admission = utiltestingapi.MakeAdmission("default").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj()
				wl.Status.ClusterName = new("worker1")
				g.Expect(k8sClient.Status().Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("TopologyAssignment validation", func() {
	var (
		wl        *kueue.Workload
		twoLevels = []string{"block", "rack"}
	)

	var _ = ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup)
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
		wl = utiltestingapi.MakeWorkload("wl", ns.Name).
			Queue(kueue.LocalQueueName("lq1")).
			PodSets(
				*utiltestingapi.MakePodSet("ps1", 3).
					Request(corev1.ResourceCPU, "1").
					Image("image").
					Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)
	})

	var _ = ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	var _ = ginkgo.DescribeTable("kubebuilder XValidation rule set",
		func(tasAssignment kueue.TopologyAssignment, expectedOutcome gomegatypes.GomegaMatcher) {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				wl.Status = kueue.WorkloadStatus{
					Admission: &kueue.Admission{
						ClusterQueue: "cq1",
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								Name:               "ps1",
								TopologyAssignment: new(tasAssignment),
							},
						},
					},
				}
				g.Expect(k8sClient.Status().Update(ctx, wl)).To(expectedOutcome)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		},
		ginkgo.Entry("accepts a TopologyAssignment combining various item counts & patterns of subfield presence",
			// 2 levels, 5 slices, 3 domains in first slice, 4 domains in second slice
			// - all these numbers deliberately distinct,
			// to make sure we don't accidentally require some extra equality
			kueue.TopologyAssignment{
				Levels: twoLevels,
				Slices: []kueue.TopologyAssignmentSlice{
					{
						DomainCount: 3,
						ValuesPerLevel: []kueue.TopologyAssignmentSliceLevelValues{
							{Universal: new("block-1")},
							{
								Individual: &kueue.TopologyAssignmentSliceLevelIndividualValues{
									Prefix: new("rack-1-"),
									Roots:  []string{"1", "2", "3"},
								},
							},
						},
						PodCounts: kueue.TopologyAssignmentSlicePodCounts{
							Universal: new(int32(1)),
						},
					},
					{
						DomainCount: 4,
						ValuesPerLevel: []kueue.TopologyAssignmentSliceLevelValues{
							{
								Individual: &kueue.TopologyAssignmentSliceLevelIndividualValues{
									Prefix: new("block"),
									Roots:  []string{"-", "-", "-", "-"},
									Suffix: new("2"),
								},
							},
							{
								Individual: &kueue.TopologyAssignmentSliceLevelIndividualValues{
									Roots: []string{"r1", "r2", "r3", "r4"},
								},
							},
						},
						PodCounts: kueue.TopologyAssignmentSlicePodCounts{
							Individual: []int32{10, 20, 30, 40},
						},
					},
					validSliceFor(twoLevels, 3),
					validSliceFor(twoLevels, 4),
					validSliceFor(twoLevels, 5),
				},
			},
			gomega.Succeed()),
		ginkgo.Entry("rejects a slice with wrong number of levels",
			kueue.TopologyAssignment{
				Levels: twoLevels,
				Slices: []kueue.TopologyAssignmentSlice{
					validSliceFor(twoLevels, 1),
					{
						DomainCount: 1,
						ValuesPerLevel: []kueue.TopologyAssignmentSliceLevelValues{
							{Universal: new("block-2")},
							// error - missing rack
						},
						PodCounts: kueue.TopologyAssignmentSlicePodCounts{
							Universal: new(int32(1)),
						},
					},
					validSliceFor(twoLevels, 3),
				},
			},
			gomega.MatchError(gomega.ContainSubstring("valuesPerLevel must have the same length as the number of levels in this TopologyAssignment")),
		),
		ginkgo.Entry("rejects a slice with wrong number of individual pod counts",
			kueue.TopologyAssignment{
				Levels: twoLevels,
				Slices: []kueue.TopologyAssignmentSlice{
					validSliceFor(twoLevels, 1),
					{
						DomainCount: 3,
						ValuesPerLevel: []kueue.TopologyAssignmentSliceLevelValues{
							{Universal: new("block-2")},
							{Universal: new("rack-2")},
						},
						PodCounts: kueue.TopologyAssignmentSlicePodCounts{
							Individual: []int32{10, 20},
						},
					},
					validSliceFor(twoLevels, 3),
				},
			},
			gomega.MatchError(gomega.ContainSubstring("podCounts.individual must have length equal to domainCount")),
		),
		ginkgo.Entry("rejects a slice has wrong number of individual assignment values",
			kueue.TopologyAssignment{
				Levels: twoLevels,
				Slices: []kueue.TopologyAssignmentSlice{
					validSliceFor(twoLevels, 1),
					{
						DomainCount: 3,
						ValuesPerLevel: []kueue.TopologyAssignmentSliceLevelValues{
							{Universal: new("block-2")},
							{
								Individual: &kueue.TopologyAssignmentSliceLevelIndividualValues{
									Roots: []string{"rack2-1", "rack2-2"},
								},
							},
						},
						PodCounts: kueue.TopologyAssignmentSlicePodCounts{
							Individual: []int32{10, 20, 30},
						},
					},
					validSliceFor(twoLevels, 3),
				},
			},
			gomega.MatchError(gomega.ContainSubstring("valuesPerLevel.individual, if set, must have roots of length equal to domainCount of this TopologyAssignmentSlice")),
		),
	)
})

var _ = ginkgo.Describe("Workload v1beta1 CEL validation", func() {
	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup)
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-v1beta1-cel-")
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})
})

var _ = ginkgo.Describe("Workload topology-spreading validation", func() {
	const (
		webhookSpreadingJSON           = `{"rules":[{"topologyKey":"cloud.com/block","maxShareAllowingPlacement":"0.45"}]}`
		webhookEquivalentSpreadingJSON = `{"rules":[{"topologyKey":"cloud.com/block","maxShareAllowingPlacement":"0.45","enforcementMode":"Required"}]}`
		webhookOtherSpreadingJSON      = `{"rules":[{"topologyKey":"cloud.com/block","maxShareAllowingPlacement":"0.5"}]}`
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup)
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-spread-")
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.DescribeTable("Validate topology spreading on create",
		func(w func() *kueue.Workload, matcher gomegatypes.GomegaMatcher) {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASTopologySpreading, true)
			gomega.Expect(k8sClient.Create(ctx, w())).Should(matcher)
		},
		ginkgo.Entry("accepts a valid spreading annotation with required topology",
			func() *kueue.Workload {
				return utiltestingapi.MakeWorkload("valid-spread", ns.Name).
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						RequiredTopologyRequest("cloud.com/block").
						Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: webhookSpreadingJSON}).
						Obj()).
					Obj()
			},
			gomega.Succeed()),
		ginkgo.Entry("rejects an invalid spreading annotation",
			func() *kueue.Workload {
				return utiltestingapi.MakeWorkload("bad-spread", ns.Name).
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						RequiredTopologyRequest("cloud.com/block").
						Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: "not-json"}).
						Obj()).
					Obj()
			},
			integration.BeForbiddenErrorWithMessage(kueue.PodSetTopologySpreadingAnnotation)),
		ginkgo.Entry("rejects a spreading annotation without a structured required topology",
			func() *kueue.Workload {
				return utiltestingapi.MakeWorkload("ann-only", ns.Name).PodSets(
					*utiltestingapi.MakePodSet("main", 1).
						Annotations(map[string]string{
							kueue.PodSetRequiredTopologyAnnotation:  "cloud.com/block",
							kueue.PodSetTopologySpreadingAnnotation: webhookSpreadingJSON,
						}).
						Obj(),
				).Obj()
			},
			integration.BeForbiddenErrorWithMessage("topologyRequest.required")),
		ginkgo.Entry("accepts a matching spreading group with equivalent parsed annotations",
			func() *kueue.Workload {
				return utiltestingapi.MakeWorkload("wl", ns.Name).PodSets(
					*utiltestingapi.MakePodSet("leader", 1).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("g").
						Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: webhookSpreadingJSON}).
						Obj(),
					*utiltestingapi.MakePodSet("workers", 2).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("g").
						Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: webhookEquivalentSpreadingJSON}).
						Obj(),
				).Obj()
			},
			gomega.Succeed()),
	)

	ginkgo.DescribeTable("Validate topology spreading on update",
		func(w func() *kueue.Workload, mutate func(*kueue.Workload), matcher gomegatypes.GomegaMatcher) {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASTopologySpreading, true)
			wl := w()
			behavioral.MustCreate(ctx, k8sClient, wl)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				mutate(wl)
				g.Expect(k8sClient.Update(ctx, wl)).Should(matcher)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		},
		ginkgo.Entry("rejects changing a valid spreading annotation to invalid",
			func() *kueue.Workload {
				return utiltestingapi.MakeWorkload("valid-spread", ns.Name).
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						RequiredTopologyRequest("cloud.com/block").
						Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: webhookSpreadingJSON}).
						Obj()).
					Obj()
			},
			func(wl *kueue.Workload) {
				wl.Spec.PodSets[0].Template.Annotations[kueue.PodSetTopologySpreadingAnnotation] = "not-json"
			},
			integration.BeForbiddenErrorWithMessage(kueue.PodSetTopologySpreadingAnnotation)),
		ginkgo.Entry("rejects a mismatched spreading annotation in a group",
			func() *kueue.Workload {
				return utiltestingapi.MakeWorkload("wl", ns.Name).PodSets(
					*utiltestingapi.MakePodSet("leader", 1).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("g").
						Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: webhookSpreadingJSON}).
						Obj(),
					*utiltestingapi.MakePodSet("workers", 2).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("g").
						Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: webhookEquivalentSpreadingJSON}).
						Obj(),
				).Obj()
			},
			func(wl *kueue.Workload) {
				wl.Spec.PodSets[1].Template.Annotations[kueue.PodSetTopologySpreadingAnnotation] = webhookOtherSpreadingJSON
			},
			gomega.And(
				integration.BeForbiddenErrorWithMessage(kueue.PodSetTopologySpreadingAnnotation),
				gomega.MatchError(gomega.ContainSubstring("spec.podSets[1].template.metadata.annotations["+kueue.PodSetTopologySpreadingAnnotation+"]")),
			)),
	)

	ginkgo.It("Should leave spreading unvalidated while the feature gate is disabled and exempt unchanged invalid spreading after enabling it", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASTopologySpreading, false)
		wl := utiltestingapi.MakeWorkload("staged-spread", ns.Name).
			PodSets(*utiltestingapi.MakePodSet("main", 1).
				RequiredTopologyRequest("cloud.com/block").
				Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: "not-json"}).
				Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)

		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASTopologySpreading, true)

		ginkgo.By("accepting a spec update that leaves the invalid spreading annotation unchanged")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
			wl.Spec.QueueName = "q2"
			g.Expect(k8sClient.Update(ctx, wl)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("accepting a status update that leaves the invalid spreading annotation unchanged")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
			workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, kueue.AdmissionCheckState{
				Name:               "ac1",
				Message:            "checking",
				LastTransitionTime: metav1.NewTime(time.Now()),
				State:              kueue.CheckStatePending,
			}, behavioral.RealClock)
			g.Expect(k8sClient.Status().Update(ctx, wl)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("rejecting a change to a different invalid spreading annotation")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
			wl.Spec.PodSets[0].Template.Annotations[kueue.PodSetTopologySpreadingAnnotation] = "also-not-json"
			g.Expect(k8sClient.Update(ctx, wl)).Should(integration.BeForbiddenErrorWithMessage(kueue.PodSetTopologySpreadingAnnotation))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("accepting a repair to a valid spreading annotation")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
			wl.Spec.PodSets[0].Template.Annotations[kueue.PodSetTopologySpreadingAnnotation] = webhookSpreadingJSON
			g.Expect(k8sClient.Update(ctx, wl)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should repair one spreading group without requiring an unchanged invalid group to be fixed", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASTopologySpreading, false)
		wl := utiltestingapi.MakeWorkload("wl", ns.Name).PodSets(
			*utiltestingapi.MakePodSet("a1", 1).
				RequiredTopologyRequest("cloud.com/block").
				PodSetGroup("g1").
				Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: webhookSpreadingJSON}).
				Obj(),
			*utiltestingapi.MakePodSet("a2", 2).
				RequiredTopologyRequest("cloud.com/block").
				PodSetGroup("g1").
				Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: webhookOtherSpreadingJSON}).
				Obj(),
			*utiltestingapi.MakePodSet("b1", 1).
				RequiredTopologyRequest("cloud.com/block").
				PodSetGroup("g2").
				Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: webhookSpreadingJSON}).
				Obj(),
			*utiltestingapi.MakePodSet("b2", 2).
				RequiredTopologyRequest("cloud.com/block").
				PodSetGroup("g2").
				Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: webhookOtherSpreadingJSON}).
				Obj(),
		).Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)

		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASTopologySpreading, true)

		ginkgo.By("repairing only the first group")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
			wl.Spec.PodSets[1].Template.Annotations[kueue.PodSetTopologySpreadingAnnotation] = webhookSpreadingJSON
			g.Expect(k8sClient.Update(ctx, wl)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("leaving the unrepaired group unchanged")
		created := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), created)).To(gomega.Succeed())
		gomega.Expect(created.Spec.PodSets[2].Template.Annotations[kueue.PodSetTopologySpreadingAnnotation]).To(gomega.Equal(webhookSpreadingJSON))
		gomega.Expect(created.Spec.PodSets[3].Template.Annotations[kueue.PodSetTopologySpreadingAnnotation]).To(gomega.Equal(webhookOtherSpreadingJSON))
	})
})

func validSliceFor(levels []string, suffix int) kueue.TopologyAssignmentSlice {
	res := kueue.TopologyAssignmentSlice{
		DomainCount: int32(1),
		PodCounts: kueue.TopologyAssignmentSlicePodCounts{
			Universal: new(int32(1)),
		},
	}
	for _, level := range levels {
		res.ValuesPerLevel = append(res.ValuesPerLevel, kueue.TopologyAssignmentSliceLevelValues{
			Universal: new(fmt.Sprintf("%s-%d", level, suffix)),
		})
	}
	return res
}

func expectUpdateReclaimablePodsBeForbiddenError(wlKey client.ObjectKey, reclaimablePods []kueue.ReclaimablePod) {
	ginkgo.GinkgoHelper()
	wl := &kueue.Workload{}
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
		g.Expect(workload.UpdateReclaimablePods(ctx, k8sClient, wl, reclaimablePods)).Should(utiltesting.BeForbiddenError())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}
