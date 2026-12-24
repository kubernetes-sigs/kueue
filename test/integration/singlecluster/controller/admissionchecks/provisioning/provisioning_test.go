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

package provisioning

import (
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/provisioning"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	workloadstatefulset "sigs.k8s.io/kueue/pkg/controller/jobs/statefulset"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingstatefulset "sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

const (
	customResourceOne = "example.org/res1"
)

var _ = ginkgo.Describe("Provisioning", ginkgo.Label("controller:provisioning", "area:admissionchecks", "feature:provisioning"), func() {
	var (
		resourceGPU    corev1.ResourceName = "example.com/gpu"
		flavorOnDemand                     = "on-demand"
	)

	baseConfig := utiltestingapi.MakeProvisioningRequestConfig("prov-config").ProvisioningClass("provisioning-class")

	baseConfigWithParameters := baseConfig.Clone().Parameters(map[string]kueue.Parameter{
		"p1": "v1",
		"p2": "v2",
	})

	ginkgo.JustBeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup())
	})

	ginkgo.When("A workload is using a provision admission check", func() {
		var (
			ns             *corev1.Namespace
			wlKey          types.NamespacedName
			provReqKey     types.NamespacedName
			ac             *kueue.AdmissionCheck
			prc            *kueue.ProvisioningRequestConfig
			prc2           *kueue.ProvisioningRequestConfig
			rf             *kueue.ResourceFlavor
			cq             *kueue.ClusterQueue
			lq             *kueue.LocalQueue
			admission      *kueue.Admission
			createdRequest autoscaling.ProvisioningRequest
			updatedWl      kueue.Workload
		)

		ginkgo.JustBeforeEach(func() {
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "provisioning-")

			prc = baseConfigWithParameters.Clone().RetryLimit(0).Obj()
			behavioral.MustCreate(ctx, k8sClient, prc)

			prc2 = utiltestingapi.MakeProvisioningRequestConfig("prov-config2").ProvisioningClass("provisioning-class2").Parameters(map[string]kueue.Parameter{
				"p1": "v1.2",
				"p2": "v2.2",
			}).Obj()

			behavioral.MustCreate(ctx, k8sClient, prc2)

			ac = utiltestingapi.MakeAdmissionCheck("ac-prov").
				ControllerName(kueue.ProvisioningRequestControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "ProvisioningRequestConfig", prc.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, ac)

			rf = utiltestingapi.MakeResourceFlavor(flavorOnDemand).NodeLabel("ns1", "ns1v").Obj()
			behavioral.MustCreate(ctx, k8sClient, rf)

			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf.Name).
					Resource(resourceGPU, "5", "5").Obj()).
				Cohort("cohort").
				AdmissionChecks(kueue.AdmissionCheckReference(ac.Name)).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq)
			behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).
						Request(corev1.ResourceCPU, "1").
						Image("image").
						Obj(),
					*utiltestingapi.MakePodSet("ps2", 6).
						Request(corev1.ResourceCPU, "500m").
						Request(customResourceOne, "1").
						Limit(customResourceOne, "1").
						Image("image").
						Obj(),
				).
				Annotations(map[string]string{
					"provreq.kueue.x-k8s.io/ValidUntilSeconds": "0",
					"invalid-provreq-prefix/Foo":               "Bar"}).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			wlKey = client.ObjectKeyFromObject(wl)
			provReqKey = types.NamespacedName{
				Namespace: ns.Name,
				Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
			}

			admission = utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(
					utiltestingapi.MakePodSetAssignment("ps1").
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "3").
						Count(3).
						Obj(),
					utiltestingapi.MakePodSetAssignment("ps2").
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "2").
						Count(4).
						Obj(),
				).
				Obj()
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prc2, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prc, true)
		})

		ginkgo.It("Should not create provisioning requests before quota is reserved", framework.SlowSpec, func() {
			ginkgo.By("Checking no provision request is created", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(utiltesting.BeNotFoundError())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should not create a provisioning request when all admitted PodSet counts are zero", framework.SlowSpec, func() {
			zeroCountAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(
					utiltestingapi.MakePodSetAssignment("ps1").
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "0").
						Count(0).
						Obj(),
					utiltestingapi.MakePodSetAssignment("ps2").
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "0").
						Count(0).
						Obj(),
				).
				Obj()

			ginkgo.By("Setting a quota reservation with zero admitted counts", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, zeroCountAdmission)
			})

			ginkgo.By("Checking the admission check is ready because no request is needed", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					check := admissioncheck.FindAdmissionCheck(updatedWl.Status.AdmissionChecks, kueue.AdmissionCheckReference(ac.Name))
					g.Expect(check).NotTo(gomega.BeNil())
					g.Expect(check.State).To(gomega.Equal(kueue.CheckStateReady))
					g.Expect(check.Message).To(gomega.Equal(provisioning.NoRequestNeeded))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking no provisioning request is created", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(utiltesting.BeNotFoundError())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should create provisioning requests after quota is reserved and preserve it when reservation is lost", framework.SlowSpec, func() {
			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Checking that the provision request is created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ignoreContainersDefaults := cmpopts.IgnoreFields(corev1.Container{}, "TerminationMessagePath", "TerminationMessagePolicy", "ImagePullPolicy")
			ginkgo.By("Checking that the provision requests content", func() {
				gomega.Expect(createdRequest.Spec.ProvisioningClassName).To(gomega.Equal("provisioning-class"))
				gomega.Expect(createdRequest.Spec.Parameters).To(gomega.BeComparableTo(map[string]autoscaling.Parameter{
					"p1":                "v1",
					"p2":                "v2",
					"ValidUntilSeconds": "0",
				}))
				gomega.Expect(createdRequest.Spec.PodSets).To(gomega.HaveLen(2))
				gomega.Expect(createdRequest.ObjectMeta.GetLabels()).To(gomega.BeComparableTo(map[string]string{constants.ManagedByKueueLabelKey: constants.ManagedByKueueLabelValue}))

				ps1 := createdRequest.Spec.PodSets[0]
				gomega.Expect(ps1.Count).To(gomega.Equal(int32(3)))
				gomega.Expect(ps1.PodTemplateRef.Name).NotTo(gomega.BeEmpty())

				// check the created pod template
				createdTemplate := &corev1.PodTemplate{}
				templateKey := types.NamespacedName{
					Namespace: createdRequest.Namespace,
					Name:      ps1.PodTemplateRef.Name,
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, templateKey, createdTemplate)).Should(gomega.Succeed())
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					g.Expect(metav1.IsControlledBy(createdTemplate, &createdRequest)).To(
						gomega.BeTrue(),
						"expected PodTemplate to be controlled by ProvisioningRequest, got ownerReferences: %+v",
						createdTemplate.OwnerReferences,
					)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(createdTemplate.Template.Spec.Containers).To(gomega.BeComparableTo(updatedWl.Spec.PodSets[0].Template.Spec.Containers, ignoreContainersDefaults))
				gomega.Expect(createdTemplate.Template.Spec.NodeSelector).To(gomega.BeComparableTo(map[string]string{"ns1": "ns1v"}))
				gomega.Expect(createdTemplate.ObjectMeta.GetLabels()).To(gomega.BeComparableTo(map[string]string{constants.ManagedByKueueLabelKey: constants.ManagedByKueueLabelValue}))

				ps2 := createdRequest.Spec.PodSets[1]
				gomega.Expect(ps2.Count).To(gomega.Equal(int32(4)))
				gomega.Expect(ps2.PodTemplateRef.Name).NotTo(gomega.BeEmpty())

				// check the created pod template
				templateKey.Name = ps2.PodTemplateRef.Name
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, templateKey, createdTemplate)).Should(gomega.Succeed())
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					g.Expect(metav1.IsControlledBy(createdTemplate, &createdRequest)).To(
						gomega.BeTrue(),
						"expected PodTemplate to be controlled by ProvisioningRequest, got ownerReferences: %+v",
						createdTemplate.OwnerReferences,
					)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(createdTemplate.Template.Spec.Containers).To(gomega.BeComparableTo(updatedWl.Spec.PodSets[1].Template.Spec.Containers, ignoreContainersDefaults))
				gomega.Expect(createdTemplate.Template.Spec.NodeSelector).To(gomega.BeComparableTo(map[string]string{"ns1": "ns1v"}))
				gomega.Expect(createdTemplate.ObjectMeta.GetLabels()).To(gomega.BeComparableTo(map[string]string{constants.ManagedByKueueLabelKey: constants.ManagedByKueueLabelValue}))
			})

			ginkgo.By("Removing the quota reservation from the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, nil)
			})

			ginkgo.By("Checking that the provision request is preserved", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should replace a divergent pre-existing PodTemplate and create the ProvisioningRequest", framework.SlowSpec, func() {
			ptName := fmt.Sprintf("ppt-%s-ps1", provReqKey.Name)

			ginkgo.By("Pre-creating a PodTemplate at the deterministic name with divergent resource requests", func() {
				foreign := utiltesting.MakePodTemplate(ptName, ns.Name).
					Containers(corev1.Container{
						Name:  "c",
						Image: "image",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								resourceGPU: resource.MustParse("1000"),
							},
							Limits: corev1.ResourceList{
								resourceGPU: resource.MustParse("1000"),
							},
						},
					}).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, foreign)
			})

			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Checking that the ProvisioningRequest is created with a Kueue-derived PodTemplate", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					g.Expect(createdRequest.Spec.PodSets).NotTo(gomega.BeEmpty())
					createdTemplate := &corev1.PodTemplate{}
					templateKey := types.NamespacedName{Namespace: ns.Name, Name: ptName}
					g.Expect(k8sClient.Get(ctx, templateKey, createdTemplate)).Should(gomega.Succeed())
					g.Expect(createdTemplate.ObjectMeta.GetLabels()).To(gomega.HaveKeyWithValue(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue))
					g.Expect(createdTemplate.Template.Spec.Containers[0].Resources.Requests).NotTo(gomega.HaveKey(resourceGPU))
					g.Expect(metav1.IsControlledBy(createdTemplate, &createdRequest)).To(
						gomega.BeTrue(),
						"expected PodTemplate to be controlled by ProvisioningRequest, got ownerReferences: %+v",
						createdTemplate.OwnerReferences,
					)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that the AdmissionCheck is Pending after the ProvisioningRequest is created", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStatePending)
			})
		})

		ginkgo.It("Should delete provisioning requests when workload is evicted", framework.SlowSpec, func() {
			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Checking that the provision request is created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Evicting the workload", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					g.Expect(workload.SetConditionAndUpdate(ctx, k8sClient, &updatedWl, kueue.WorkloadEvicted, metav1.ConditionTrue,
						kueue.WorkloadEvictedByPreemption, "By test", "evict", behavioral.RealClock)).
						To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that the provision request is deleted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should set the condition ready when the provision succeed", framework.SlowSpec, func() {
			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Setting the provision request as Accepted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Accepted,
						Status: metav1.ConditionTrue,
						Reason: "Reason",
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
			ginkgo.By("Setting the provision request as Not Provisioned and providing ETA", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:    autoscaling.Provisioned,
						Status:  metav1.ConditionFalse,
						Reason:  "Reason",
						Message: "Not provisioned, ETA: 2024-02-22T10:36:40Z.",
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
			ginkgo.By("Checking that the ETA is propagated to workload", func() {
				behavioral.ExpectAdmissionCheckStateWithMessage(
					ctx, k8sClient, wlKey,
					ac.Name,
					kueue.CheckStatePending,
					"Not provisioned, ETA: 2024-02-22T10:36:40Z.",
				)
			})

			ginkgo.By("Setting the provision request as Provisioned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the admission check", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady,
					kueue.PodSetUpdate{
						Name: "ps1",
						Annotations: map[string]string{
							autoscaling.ProvisioningRequestPodAnnotationKey: provReqKey.Name,
							autoscaling.ProvisioningClassPodAnnotationKey:   prc.Spec.ProvisioningClassName,
						},
					},
					kueue.PodSetUpdate{
						Name: "ps2",
						Annotations: map[string]string{
							autoscaling.ProvisioningRequestPodAnnotationKey: provReqKey.Name,
							autoscaling.ProvisioningClassPodAnnotationKey:   prc.Spec.ProvisioningClassName,
						},
					},
				)
			})
		})

		ginkgo.It("Should set the condition rejected when the provision fails", framework.SlowSpec, func() {
			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Setting the provision request as Failed", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Failed,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Failed,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking if workload is deactivated, Rejected status was once in the status.admissionCheck[*] field, an event is emitted and a metric is increased", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					g.Expect(workload.IsActive(&updatedWl)).To(gomega.BeFalse())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectAdmissionCheckStateWithMessage(
					ctx, k8sClient, wlKey,
					ac.Name,
					kueue.CheckStatePending,
					"Reset to Pending after eviction. Previously: Rejected",
				)
				behavioral.ExpectEventAppeared(ctx, k8sClient, eventsv1.Event{
					Reason: "AdmissionCheckRejected",
					Type:   corev1.EventTypeWarning,
					Note:   fmt.Sprintf(`Deactivated due to AdmissionCheck in Rejected state: %q`, ac.Name),
				})

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					g.Expect(workload.IsEvictedByDeactivation(&updatedWl)).To(gomega.BeTrue())
					behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, "Deactivated", "AdmissionCheck", "", 1)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It(
			"Should set AdmissionCheck status to Rejected, deactivate Workload, emit an event, and bump metrics when workloads is not Finished, and the ProvisioningRequest's condition is set to CapacityRevoked",
			framework.SlowSpec,
			func() {
				ginkgo.By("Admitting the workload", func() {
					integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
				})

				ginkgo.By("Setting the ProvisioningRequest as Provisioned and admitting the workload", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
						apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
							Type:   autoscaling.Provisioned,
							Status: metav1.ConditionTrue,
							Reason: autoscaling.Provisioned,
						})
						g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					gomega.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &updatedWl)
				})

				ginkgo.By("Setting the ProvisioningRequest as CapacityRevoked", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
						apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
							Type:   autoscaling.CapacityRevoked,
							Status: metav1.ConditionTrue,
							Reason: autoscaling.CapacityRevoked,
						})
						g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Checking if workload is deactivated, has Rejected status in the status.admissionCheck[*] field, an event is emitted and a metric is increased", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
						g.Expect(workload.IsActive(&updatedWl)).To(gomega.BeFalse())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					behavioral.ExpectAdmissionCheckStateWithMessage(
						ctx, k8sClient, wlKey,
						ac.Name,
						kueue.CheckStatePending,
						"Reset to Pending after eviction. Previously: Rejected",
					)
					behavioral.ExpectEventAppeared(ctx, k8sClient, eventsv1.Event{
						Reason: "AdmissionCheckRejected",
						Type:   corev1.EventTypeWarning,
						Note:   fmt.Sprintf(`Deactivated due to AdmissionCheck in Rejected state: %q`, ac.Name),
					})

					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())

						g.Expect(workload.IsEvictedByDeactivation(&updatedWl)).To(gomega.BeTrue())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, "Deactivated", "AdmissionCheck", "", 1)
				})
			},
		)

		ginkgo.It(
			"Should set AdmissionCheck status to Rejected, deactivate Workload, emit an event, and bump metrics when workloads is not Admitted, and the ProvisioningRequest's condition is set to CapacityRevoked",
			framework.SlowSpec,
			func() {
				ginkgo.By("Setting the quota reservation to the workload", func() {
					integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
				})

				ginkgo.By("Setting the ProvisioningRequest as CapacityRevoked", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
						apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
							Type:   autoscaling.CapacityRevoked,
							Status: metav1.ConditionTrue,
							Reason: autoscaling.CapacityRevoked,
						})
						g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Checking if workload is deactivated, once had Rejected status in the status.admissionCheck[*] field, an event is emitted and a metric is increased", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
						g.Expect(workload.IsActive(&updatedWl)).To(gomega.BeFalse())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					behavioral.ExpectAdmissionCheckStateWithMessage(
						ctx, k8sClient, wlKey,
						ac.Name,
						kueue.CheckStatePending,
						"Reset to Pending after eviction. Previously: Rejected",
					)
					behavioral.ExpectEventAppeared(ctx, k8sClient, eventsv1.Event{
						Reason: "AdmissionCheckRejected",
						Type:   corev1.EventTypeWarning,
						Note:   fmt.Sprintf(`Deactivated due to AdmissionCheck in Rejected state: %q`, ac.Name),
					})

					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())

						g.Expect(workload.IsEvictedByDeactivation(&updatedWl)).To(gomega.BeTrue())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, "Deactivated", "AdmissionCheck", "", 1)
				})
			},
		)

		ginkgo.It(
			"Should delete the ProvisioningRequest when workload is Finished",
			func() {
				ginkgo.By("Setting the quota reservation to the workload", func() {
					integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
				})

				ginkgo.By("Setting the ProvisioningRequest as Provisioned", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
						apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
							Type:   autoscaling.Provisioned,
							Status: metav1.ConditionTrue,
							Reason: autoscaling.Provisioned,
						})
						g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Checking if the AdmissionCheck is Ready", func() {
					behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady)
				})

				ginkgo.By("Marking the workload as Finished", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					integration.FinishWorkloads(ctx, k8sClient, &updatedWl)
				})

				ginkgo.By("Checking that the ProvisioningRequest is deleted", func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &createdRequest, false)
				})

				ginkgo.By("Checking if workload is active and not deactivated", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
						g.Expect(workload.IsActive(&updatedWl)).To(gomega.BeTrue())
						g.Expect(workload.IsEvictedByDeactivation(&updatedWl)).To(gomega.BeFalse())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady)

					behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, kueue.WorkloadDeactivated, "", "", 0)
				})
			},
		)

		ginkgo.When("Workload is Admitted and synced to the manager cache", func() {
			ginkgo.It("Should ignore the change if the ProvisioningRequest's condition is set to BookingExpired", framework.SlowSpec, func() {
				ginkgo.By("Setting the quota reservation to the workload", func() {
					integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
				})

				ginkgo.By("Setting the provisioning request as Provisioned", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).To(gomega.Succeed())
						apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
							Type:   autoscaling.Provisioned,
							Status: metav1.ConditionTrue,
							Reason: autoscaling.Provisioned,
						})
						g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Checking if the AdmissionCheck is Ready", func() {
					behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady)
				})

				ginkgo.By("Checking if the workload is Admitted", func() {
					gomega.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, &updatedWl)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, managerClient, &updatedWl)
				})

				ginkgo.By("Setting the provisioning request as BookingExpired", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
						apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
							Type:   autoscaling.BookingExpired,
							Status: metav1.ConditionTrue,
							Reason: autoscaling.BookingExpired,
						})
						g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Checking if the admission check is still ready and workload is admitted", func() {
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(&updatedWl)).To(gomega.BeTrue())
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					behavioral.ConsistentlyAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady)
				})
			})
		})

		ginkgo.It("Should keep the provisioning config in sync", framework.SlowSpec, func() {
			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Checking that the provision request is created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that the provision requests content", func() {
				gomega.Expect(createdRequest.Spec.ProvisioningClassName).To(gomega.Equal("provisioning-class"))
				gomega.Expect(createdRequest.Spec.Parameters).To(gomega.BeComparableTo(map[string]autoscaling.Parameter{
					"p1":                "v1",
					"p2":                "v2",
					"ValidUntilSeconds": "0",
				}))
			})

			ginkgo.By("Changing the provisioning request config content", func() {
				updatedPRC := &kueue.ProvisioningRequestConfig{}
				prcKey := types.NamespacedName{Name: prc.Name}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, prcKey, updatedPRC)).Should(gomega.Succeed())
					updatedPRC.Spec.ProvisioningClassName = "provisioning-class-updated"
					updatedPRC.Spec.Parameters = map[string]kueue.Parameter{
						"p1": "v1updated",
						"p3": "v3",
					}
					g.Expect(k8sClient.Update(ctx, updatedPRC)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that the config values are propagated", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					err := k8sClient.Get(ctx, provReqKey, &createdRequest)
					g.Expect(err).To(gomega.Succeed())
					g.Expect(createdRequest.Spec.ProvisioningClassName).To(gomega.Equal("provisioning-class-updated"))
					g.Expect(createdRequest.Spec.Parameters).To(gomega.BeComparableTo(map[string]autoscaling.Parameter{
						"p1":                "v1updated",
						"p3":                "v3",
						"ValidUntilSeconds": "0",
					}))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Dropping a parameter from the provisioning request config", func() {
				updatedPRC := &kueue.ProvisioningRequestConfig{}
				prcKey := types.NamespacedName{Name: prc.Name}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, prcKey, updatedPRC)).Should(gomega.Succeed())
					updatedPRC.Spec.Parameters = map[string]kueue.Parameter{"p1": "v1updated"}
					g.Expect(k8sClient.Update(ctx, updatedPRC)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the dropped parameter leaves the request", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).To(gomega.Succeed())
					g.Expect(createdRequest.Spec.Parameters).To(gomega.BeComparableTo(map[string]autoscaling.Parameter{
						"p1":                "v1updated",
						"ValidUntilSeconds": "0",
					}))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Changing the provisioning request config used by the admission check", func() {
				updatedAC := &kueue.AdmissionCheck{}
				acKey := types.NamespacedName{Name: ac.Name}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, acKey, updatedAC)).Should(gomega.Succeed())
					updatedAC.Spec.Parameters.Name = prc2.Name
					g.Expect(k8sClient.Update(ctx, updatedAC)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that the config values are propagated", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).To(gomega.Succeed())
					g.Expect(createdRequest.Spec.ProvisioningClassName).To(gomega.Equal("provisioning-class2"))
					g.Expect(createdRequest.Spec.Parameters).To(gomega.BeComparableTo(map[string]autoscaling.Parameter{
						"p1":                "v1.2",
						"p2":                "v2.2",
						"ValidUntilSeconds": "0",
					}))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Changing the provisioning request config used by the admission check to a missing one", func() {
				updatedAC := &kueue.AdmissionCheck{}
				acKey := types.NamespacedName{Name: ac.Name}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, acKey, updatedAC)).Should(gomega.Succeed())
					updatedAC.Spec.Parameters.Name = "prov-config-missing"
					g.Expect(k8sClient.Update(ctx, updatedAC)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking no provision request is deleted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the admission check state indicates an inactive check", func() {
				behavioral.ExpectAdmissionCheckStateWithMessage(
					ctx, k8sClient, wlKey,
					ac.Name,
					kueue.CheckStatePending,
					provisioning.CheckInactiveMessage,
				)
			})
		})

		ginkgo.It("Should set the condition ready when a workload annotation overrides a config parameter", framework.SlowSpec, func() {
			ginkgo.By("Setting on the config the parameter the workload annotation also sets", func() {
				updatedPRC := &kueue.ProvisioningRequestConfig{}
				prcKey := types.NamespacedName{Name: prc.Name}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, prcKey, updatedPRC)).Should(gomega.Succeed())
					updatedPRC.Spec.Parameters = map[string]kueue.Parameter{
						"p1":                "v1",
						"p2":                "v2",
						"ValidUntilSeconds": "60",
					}
					g.Expect(k8sClient.Update(ctx, updatedPRC)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				// The controller reads the manager cache, so wait for it to see the new parameter.
				gomega.Eventually(func(g gomega.Gomega) {
					var cachedPRC kueue.ProvisioningRequestConfig
					g.Expect(managerClient.Get(ctx, prcKey, &cachedPRC)).Should(gomega.Succeed())
					g.Expect(cachedPRC.Spec.Parameters).Should(gomega.HaveKeyWithValue("ValidUntilSeconds", kueue.Parameter("60")))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Setting the provision request as Provisioned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					g.Expect(createdRequest.Spec.Parameters).Should(gomega.HaveKeyWithValue("ValidUntilSeconds", autoscaling.Parameter("0")))
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the admission check", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady,
					kueue.PodSetUpdate{
						Name: "ps1",
						Annotations: map[string]string{
							autoscaling.ProvisioningRequestPodAnnotationKey: provReqKey.Name,
							autoscaling.ProvisioningClassPodAnnotationKey:   prc.Spec.ProvisioningClassName,
						},
					},
					kueue.PodSetUpdate{
						Name: "ps2",
						Annotations: map[string]string{
							autoscaling.ProvisioningRequestPodAnnotationKey: provReqKey.Name,
							autoscaling.ProvisioningClassPodAnnotationKey:   prc.Spec.ProvisioningClassName,
						},
					},
				)
			})
		})

		ginkgo.It("Should let a running workload to continue after the provisioning request deleted", func() {
			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Checking that the provision request is created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the provision request as Provisioned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).To(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the admission check is ready", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady,
					kueue.PodSetUpdate{
						Name: "ps1",
						Annotations: map[string]string{
							autoscaling.ProvisioningRequestPodAnnotationKey: provReqKey.Name,
							autoscaling.ProvisioningClassPodAnnotationKey:   prc.Spec.ProvisioningClassName,
						},
					},
					kueue.PodSetUpdate{
						Name: "ps2",
						Annotations: map[string]string{
							autoscaling.ProvisioningRequestPodAnnotationKey: provReqKey.Name,
							autoscaling.ProvisioningClassPodAnnotationKey:   prc.Spec.ProvisioningClassName,
						},
					},
				)
			})

			ginkgo.By("Check the workload is admitted", func() {
				gomega.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, &updatedWl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &updatedWl)
			})

			ginkgo.By("Deleting the provision request", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Delete(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking provision request is deleted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			// We use this as a proxy check to verify that the workload remains admitted,
			// because the test suite does not run the workload controller
			ginkgo.By("Checking the admission check remains ready", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady)
			})

			ginkgo.By("Checking the provisioning request remains deleted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should keep the ready check and the provisioning request of an admitted workload when its config is missing, until capacity is revoked", func() {
			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Setting the provision request as Provisioned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).To(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Admitting the workload once the check is ready", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					state := admissioncheck.FindAdmissionCheck(updatedWl.Status.AdmissionChecks, kueue.AdmissionCheckReference(ac.Name))
					g.Expect(state).NotTo(gomega.BeNil())
					g.Expect(state.State).To(gomega.Equal(kueue.CheckStateReady))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, &updatedWl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &updatedWl)
			})

			ginkgo.By("Changing the provisioning request config used by the admission check to a missing one", func() {
				updatedAC := &kueue.AdmissionCheck{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ac), updatedAC)).Should(gomega.Succeed())
					updatedAC.Spec.Parameters.Name = "prov-config-missing"
					g.Expect(k8sClient.Update(ctx, updatedAC)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				// The controller reads the manager cache, so wait for it to see the missing config.
				gomega.Eventually(func(g gomega.Gomega) {
					var cachedAC kueue.AdmissionCheck
					g.Expect(managerClient.Get(ctx, client.ObjectKeyFromObject(ac), &cachedAC)).Should(gomega.Succeed())
					g.Expect(cachedAC.Spec.Parameters.Name).Should(gomega.Equal("prov-config-missing"))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that the check stays ready and the provisioning request is kept", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(&updatedWl)).To(gomega.BeTrue())
					state := admissioncheck.FindAdmissionCheck(updatedWl.Status.AdmissionChecks, kueue.AdmissionCheckReference(ac.Name))
					g.Expect(state).NotTo(gomega.BeNil())
					g.Expect(state.State).To(gomega.Equal(kueue.CheckStateReady))
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).To(gomega.Succeed())
					g.Expect(createdRequest.DeletionTimestamp).To(gomega.BeNil())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the provision request as CapacityRevoked", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).To(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.CapacityRevoked,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.CapacityRevoked,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that the workload is deactivated", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					g.Expect(workload.IsActive(&updatedWl)).To(gomega.BeFalse())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should not create a provisioning request when the check is added to the ClusterQueue of an admitted workload", func() {
			ginkgo.By("Removing the check from the ClusterQueue", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
					cq.Spec.AdmissionChecksStrategy = nil
					g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					g.Expect(updatedWl.Status.AdmissionChecks).To(gomega.BeEmpty())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Admitting the workload without the check", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
				gomega.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, &updatedWl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &updatedWl)
			})

			ginkgo.By("Adding the check to the ClusterQueue", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
					cq.Spec.AdmissionChecksStrategy = utiltestingapi.MakeClusterQueue("").AdmissionChecks(kueue.AdmissionCheckReference(ac.Name)).Obj().Spec.AdmissionChecksStrategy
					g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that the check is ready", func() {
				behavioral.ExpectAdmissionCheckStateWithMessage(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady, provisioning.AdmittedBeforeCheckMessage)
			})

			ginkgo.By("Checking that the workload stays admitted without a provisioning request", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(&updatedWl)).To(gomega.BeTrue())
					g.Expect(workload.IsEvicted(&updatedWl)).To(gomega.BeFalse())
					g.Expect(k8sClient.Get(ctx, provReqKey, &autoscaling.ProvisioningRequest{})).Should(utiltesting.BeNotFoundError())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})

		ginkgo.When("A second provisioning check is added", func() {
			var (
				ac2         *kueue.AdmissionCheck
				provReqKey2 types.NamespacedName
			)

			ginkgo.JustBeforeEach(func() {
				ac2 = utiltestingapi.MakeAdmissionCheck("ac-prov2").
					ControllerName(kueue.ProvisioningRequestControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "ProvisioningRequestConfig", prc2.Name).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, ac2)
				behavioral.ExpectAdmissionChecksToBeActive(ctx, k8sClient, ac2)
				provReqKey2 = types.NamespacedName{
					Namespace: ns.Name,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac2.Name), 1),
				}

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
					cq.Spec.AdmissionChecksStrategy.AdmissionChecks = append(
						cq.Spec.AdmissionChecksStrategy.AdmissionChecks,
						kueue.AdmissionCheckStrategyRule{Name: kueue.AdmissionCheckReference(ac2.Name)},
					)
					g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.AfterEach(func() {
				// The check keeps its in-use finalizer while the queue still lists it.
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
					cq.Spec.AdmissionChecksStrategy.AdmissionChecks = slices.DeleteFunc(cq.Spec.AdmissionChecksStrategy.AdmissionChecks,
						func(r kueue.AdmissionCheckStrategyRule) bool {
							return r.Name == kueue.AdmissionCheckReference(ac2.Name)
						})
					g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac2, true)
			})

			ginkgo.It("Should keep syncing the other checks after a ready check loses its request", func() {
				ginkgo.By("Setting the quota reservation to the workload", func() {
					integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
					behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStatePending)
					behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac2.Name, kueue.CheckStatePending)
				})

				ginkgo.By("Setting the first provisioning request as Provisioned", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).To(gomega.Succeed())
						apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
							Type:   autoscaling.Provisioned,
							Status: metav1.ConditionTrue,
							Reason: autoscaling.Provisioned,
						})
						g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady)
				})

				// A ready check gets no replacement request, so from here on the
				// first check has none while the second still has a pending one.
				ginkgo.By("Deleting the first provisioning request", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Delete(ctx, &createdRequest)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(utiltesting.BeNotFoundError())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Setting the second provisioning request as Provisioned", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, provReqKey2, &createdRequest)).To(gomega.Succeed())
						apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
							Type:   autoscaling.Provisioned,
							Status: metav1.ConditionTrue,
							Reason: autoscaling.Provisioned,
						})
						g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Checking both checks are ready", func() {
					behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac2.Name, kueue.CheckStateReady)
					behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady)
				})
			})
		})
	})

	ginkgo.When("Workload uses a provision admission check with BackoffLimitCount=1", func() {
		var (
			ns             *corev1.Namespace
			wlKey          types.NamespacedName
			ac             *kueue.AdmissionCheck
			prc            *kueue.ProvisioningRequestConfig
			rf             *kueue.ResourceFlavor
			cq             *kueue.ClusterQueue
			lq             *kueue.LocalQueue
			admission      *kueue.Admission
			createdRequest autoscaling.ProvisioningRequest
			updatedWl      kueue.Workload
		)
		ginkgo.JustBeforeEach(func() {
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "provisioning-")
			prc = baseConfig.Clone().RetryLimit(1).BaseBackoff(2).Obj()
			behavioral.MustCreate(ctx, k8sClient, prc)

			ac = utiltestingapi.MakeAdmissionCheck("ac-prov").
				ControllerName(kueue.ProvisioningRequestControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "ProvisioningRequestConfig", prc.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, ac)

			rf = utiltestingapi.MakeResourceFlavor("rf1").Label("ns1", "ns1v").Obj()
			behavioral.MustCreate(ctx, k8sClient, rf)

			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf.Name).
					Resource(resourceGPU, "5", "5").Obj()).
				Cohort("cohort").
				AdmissionChecks(kueue.AdmissionCheckReference(ac.Name)).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq)
			behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).
						Request(corev1.ResourceCPU, "1").
						Image("image").
						Obj(),
					*utiltestingapi.MakePodSet("ps2", 6).
						Request(corev1.ResourceCPU, "500m").
						Request(customResourceOne, "1").
						Limit(customResourceOne, "1").
						Image("image").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			wlKey = client.ObjectKeyFromObject(wl)
			admission = utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(
					utiltestingapi.MakePodSetAssignment("ps1").
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "3").
						Count(3).
						Obj(),
					utiltestingapi.MakePodSetAssignment("ps2").
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "2").
						Count(4).
						Obj(),
				).
				Obj()
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prc, true)
		})

		ginkgo.It("Admission checks for an evicted workload are Pending", framework.SlowSpec, func() {
			// Repro for https://github.com/kubernetes-sigs/kueue/issues/5129
			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Setting the provision request-1 as Failed", func() {
				provReqKey := types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Failed,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Failed,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the Workload is Evicted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					_, evicted := workload.IsEvictedByAdmissionCheck(&updatedWl)
					g.Expect(evicted).To(gomega.BeTrue())
				}, behavioral.Timeout, time.Millisecond).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the AdmissionChecks are reset to Pending and remain this way", func() {
				behavioral.ConsistentlyAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStatePending)
			})
		})

		ginkgo.It("Should retry if a ProvisioningRequest fails, then succeed if the second Provisioning request succeeds", framework.SlowSpec, func() {
			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Setting the provision request-1 as Failed", func() {
				provReqKey := types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Failed,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Failed,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the Workload is Evicted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					_, evicted := workload.IsEvictedByAdmissionCheck(&updatedWl)
					g.Expect(evicted).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the AdmissionCheck reset to Pending", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStatePending)
			})

			ginkgo.By("Checking the AdmissionCheck retry count with info preserved", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					check := admissioncheck.FindAdmissionCheck(updatedWl.Status.AdmissionChecks, kueue.AdmissionCheckReference(ac.Name))
					// Retry info is preserved across eviction
					g.Expect(check.RequeueAfterSeconds).ToNot(gomega.BeNil())
					g.Expect(check.RetryCount).ToNot(gomega.BeNil())
					g.Expect(*check.RetryCount).To(gomega.Equal(int32(1)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the failed provision request-1 is deleted", func() {
				provReqKey := types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Simulating job controller clearing quota reservation (Requeued=False, QuotaReserved=False)", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					// Simulate job controller behavior: set both Requeued=False and QuotaReserved=False
					apimeta.SetStatusCondition(&updatedWl.Status.Conditions, metav1.Condition{
						Type:   kueue.WorkloadRequeued,
						Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadEvictedByAdmissionCheck,
					})
					apimeta.SetStatusCondition(&updatedWl.Status.Conditions, metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadEvictedByAdmissionCheck,
					})
					g.Expect(k8sClient.Status().Update(ctx, &updatedWl)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the workload is requeued after RequeueAfterSeconds", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					g.Expect(updatedWl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadRequeued))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Checking the provision request-2 exists", func() {
				gomega.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
				provReqKey := types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 2),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the provision request-2 as Provisioned", func() {
				provReqKey := types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 2),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the admission check is ready", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady)
			})
		})

		ginkgo.It("Should retry if a ProvisioningRequest fails, then reject AdmissionCheck if the second ProvisioningRequest fails", framework.SlowSpec, func() {
			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Setting the provision request-1 as Failed", func() {
				provReqKey := types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Failed,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Failed,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the Workload is Evicted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					_, evicted := workload.IsEvictedByAdmissionCheck(&updatedWl)
					g.Expect(evicted).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the AdmissionCheck reset to Pending", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStatePending)
			})

			ginkgo.By("Checking the AdmissionCheck retry count with info preserved", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					check := admissioncheck.FindAdmissionCheck(updatedWl.Status.AdmissionChecks, kueue.AdmissionCheckReference(ac.Name))
					// Retry info is preserved across eviction
					g.Expect(check.RequeueAfterSeconds).ToNot(gomega.BeNil())
					g.Expect(check.RetryCount).ToNot(gomega.BeNil())
					g.Expect(*check.RetryCount).To(gomega.Equal(int32(1)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the failed provision request-1 is deleted", func() {
				provReqKey := types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Simulating job controller clearing quota reservation (Requeued=False, QuotaReserved=False)", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					// Simulate job controller behavior: set both Requeued=False and QuotaReserved=False
					apimeta.SetStatusCondition(&updatedWl.Status.Conditions, metav1.Condition{
						Type:   kueue.WorkloadRequeued,
						Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadEvictedByAdmissionCheck,
					})
					apimeta.SetStatusCondition(&updatedWl.Status.Conditions, metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadEvictedByAdmissionCheck,
					})
					g.Expect(k8sClient.Status().Update(ctx, &updatedWl)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the workload is requeued after RequeueAfterSeconds", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					g.Expect(updatedWl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadRequeued))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Checking the provision request-2 exists", func() {
				gomega.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
				provReqKey := types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 2),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the provision request-2 as Failed", func() {
				provReqKey := types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 2),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Failed,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Failed,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking if the workload is deactivated, once had Rejected status in the status.admissionCheck[*] field, an event is emitted and a metric is increased", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					wantState := kueue.AdmissionCheckState{
						Name:    kueue.AdmissionCheckReference(ac.Name),
						State:   kueue.CheckStatePending,
						Message: "Reset to Pending after eviction. Previously: Rejected",
					}
					if !features.Enabled(features.WorkloadRequestUseMergePatch) {
						wantState.RetryCount = new(int32(1))
					}
					g.Expect(updatedWl.Status.AdmissionChecks).To(gomega.ContainElement(gomega.BeComparableTo(wantState,
						cmpopts.IgnoreFields(kueue.AdmissionCheckState{}, "LastTransitionTime", "PodSetUpdates", "RequeueAfterSeconds"))))
					g.Expect(workload.IsActive(&updatedWl)).To(gomega.BeFalse())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectEventAppeared(ctx, k8sClient, eventsv1.Event{
					Reason: "AdmissionCheckRejected",
					Type:   corev1.EventTypeWarning,
					Note:   fmt.Sprintf(`Deactivated due to AdmissionCheck in Rejected state: %q`, ac.Name),
				})

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())

					g.Expect(workload.IsEvictedByDeactivation(&updatedWl)).To(gomega.BeTrue())
					behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, "Deactivated", "AdmissionCheck", "", 1)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should retry when a ProvisioningRequest is in BookingExpired stated, then succeed if the second Provisioning request succeeds", framework.SlowSpec, func() {
			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Setting the provision request-1 as BookingExpired", func() {
				provReqKey := types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.BookingExpired,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.BookingExpired,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the Workload is Evicted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					_, evicted := workload.IsEvictedByAdmissionCheck(&updatedWl)
					g.Expect(evicted).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the AdmissionCheck reset to Pending", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStatePending)
			})

			ginkgo.By("Checking the AdmissionCheck retry count with info preserved", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					check := admissioncheck.FindAdmissionCheck(updatedWl.Status.AdmissionChecks, kueue.AdmissionCheckReference(ac.Name))
					// Retry info is preserved across eviction
					g.Expect(check.RequeueAfterSeconds).ToNot(gomega.BeNil())
					g.Expect(check.RetryCount).ToNot(gomega.BeNil())
					g.Expect(*check.RetryCount).To(gomega.Equal(int32(1)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Simulating job controller clearing quota reservation (Requeued=False, QuotaReserved=False)", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					// Simulate job controller behavior: set both Requeued=False and QuotaReserved=False
					apimeta.SetStatusCondition(&updatedWl.Status.Conditions, metav1.Condition{
						Type:   kueue.WorkloadRequeued,
						Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadEvictedByAdmissionCheck,
					})
					apimeta.SetStatusCondition(&updatedWl.Status.Conditions, metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadEvictedByAdmissionCheck,
					})
					g.Expect(k8sClient.Status().Update(ctx, &updatedWl)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the workload is requeued after RequeueAfterSeconds", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					g.Expect(updatedWl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadRequeued))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Checking the provision request-2 exists", func() {
				gomega.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
				provReqKey := types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 2),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the provision request-2 as Provisioned", func() {
				provReqKey := types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 2),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the admission check is ready", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady)
			})
		})
	})

	ginkgo.When("Workload uses a provision admission check with BackoffLimitCount=2", func() {
		var (
			ns             *corev1.Namespace
			wlKey          types.NamespacedName
			ac             *kueue.AdmissionCheck
			prc            *kueue.ProvisioningRequestConfig
			rf             *kueue.ResourceFlavor
			cq             *kueue.ClusterQueue
			lq             *kueue.LocalQueue
			admission      *kueue.Admission
			createdRequest autoscaling.ProvisioningRequest
			updatedWl      kueue.Workload
			provReqKey     types.NamespacedName
		)
		ginkgo.JustBeforeEach(func() {
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "provisioning-")

			prc = baseConfig.Clone().RetryLimit(2).BaseBackoff(2).Obj()
			behavioral.MustCreate(ctx, k8sClient, prc)

			ac = utiltestingapi.MakeAdmissionCheck("ac-prov").
				ControllerName(kueue.ProvisioningRequestControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "ProvisioningRequestConfig", prc.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, ac)

			rf = utiltestingapi.MakeResourceFlavor("rf1").Obj()
			behavioral.MustCreate(ctx, k8sClient, rf)

			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf.Name).
					Resource(resourceGPU, "5").Obj()).
				AdmissionChecks(kueue.AdmissionCheckReference(ac.Name)).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq)
			behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).
						Request(corev1.ResourceCPU, "1").
						Image("image").
						Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			wlKey = client.ObjectKeyFromObject(wl)
			admission = utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment("ps1").
					Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "3").
					Count(3).
					Obj()).
				Obj()
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prc, true)
		})

		ginkgo.It("Should retry twice if a ProvisioningRequest fails twice", framework.SlowSpec, func() {
			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Setting the provision request-1 as Failed", func() {
				provReqKey = types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Failed,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Failed,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the Workload is Evicted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					_, evicted := workload.IsEvictedByAdmissionCheck(&updatedWl)
					g.Expect(evicted).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the AdmissionCheck reset to Pending", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStatePending)
			})

			ginkgo.By("Checking the AdmissionCheck retry count with info preserved", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					check := admissioncheck.FindAdmissionCheck(updatedWl.Status.AdmissionChecks, kueue.AdmissionCheckReference(ac.Name))
					// Retry info is preserved across eviction
					g.Expect(check.RequeueAfterSeconds).ToNot(gomega.BeNil())
					g.Expect(check.RetryCount).ToNot(gomega.BeNil())
					g.Expect(*check.RetryCount).To(gomega.Equal(int32(1)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the failed provision request-1 is deleted", func() {
				provReqKey = types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Checking the provision request-2 exists", func() {
				gomega.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
				provReqKey = types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 2),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the provision request-2 as Failed", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Failed,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Failed,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the Workload is Evicted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).To(gomega.Succeed())
					_, evicted := workload.IsEvictedByAdmissionCheck(&updatedWl)
					g.Expect(evicted).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the AdmissionCheck reset to Pending", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStatePending)
			})

			ginkgo.By("Checking the AdmissionCheck retry count with info preserved", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					check := admissioncheck.FindAdmissionCheck(updatedWl.Status.AdmissionChecks, kueue.AdmissionCheckReference(ac.Name))
					// Retry info is preserved across eviction
					g.Expect(check.RequeueAfterSeconds).ToNot(gomega.BeNil())
					g.Expect(check.RetryCount).ToNot(gomega.BeNil())
					g.Expect(*check.RetryCount).To(gomega.Equal(int32(2)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the failed provision request-2 is deleted", func() {
				provReqKey = types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 2),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Checking the provision request-3 exists", func() {
				provReqKey = types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 3),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("A workload is using a provision request with enabled PodSetMergePolicy", func() {
		var (
			ns             *corev1.Namespace
			wlKey          types.NamespacedName
			provReqKey     types.NamespacedName
			ac             *kueue.AdmissionCheck
			prc            *kueue.ProvisioningRequestConfig
			rf             *kueue.ResourceFlavor
			workerFlavor   *kueue.ResourceFlavor
			cq             *kueue.ClusterQueue
			lq             *kueue.LocalQueue
			admission      *kueue.Admission
			createdRequest autoscaling.ProvisioningRequest
			updatedWl      kueue.Workload
		)

		ginkgo.JustBeforeEach(func() {
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "provisioning-")

			prc = baseConfig.Clone().
				RetryLimit(0).
				PodSetMergePolicy(kueue.IdenticalWorkloadSchedulingRequirements).
				PodSetUpdate(kueue.ProvisioningRequestPodSetUpdates{
					NodeSelector: []kueue.ProvisioningRequestPodSetUpdatesNodeSelector{{
						Key:                              "provisioned-node",
						ValueFromProvisioningClassDetail: "node-pool",
					}},
				}).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, prc)

			ac = utiltestingapi.MakeAdmissionCheck("ac-prov").
				ControllerName(kueue.ProvisioningRequestControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "ProvisioningRequestConfig", "prov-config").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, ac)

			rf = utiltestingapi.MakeResourceFlavor(flavorOnDemand).NodeLabel("ns1", "ns1v").Obj()
			behavioral.MustCreate(ctx, k8sClient, rf)

			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf.Name).
					Resource(resourceGPU, "5", "5").Obj()).
				Cohort("cohort").
				AdmissionChecks(kueue.AdmissionCheckReference(ac.Name)).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq)
			behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("master", 1).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "2Gi").
						Image("image").
						Labels(map[string]string{"role": "master"}).
						Obj(),
					*utiltestingapi.MakePodSet("worker", 4).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "2Gi").
						Image("image").
						Labels(map[string]string{"role": "worker"}).
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			wlKey = client.ObjectKeyFromObject(wl)
			provReqKey = types.NamespacedName{
				Namespace: wlKey.Namespace,
				Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
			}

			admission = utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(
					utiltestingapi.MakePodSetAssignment("master").
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1").
						Assignment(corev1.ResourceMemory, kueue.ResourceFlavorReference(rf.Name), "2Gi").
						Obj(),
					utiltestingapi.MakePodSetAssignment("worker").
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1").
						Assignment(corev1.ResourceMemory, kueue.ResourceFlavorReference(rf.Name), "2Gi").
						Count(2).
						Obj(),
				).
				Obj()
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, workerFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prc, true)
		})

		ginkgo.It("Should merge similar PodSets into one PodTemplate, PodSetMergePolicy is IdenticalWorkloadSchedulingRequirements", func() {
			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Checking that the provision request is created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ignoreContainersDefaults := cmpopts.IgnoreFields(corev1.Container{}, "TerminationMessagePath", "TerminationMessagePolicy", "ImagePullPolicy")
			ginkgo.By("Checking that the provision requests content", func() {
				gomega.Expect(createdRequest.Spec.ProvisioningClassName).To(gomega.Equal("provisioning-class"))
				gomega.Expect(createdRequest.Spec.PodSets).To(gomega.HaveLen(1))
				gomega.Expect(createdRequest.ObjectMeta.GetLabels()).To(gomega.BeComparableTo(map[string]string{constants.ManagedByKueueLabelKey: constants.ManagedByKueueLabelValue}))

				mergedPodSet := createdRequest.Spec.PodSets[0]
				gomega.Expect(mergedPodSet.Count).To(gomega.Equal(int32(3)))
				gomega.Expect(mergedPodSet.PodTemplateRef.Name).NotTo(gomega.BeEmpty())

				mergedTemplate := &corev1.PodTemplate{}
				templateKey := types.NamespacedName{
					Namespace: createdRequest.Namespace,
					Name:      mergedPodSet.PodTemplateRef.Name,
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, templateKey, mergedTemplate)).Should(gomega.Succeed())
					g.Expect(metav1.IsControlledBy(mergedTemplate, &createdRequest)).To(
						gomega.BeTrue(),
						"expected PodTemplate to be controlled by ProvisioningRequest, got ownerReferences: %+v",
						mergedTemplate.OwnerReferences,
					)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(k8sClient.Get(ctx, wlKey, &updatedWl)).Should(gomega.Succeed())
				gomega.Expect(mergedTemplate.Template.Spec.Containers).To(gomega.BeComparableTo(updatedWl.Spec.PodSets[0].Template.Spec.Containers, ignoreContainersDefaults))
				gomega.Expect(mergedTemplate.Template.Spec.NodeSelector).To(gomega.BeComparableTo(map[string]string{"ns1": "ns1v"}))
				gomega.Expect(mergedTemplate.ObjectMeta.GetLabels()).To(gomega.BeComparableTo(map[string]string{constants.ManagedByKueueLabelKey: constants.ManagedByKueueLabelValue}))
			})

			ginkgo.By("Removing the quota reservation from the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, nil)
			})
		})

		ginkgo.It("Should keep a PodSet with a GPU only in its limits apart from a PodSet without one", func() {
			gpuWl := utiltestingapi.MakeWorkload("wl-gpu", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("launcher", 1).
						Request(corev1.ResourceCPU, "1").
						Image("image").
						Obj(),
					*utiltestingapi.MakePodSet("worker", 2).
						Request(corev1.ResourceCPU, "1").
						Limit(resourceGPU, "1").
						Image("image").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, gpuWl)
			gpuWlKey := client.ObjectKeyFromObject(gpuWl)
			gpuReqKey := types.NamespacedName{
				Namespace: gpuWlKey.Namespace,
				Name:      provisioning.ProvisioningRequestName(gpuWlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
			}

			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, gpuWlKey, utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
					PodSets(
						utiltestingapi.MakePodSetAssignment("launcher").
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1").
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "2").
							Assignment(resourceGPU, kueue.ResourceFlavorReference(rf.Name), "2").
							Count(2).
							Obj(),
					).
					Obj())
			})

			ginkgo.By("Checking that the worker has a PodTemplate of its own, requesting the GPU", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, gpuReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(createdRequest.Spec.PodSets).To(gomega.HaveLen(2))
				gomega.Expect(createdRequest.Spec.PodSets[1].Count).To(gomega.Equal(int32(2)))

				workerTemplate := &corev1.PodTemplate{}
				workerTemplateKey := types.NamespacedName{
					Namespace: createdRequest.Namespace,
					Name:      createdRequest.Spec.PodSets[1].PodTemplateRef.Name,
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, workerTemplateKey, workerTemplate)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(workerTemplate.Template.Spec.Containers[0].Resources.Requests).To(gomega.HaveKey(resourceGPU))
			})
		})

		ginkgo.It("Should keep PodSets with different RuntimeClass overheads in separate PodTemplates", func() {
			smallOverhead := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}
			largeOverhead := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}
			// Like the Pods of a group, the PodSets carry the overhead of their RuntimeClass.
			rcWl := utiltestingapi.MakeWorkload("wl-runtime-class", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("small", 1).
						Request(corev1.ResourceCPU, "1").
						RuntimeClass("runc-small").
						PodOverHead(smallOverhead).
						Image("image").
						Obj(),
					*utiltestingapi.MakePodSet("large", 1).
						Request(corev1.ResourceCPU, "1").
						RuntimeClass("runc-large").
						PodOverHead(largeOverhead).
						Image("image").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rcWl)
			rcWlKey := client.ObjectKeyFromObject(rcWl)
			rcReqKey := types.NamespacedName{
				Namespace: rcWlKey.Namespace,
				Name:      provisioning.ProvisioningRequestName(rcWlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
			}

			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, rcWlKey, utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
					PodSets(
						utiltestingapi.MakePodSetAssignment("small").
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1100m").
							Obj(),
						utiltestingapi.MakePodSetAssignment("large").
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1500m").
							Obj(),
					).
					Obj())
			})

			ginkgo.By("Checking that the large PodSet has a PodTemplate of its own, with its overhead", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, rcReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(createdRequest.Spec.PodSets).To(gomega.BeComparableTo([]autoscaling.PodSet{
					{PodTemplateRef: autoscaling.Reference{Name: fmt.Sprintf("ppt-%s-small", rcReqKey.Name)}, Count: 1},
					{PodTemplateRef: autoscaling.Reference{Name: fmt.Sprintf("ppt-%s-large", rcReqKey.Name)}, Count: 1},
				}))

				largeTemplate := &corev1.PodTemplate{}
				largeTemplateKey := types.NamespacedName{
					Namespace: createdRequest.Namespace,
					Name:      createdRequest.Spec.PodSets[1].PodTemplateRef.Name,
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, largeTemplateKey, largeTemplate)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(largeTemplate.Template.Spec.Overhead).To(gomega.BeComparableTo(largeOverhead))
			})
		})

		expectNodeSelector := func(podSet autoscaling.PodSet, want map[string]string) {
			ginkgo.GinkgoHelper()
			template := &corev1.PodTemplate{}
			templateKey := types.NamespacedName{
				Namespace: createdRequest.Namespace,
				Name:      podSet.PodTemplateRef.Name,
			}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, templateKey, template)).Should(gomega.Succeed())
				g.Expect(template.Template.Spec.NodeSelector).To(gomega.BeComparableTo(want))
				g.Expect(metav1.IsControlledBy(template, &createdRequest)).To(
					gomega.BeTrue(),
					"expected PodTemplate to be controlled by ProvisioningRequest, got ownerReferences: %+v",
					template.OwnerReferences,
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		ginkgo.It("Should keep PodSets in separate PodTemplates when their flavors have different node labels", func() {
			workerFlavor = utiltestingapi.MakeResourceFlavor("worker-flavor").NodeLabel("ns1", "ns1-worker").Obj()
			behavioral.MustCreate(ctx, k8sClient, workerFlavor)

			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
					PodSets(
						utiltestingapi.MakePodSetAssignment("master").
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1").
							Assignment(corev1.ResourceMemory, kueue.ResourceFlavorReference(rf.Name), "2Gi").
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(workerFlavor.Name), "1").
							Assignment(corev1.ResourceMemory, kueue.ResourceFlavorReference(workerFlavor.Name), "2Gi").
							Count(2).
							Obj(),
					).
					Obj())
			})

			ginkgo.By("Checking that the provision request is created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that each PodSet requests capacity on the nodes of its flavor", func() {
				gomega.Expect(createdRequest.Spec.PodSets).To(gomega.HaveLen(2))
				gomega.Expect(createdRequest.Spec.PodSets[0].Count).To(gomega.Equal(int32(1)))
				expectNodeSelector(createdRequest.Spec.PodSets[0], map[string]string{"ns1": "ns1v"})
				gomega.Expect(createdRequest.Spec.PodSets[1].Count).To(gomega.Equal(int32(2)))
				expectNodeSelector(createdRequest.Spec.PodSets[1], map[string]string{"ns1": "ns1-worker"})
			})

			ginkgo.By("Removing the quota reservation from the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, nil)
			})
		})

		ginkgo.It("Should merge PodSets into one PodTemplate when different flavors have the same node labels", func() {
			workerFlavor = utiltestingapi.MakeResourceFlavor("worker-flavor").NodeLabel("ns1", "ns1v").Obj()
			behavioral.MustCreate(ctx, k8sClient, workerFlavor)

			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
					PodSets(
						utiltestingapi.MakePodSetAssignment("master").
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1").
							Assignment(corev1.ResourceMemory, kueue.ResourceFlavorReference(rf.Name), "2Gi").
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(workerFlavor.Name), "1").
							Assignment(corev1.ResourceMemory, kueue.ResourceFlavorReference(workerFlavor.Name), "2Gi").
							Count(2).
							Obj(),
					).
					Obj())
			})

			ginkgo.By("Checking that the provision request is created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that the PodSets share one PodTemplate", func() {
				gomega.Expect(createdRequest.Spec.PodSets).To(gomega.HaveLen(1))
				gomega.Expect(createdRequest.Spec.PodSets[0].Count).To(gomega.Equal(int32(3)))
				expectNodeSelector(createdRequest.Spec.PodSets[0], map[string]string{"ns1": "ns1v"})
			})

			ginkgo.By("Removing the quota reservation from the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, nil)
			})
		})

		ginkgo.It("Should keep a PodSet with a sidecar apart from a PodSet whose init container runs to completion", func() {
			sidecarWl := utiltestingapi.MakeWorkload("wl-sidecar", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("ordinary", 1).
						Request(corev1.ResourceCPU, "1").
						InitContainers(*utiltesting.MakeContainer().Name("init").Image("image").WithResourceReq(corev1.ResourceCPU, "1").Obj()).
						Image("image").
						Obj(),
					*utiltestingapi.MakePodSet("sidecar", 2).
						Request(corev1.ResourceCPU, "1").
						InitContainers(*utiltesting.MakeContainer().Name("init").Image("image").WithResourceReq(corev1.ResourceCPU, "1").AsSidecar().Obj()).
						Image("image").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, sidecarWl)
			sidecarWlKey := client.ObjectKeyFromObject(sidecarWl)
			sidecarReqKey := types.NamespacedName{
				Namespace: sidecarWlKey.Namespace,
				Name:      provisioning.ProvisioningRequestName(sidecarWlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
			}

			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, sidecarWlKey, utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
					PodSets(
						utiltestingapi.MakePodSetAssignment("ordinary").
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1").
							Obj(),
						utiltestingapi.MakePodSetAssignment("sidecar").
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "4").
							Count(2).
							Obj(),
					).
					Obj())
			})

			ginkgo.By("Checking that the sidecar PodSet has a PodTemplate of its own, with the sidecar", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, sidecarReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(createdRequest.Spec.PodSets).To(gomega.BeComparableTo([]autoscaling.PodSet{
					{PodTemplateRef: autoscaling.Reference{Name: fmt.Sprintf("ppt-%s-ordinary", sidecarReqKey.Name)}, Count: 1},
					{PodTemplateRef: autoscaling.Reference{Name: fmt.Sprintf("ppt-%s-sidecar", sidecarReqKey.Name)}, Count: 2},
				}))

				sidecarTemplate := &corev1.PodTemplate{}
				sidecarTemplateKey := types.NamespacedName{
					Namespace: createdRequest.Namespace,
					Name:      createdRequest.Spec.PodSets[1].PodTemplateRef.Name,
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, sidecarTemplateKey, sidecarTemplate)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				ignoreContainersDefaults := cmpopts.IgnoreFields(corev1.Container{}, "TerminationMessagePath", "TerminationMessagePolicy", "ImagePullPolicy")
				gomega.Expect(sidecarTemplate.Template.Spec.InitContainers).To(gomega.BeComparableTo(sidecarWl.Spec.PodSets[1].Template.Spec.InitContainers, ignoreContainersDefaults))
			})

			ginkgo.By("Removing the quota reservation from the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, sidecarWlKey, nil)
			})
		})

		ginkgo.It("Should update every merged PodSet once the ProvisioningRequest is provisioned", func() {
			ginkgo.By("Setting the quota reservation to the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			})

			ginkgo.By("Checking the request merged both PodSets into one", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					g.Expect(createdRequest.Spec.PodSets).Should(gomega.BeComparableTo([]autoscaling.PodSet{
						{PodTemplateRef: autoscaling.Reference{Name: fmt.Sprintf("ppt-%s-master", provReqKey.Name)}, Count: 3},
					}))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the provision request as Provisioned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					createdRequest.Status.ProvisioningClassDetails = map[string]autoscaling.Detail{
						"node-pool": "pool-xyz",
					}
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that both merged PodSets carry the whole update", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady,
					kueue.PodSetUpdate{
						Name: "master",
						Annotations: map[string]string{
							autoscaling.ProvisioningRequestPodAnnotationKey: provReqKey.Name,
							autoscaling.ProvisioningClassPodAnnotationKey:   prc.Spec.ProvisioningClassName,
						},
						NodeSelector: map[string]string{"provisioned-node": "pool-xyz"},
					},
					kueue.PodSetUpdate{
						Name: "worker",
						Annotations: map[string]string{
							autoscaling.ProvisioningRequestPodAnnotationKey: provReqKey.Name,
							autoscaling.ProvisioningClassPodAnnotationKey:   prc.Spec.ProvisioningClassName,
						},
						NodeSelector: map[string]string{"provisioned-node": "pool-xyz"},
					},
				)
			})

			ginkgo.By("Removing the quota reservation from the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, nil)
			})
		})
	})

	// These specs exercise the ProvisioningRequest side of elastic Jobs:
	// a scale-up admits a replacement Workload that
	// points back at the previously admitted origin slice via the
	// kueue.x-k8s.io/workload-slice-replacement-for annotation, and the
	// provisioning controller must only ask the cluster-autoscaler for the
	// incremental capacity beyond what the origin already holds. Regression
	// coverage for a bug where a scale-down fully covered by the origins
	// admission produced a ProvisioningRequest with an empty (invalid)
	// Spec.PodSets instead of being treated as NoRequestNeeded.
	ginkgo.When("A replacement workload slice reuses capacity from its previous admission", func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesForProvisioningRequests, true)
		})

		var (
			ns  *corev1.Namespace
			ac  *kueue.AdmissionCheck
			prc *kueue.ProvisioningRequestConfig
			rf  *kueue.ResourceFlavor
			cq  *kueue.ClusterQueue
			lq  *kueue.LocalQueue
		)

		ginkgo.JustBeforeEach(func() {
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "provisioning-slices-")

			prc = baseConfig.Clone().RetryLimit(0).Obj()
			behavioral.MustCreate(ctx, k8sClient, prc)

			ac = utiltestingapi.MakeAdmissionCheck("ac-prov-slices").
				ControllerName(kueue.ProvisioningRequestControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "ProvisioningRequestConfig", prc.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, ac)

			rf = utiltestingapi.MakeResourceFlavor(flavorOnDemand).Obj()
			behavioral.MustCreate(ctx, k8sClient, rf)

			cq = utiltestingapi.MakeClusterQueue("cluster-queue-slices").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf.Name).
					Resource(corev1.ResourceCPU, "10").Obj()).
				AdmissionChecks(kueue.AdmissionCheckReference(ac.Name)).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq)
			behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prc, true)
		})

		// admitOriginSlice creates a Workload standing in for an elastic Jobs
		// first workload slice and drives it all the way to Admitted: quota
		// reserved, its ProvisioningRequest accepted and provisioned, so the
		// admission check goes Ready. This mirrors what a real cluster does
		// end-to-end and gives later specs a genuinely admitted predecessor to
		// subtract from.
		admitOriginSlice := func(name string, count int) *kueue.Workload {
			ginkgo.GinkgoHelper()
			origin := utiltestingapi.MakeWorkload(name, ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Annotations(map[string]string{
					workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue,
					kueue.WorkloadSliceNameAnnotation:    name,
				}).
				PodSets(*utiltestingapi.MakePodSet("workers", count).
					Request(corev1.ResourceCPU, "1").
					Image("image").
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, origin)

			originAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment("workers").
					Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), strconv.Itoa(count)).
					Count(int32(count)).
					Obj()).
				Obj()
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(origin), originAdmission)

			originProvReqKey := types.NamespacedName{
				Namespace: ns.Name,
				Name:      provisioning.ProvisioningRequestName(origin.Name, kueue.AdmissionCheckReference(ac.Name), 1),
			}
			gomega.Eventually(func(g gomega.Gomega) {
				var originRequest autoscaling.ProvisioningRequest
				g.Expect(k8sClient.Get(ctx, originProvReqKey, &originRequest)).Should(gomega.Succeed())
				apimeta.SetStatusCondition(&originRequest.Status.Conditions, metav1.Condition{
					Type:   autoscaling.Accepted,
					Status: metav1.ConditionTrue,
					Reason: "Reason",
				})
				apimeta.SetStatusCondition(&originRequest.Status.Conditions, metav1.Condition{
					Type:   autoscaling.Provisioned,
					Status: metav1.ConditionTrue,
					Reason: autoscaling.Provisioned,
				})
				g.Expect(k8sClient.Status().Update(ctx, &originRequest)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, origin)
			return origin
		}

		makeReplacement := func(origin *kueue.Workload, count int) *kueue.Workload {
			ginkgo.GinkgoHelper()
			replacement := utiltestingapi.MakeWorkload("replacement", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Annotations(map[string]string{
					workloadslicing.WorkloadSliceReplacementFor: string(workload.Key(origin)),
					workloadslicing.EnabledAnnotationKey:        workloadslicing.EnabledAnnotationValue,
					kueue.WorkloadSliceNameAnnotation:           workloadslicing.SliceName(origin),
				}).
				PodSets(*utiltestingapi.MakePodSet("workers", count).
					Request(corev1.ResourceCPU, "1").
					Image("image").
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, replacement)
			return replacement
		}

		ginkgo.It("Should mark the admission check ready without creating a provisioning request when the replacement is fully covered", framework.SlowSpec, func() {
			ginkgo.By("admitting an origin slice with 3 workers")
			origin := admitOriginSlice("origin", 3)

			ginkgo.By("creating a replacement slice that scales down to 2 workers")
			replacement := makeReplacement(origin, 2)
			replacementKey := client.ObjectKeyFromObject(replacement)

			ginkgo.By("setting the quota reservation on the replacement slice", func() {
				replacementAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment("workers").
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "2").
						Count(2).
						Obj()).
					Obj()
				integration.SetQuotaReservation(ctx, k8sClient, replacementKey, replacementAdmission)
			})

			ginkgo.By("checking that no provisioning request is created for the replacement, since its 2 workers are already covered by the origin's 3", func() {
				replacementProvReqKey := types.NamespacedName{
					Namespace: ns.Name,
					Name:      provisioning.ProvisioningRequestName(replacement.Name, kueue.AdmissionCheckReference(ac.Name), 1),
				}
				var createdRequest autoscaling.ProvisioningRequest
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, replacementProvReqKey, &createdRequest)).Should(utiltesting.BeNotFoundError())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			ginkgo.By("checking the admission check is Ready because no incremental capacity is needed", func() {
				behavioral.ExpectAdmissionCheckStateWithMessage(ctx, k8sClient, replacementKey, ac.Name, kueue.CheckStateReady, provisioning.NoRequestNeeded)
			})

			ginkgo.By("checking the replacement slice becomes admitted despite never getting its own provisioning request", func() {
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, replacement)
			})
		})

		ginkgo.It("Should request only the incremental PodSet count when the replacement scales beyond the previous admission", framework.SlowSpec, func() {
			ginkgo.By("admitting an origin slice with 2 workers")
			origin := admitOriginSlice("origin", 2)

			ginkgo.By("creating a replacement slice that scales up to 5 workers")
			replacement := makeReplacement(origin, 5)
			replacementKey := client.ObjectKeyFromObject(replacement)

			ginkgo.By("setting the quota reservation on the replacement slice", func() {
				replacementAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment("workers").
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "5").
						Count(5).
						Obj()).
					Obj()
				integration.SetQuotaReservation(ctx, k8sClient, replacementKey, replacementAdmission)
			})

			ginkgo.By("checking that the provisioning request only asks for the 3 new workers, not all 5", func() {
				replacementProvReqKey := types.NamespacedName{
					Namespace: ns.Name,
					Name:      provisioning.ProvisioningRequestName(replacement.Name, kueue.AdmissionCheckReference(ac.Name), 1),
				}
				var createdRequest autoscaling.ProvisioningRequest
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, replacementProvReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(createdRequest.Spec.PodSets).To(gomega.HaveLen(1))
				gomega.Expect(createdRequest.Spec.PodSets[0].Count).To(gomega.Equal(int32(3)))
			})
		})
	})
})

var _ = ginkgo.Describe("ProvisioningRequestConfig retry strategy validation", ginkgo.Label("controller:provisioning", "area:admissionchecks", "feature:provisioning"), func() {
	baseConfig := utiltestingapi.MakeProvisioningRequestConfig("prov-config-validation").ProvisioningClass("provisioning-class")

	ginkgo.DescribeTable("Creating a ProvisioningRequestConfig with a retry strategy field",
		func(prc *kueue.ProvisioningRequestConfig, wantInvalid bool) {
			if wantInvalid {
				gomega.Expect(k8sClient.Create(ctx, prc)).Should(utiltesting.BeInvalidError())
				return
			}
			behavioral.MustCreate(ctx, k8sClient, prc)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prc, true)
			})
		},
		ginkgo.Entry("rejects negative backoffBaseSeconds",
			baseConfig.Clone().BaseBackoff(-1).Obj(), true),
		ginkgo.Entry("accepts zero backoffBaseSeconds",
			baseConfig.Clone().BaseBackoff(0).Obj(), false),
		ginkgo.Entry("rejects negative backoffMaxSeconds",
			baseConfig.Clone().MaxBackoff(-1).Obj(), true),
		ginkgo.Entry("accepts zero backoffMaxSeconds",
			baseConfig.Clone().MaxBackoff(0).Obj(), false),
		ginkgo.Entry("rejects negative backoffLimitCount",
			baseConfig.Clone().RetryLimit(-1).Obj(), true),
		ginkgo.Entry("accepts zero backoffLimitCount",
			baseConfig.Clone().RetryLimit(0).Obj(), false),
	)
})

var _ = ginkgo.Describe("Provisioning with scheduling", ginkgo.Label("controller:provisioning", "area:admissionchecks", "feature:provisioning"), func() {
	var (
		ns             *corev1.Namespace
		wl1Key         types.NamespacedName
		wl2Key         types.NamespacedName
		ac1            *kueue.AdmissionCheck
		ac2            *kueue.AdmissionCheck
		prc            *kueue.ProvisioningRequestConfig
		provReqKey     types.NamespacedName
		provReqKey2    types.NamespacedName
		rf1            *kueue.ResourceFlavor
		rf2            *kueue.ResourceFlavor
		cq             *kueue.ClusterQueue
		lq             *kueue.LocalQueue
		createdRequest autoscaling.ProvisioningRequest
		priorityClass  *kueue.WorkloadPriorityClass
		wlObj          kueue.Workload
	)

	const (
		flavor1Name       = "flavor-1"
		flavor2Name       = "flavor-2"
		ac1Name           = "ac-prov1"
		ac2Name           = "ac-prov2"
		flavor1Ref        = kueue.ResourceFlavorReference(flavor1Name)
		flavor2Ref        = kueue.ResourceFlavorReference(flavor2Name)
		ac1Ref            = kueue.AdmissionCheckReference(ac1Name)
		ac2Ref            = kueue.AdmissionCheckReference(ac2Name)
		priorityClassName = "priority-class"
		priorityValue     = 1000
	)

	baseConfig := utiltestingapi.MakeProvisioningRequestConfig("prov-config").ProvisioningClass("provisioning-class")

	ginkgo.JustBeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(runScheduler, runJobController, runStatefulSetController))
	})

	ginkgo.JustBeforeEach(func() {
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "provisioning-")

		rf1 = utiltestingapi.MakeResourceFlavor(flavor1Name).NodeLabel("ns1", "ns1v").Obj()
		behavioral.MustCreate(ctx, k8sClient, rf1)
		rf2 = utiltestingapi.MakeResourceFlavor(flavor2Name).NodeLabel("ns2", "ns2v").Obj()
		behavioral.MustCreate(ctx, k8sClient, rf2)

		priorityClass = utiltestingapi.MakeWorkloadPriorityClass(priorityClassName).PriorityValue(priorityValue).Obj()
		behavioral.MustCreate(ctx, k8sClient, priorityClass)

		prc = baseConfig.Clone().RetryLimit(1).Obj()
		behavioral.MustCreate(ctx, k8sClient, prc)

		ac1 = utiltestingapi.MakeAdmissionCheck(ac1Name).
			ControllerName(kueue.ProvisioningRequestControllerName).
			Parameters(kueue.SchemeGroupVersion.Group, "ProvisioningRequestConfig", "prov-config").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, ac1)

		ac2 = utiltestingapi.MakeAdmissionCheck(ac2Name).
			ControllerName(kueue.ProvisioningRequestControllerName).
			Parameters(kueue.SchemeGroupVersion.Group, "ProvisioningRequestConfig", "prov-config").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, ac2)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf1, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf2, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, priorityClass, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac1, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac2, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prc, true)
	})

	ginkgo.When("A StatefulSet mounts a volumeClaimTemplate", func() {
		ginkgo.It("Should create the ProvisioningRequest although the pod template has no volume for the mount", func() {
			ginkgo.By("Set up ClusterQueue and LocalQueue", func() {
				cq = utiltestingapi.MakeClusterQueue("cluster-queue").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf1.Name).Resource(corev1.ResourceCPU, "1").Obj()).
					AdmissionChecks(ac1Ref).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, cq)
				behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

				lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, lq)
				behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
			})

			ginkgo.By("submit a StatefulSet whose container mounts a volumeClaimTemplate", func() {
				// The API server accepts the mount without a matching volume in the pod template:
				// StatefulSet validation adds the volumeClaimTemplate volumes only to a copy, and
				// the StatefulSet controller adds them to each Pod it creates.
				sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).
					Queue(lq.Name).
					Replicas(1).
					Request(corev1.ResourceCPU, "500m").
					VolumeMount(corev1.VolumeMount{Name: "state", MountPath: "/state"}).
					VolumeClaimTemplate(corev1.PersistentVolumeClaim{
						Name: "state",
						Spec: corev1.PersistentVolumeClaimSpec{
							AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
							},
						},
					}).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, sts)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, sts, true)
				})
				wl1Key = types.NamespacedName{Name: workloadstatefulset.GetWorkloadName(sts.UID, sts.Name), Namespace: ns.Name}
			})

			ginkgo.By("await for the workload to have QuotaReserved", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusQuotaReserved))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for the ProvisioningRequest to be created", func() {
				provReqKey = types.NamespacedName{
					Namespace: wl1Key.Namespace,
					Name:      provisioning.ProvisioningRequestName(wl1Key.Name, ac1Ref, 1),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					check := admissioncheck.FindAdmissionCheck(wlObj.Status.AdmissionChecks, ac1Ref)
					g.Expect(check).NotTo(gomega.BeNil())
					// Makes a timeout report the PodTemplate creation error instead of a NotFound for the ProvisioningRequest.
					g.Expect(check.Message).NotTo(gomega.ContainSubstring("Error creating PodTemplate"))
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("check the PodTemplate has a placeholder volume while the Workload does not", func() {
				stateMount := gomega.HaveField("VolumeMounts", gomega.ConsistOf(gomega.And(
					gomega.HaveField("Name", "state"),
					gomega.HaveField("MountPath", "/state"),
				)))
				gomega.Expect(createdRequest.Spec.PodSets).To(gomega.HaveLen(1))
				createdTemplate := &corev1.PodTemplate{}
				templateKey := types.NamespacedName{
					Namespace: createdRequest.Namespace,
					Name:      createdRequest.Spec.PodSets[0].PodTemplateRef.Name,
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, templateKey, createdTemplate)).Should(gomega.Succeed())
					g.Expect(metav1.IsControlledBy(createdTemplate, &createdRequest)).To(
						gomega.BeTrue(),
						"expected PodTemplate to be controlled by ProvisioningRequest, got ownerReferences: %+v",
						createdTemplate.OwnerReferences,
					)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(createdTemplate.Template.Spec.Containers).To(gomega.ConsistOf(stateMount))
				gomega.Expect(createdTemplate.Template.Spec.Volumes).To(gomega.ConsistOf(
					gomega.And(
						gomega.HaveField("Name", "state"),
						gomega.HaveField("EmptyDir", gomega.Not(gomega.BeNil())),
					),
				))

				gomega.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
				gomega.Expect(wlObj.Spec.PodSets).To(gomega.HaveLen(1))
				gomega.Expect(wlObj.Spec.PodSets[0].Template.Spec.Containers).To(gomega.ConsistOf(stateMount))
				gomega.Expect(wlObj.Spec.PodSets[0].Template.Spec.Volumes).To(gomega.BeEmpty())
			})
		})
	})

	ginkgo.When("A StatefulSet uses a block volumeClaimTemplate as a volume device", func() {
		ginkgo.It("Should create the ProvisioningRequest with the device dropped from the PodTemplate only", func() {
			stateDevice := corev1.VolumeDevice{Name: "state", DevicePath: "/dev/state"}
			backedDevice := corev1.VolumeDevice{Name: "backed", DevicePath: "/dev/backed"}
			backedVolume := corev1.Volume{Name: "backed", PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "backed"}}
			ginkgo.By("Set up ClusterQueue and LocalQueue", func() {
				cq = utiltestingapi.MakeClusterQueue("cluster-queue").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf1.Name).Resource(corev1.ResourceCPU, "1").Obj()).
					AdmissionChecks(ac1Ref).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, cq)
				behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

				lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, lq)
				behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
			})

			ginkgo.By("submit a StatefulSet whose container uses a block volumeClaimTemplate as a device", func() {
				// The API server accepts the device without a matching volume in the pod template:
				// StatefulSet validation adds the volumeClaimTemplate volumes only to a copy, and
				// the StatefulSet controller adds them to each Pod it creates.
				sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).
					Queue(lq.Name).
					Replicas(1).
					Request(corev1.ResourceCPU, "500m").
					VolumeDevice(stateDevice).
					VolumeDevice(backedDevice).
					Volume(backedVolume).
					VolumeClaimTemplate(corev1.PersistentVolumeClaim{
						Name: "state",
						Spec: corev1.PersistentVolumeClaimSpec{
							AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
							VolumeMode:  new(corev1.PersistentVolumeBlock),
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
							},
						},
					}).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, sts)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, sts, true)
				})
				wl1Key = types.NamespacedName{Name: workloadstatefulset.GetWorkloadName(sts.UID, sts.Name), Namespace: ns.Name}
			})

			ginkgo.By("await for the workload to have QuotaReserved", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusQuotaReserved))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for the ProvisioningRequest to be created", func() {
				provReqKey = types.NamespacedName{
					Namespace: wl1Key.Namespace,
					Name:      provisioning.ProvisioningRequestName(wl1Key.Name, ac1Ref, 1),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					check := admissioncheck.FindAdmissionCheck(wlObj.Status.AdmissionChecks, ac1Ref)
					g.Expect(check).NotTo(gomega.BeNil())
					// Makes a timeout report the PodTemplate creation error instead of a NotFound for the ProvisioningRequest.
					g.Expect(check.Message).NotTo(gomega.ContainSubstring("Error creating PodTemplate"))
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("check the PodTemplate keeps only the backed device while the Workload keeps both", func() {
				gomega.Expect(createdRequest.Spec.PodSets).To(gomega.HaveLen(1))
				createdTemplate := &corev1.PodTemplate{}
				templateKey := types.NamespacedName{
					Namespace: createdRequest.Namespace,
					Name:      createdRequest.Spec.PodSets[0].PodTemplateRef.Name,
				}
				gomega.Expect(k8sClient.Get(ctx, templateKey, createdTemplate)).Should(gomega.Succeed())
				gomega.Expect(createdTemplate.Template.Spec.Containers).To(gomega.ConsistOf(
					gomega.HaveField("VolumeDevices", gomega.ConsistOf(backedDevice)),
				))
				gomega.Expect(createdTemplate.Template.Spec.Volumes).To(gomega.ConsistOf(backedVolume))

				gomega.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
				gomega.Expect(wlObj.Spec.PodSets).To(gomega.HaveLen(1))
				gomega.Expect(wlObj.Spec.PodSets[0].Template.Spec.Containers).To(gomega.ConsistOf(
					gomega.HaveField("VolumeDevices", gomega.ConsistOf(stateDevice, backedDevice)),
				))
				gomega.Expect(wlObj.Spec.PodSets[0].Template.Spec.Volumes).To(gomega.ConsistOf(backedVolume))
			})
		})
	})

	ginkgo.When("A PodSet has containers without an image", func() {
		ginkgo.It("Should fill empty sidecar images on the ProvisioningRequest PodTemplate and admit the Workload", func() {
			ginkgo.By("Set up ClusterQueue and LocalQueue", func() {
				cq = utiltestingapi.MakeClusterQueue("cluster-queue").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf1.Name).Resource(corev1.ResourceCPU, "1").Obj()).
					AdmissionChecks(ac1Ref).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, cq)
				behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

				lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, lq)
				behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
			})

			const headImage = "ray:2.9.0"
			ginkgo.By("submit a Workload whose head PodSet has imageless sidecars", func() {
				wl := utiltestingapi.MakeWorkload("wl", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					PodSets(*utiltestingapi.MakePodSet("head", 1).
						Containers(
							corev1.Container{
								Name:  "ray-head",
								Image: headImage,
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
								},
							},
							corev1.Container{Name: "autoscaler"},
							corev1.Container{Name: "ray-job-submitter"},
						).
						Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
				wl1Key = client.ObjectKeyFromObject(wl)
			})

			ginkgo.By("await for the ProvisioningRequest to be created", func() {
				provReqKey = types.NamespacedName{
					Namespace: wl1Key.Namespace,
					Name:      provisioning.ProvisioningRequestName(wl1Key.Name, ac1Ref, 1),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					check := admissioncheck.FindAdmissionCheck(wlObj.Status.AdmissionChecks, ac1Ref)
					g.Expect(check).NotTo(gomega.BeNil())
					// Makes a timeout report the PodTemplate creation error instead of a NotFound for the ProvisioningRequest.
					g.Expect(check.Message).NotTo(gomega.ContainSubstring("Error creating PodTemplate"))
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("check the sidecars get the placeholder image", func() {
				createdTemplate := &corev1.PodTemplate{}
				gomega.Expect(createdRequest.Spec.PodSets).To(gomega.HaveLen(1))
				templateKey := types.NamespacedName{
					Namespace: createdRequest.Namespace,
					Name:      createdRequest.Spec.PodSets[0].PodTemplateRef.Name,
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, templateKey, createdTemplate)).To(gomega.Succeed())
					g.Expect(metav1.IsControlledBy(createdTemplate, &createdRequest)).To(
						gomega.BeTrue(),
						"expected PodTemplate to be controlled by ProvisioningRequest, got ownerReferences: %+v",
						createdTemplate.OwnerReferences,
					)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				container := func(name, image string) gomega.OmegaMatcher {
					return gomega.And(gomega.HaveField("Name", name), gomega.HaveField("Image", image))
				}
				gomega.Expect(createdTemplate.Template.Spec.Containers).To(gomega.ConsistOf(
					container("ray-head", headImage),
					container("autoscaler", "kueue.x-k8s.io/placeholder-image:placeholder"),
					container("ray-job-submitter", "kueue.x-k8s.io/placeholder-image:placeholder"),
				))
			})

			ginkgo.By("set the ProvisioningRequest as Provisioned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking the admission check is Ready and the Workload is admitted", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wl1Key, ac1.Name, kueue.CheckStateReady)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &wlObj)
			})
		})
	})

	ginkgo.When("A workload is preempted from a flavor which uses an admission check", func() {
		ginkgo.When("a ProvisioningRequest fails on flavor-1", framework.SlowSpec, func() {
			ginkgo.JustBeforeEach(func() {
				ginkgo.By("shorten the backoff between ProvisioningRequest retries", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(prc), prc)).To(gomega.Succeed())
						prc.Spec.RetryStrategy.BackoffBaseSeconds = new(int32(1))
						g.Expect(k8sClient.Update(ctx, prc)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("set up ClusterQueue and LocalQueue, with the admission check only on flavor-1", func() {
					cq = utiltestingapi.MakeClusterQueue("cluster-queue").
						Preemption(kueue.ClusterQueuePreemption{
							WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
						}).
						ResourceGroup(
							*utiltestingapi.MakeFlavorQuotas(rf1.Name).Resource(corev1.ResourceCPU, "0.75").Obj(),
							*utiltestingapi.MakeFlavorQuotas(rf2.Name).Resource(corev1.ResourceCPU, "0.5").Obj(),
						).
						AdmissionCheckStrategy(kueue.AdmissionCheckStrategyRule{
							Name:      ac1Ref,
							OnFlavors: []kueue.ResourceFlavorReference{flavor1Ref},
						}).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, cq)
					behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

					lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, lq)
					behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
				})
			})

			submitJob := func(cpu string) {
				ginkgo.GinkgoHelper()
				job1 := testingjob.MakeJob("job1", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Request(corev1.ResourceCPU, cpu).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, job1)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, job1, true)
				})
				wl1Key = types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job1.Name, job1.UID), Namespace: ns.Name}
			}

			failRequest := func(attempt int32) *autoscaling.ProvisioningRequest {
				ginkgo.GinkgoHelper()
				request := &autoscaling.ProvisioningRequest{}
				requestKey := types.NamespacedName{
					Namespace: wl1Key.Namespace,
					Name:      provisioning.ProvisioningRequestName(wl1Key.Name, ac1Ref, attempt),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, requestKey, request)).To(gomega.Succeed())
					apimeta.SetStatusCondition(&request.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Failed,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Failed,
					})
					g.Expect(k8sClient.Status().Update(ctx, request)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				return request
			}

			ginkgo.It("Should preserve the retry count when waiting for quota on the same flavor", func() {
				ginkgo.By("submit a job that only fits on flavor-1")
				submitJob("750m")
				behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wl1Key)

				ginkgo.By("keep the workload pending until the failed request is deleted")
				behavioral.UpdateClusterQueueResourceNominalQuota(ctx, k8sClient, cq, corev1.ResourceCPU, "0")
				first := failRequest(1)
				behavioral.ExpectWorkloadsToBePendingByKeys(ctx, k8sClient, wl1Key)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, first, false)

				ginkgo.By("restore quota and exhaust the single retry on flavor-1")
				behavioral.UpdateClusterQueueResourceNominalQuota(ctx, k8sClient, cq, corev1.ResourceCPU, "750m")
				behavioral.ExpectAdmissionCheckRetried(ctx, k8sClient, wl1Key, ac1Name, 1)
				failRequest(2)
				gomega.Eventually(func(g gomega.Gomega) {
					wl := &kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, wl1Key, wl)).To(gomega.Succeed())
					g.Expect(workload.IsActive(wl)).To(gomega.BeFalse())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.It("Should clear the admission when it is preempted again after a failed ProvisioningRequest", func() {
				ginkgo.By("retry a job that fits on both flavors after its first request fails")
				submitJob("500m")
				failRequest(1)
				behavioral.ExpectAdmissionCheckRetried(ctx, k8sClient, wl1Key, ac1Name, 1)

				ginkgo.By("submit a high-priority job2, which fits only on flavor-1", func() {
					job2 := testingjob.MakeJob("job2", ns.Name).
						Queue(kueue.LocalQueueName(lq.Name)).
						WorkloadPriorityClass(priorityClassName).
						Request(corev1.ResourceCPU, "750m").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, job2)
					ginkgo.DeferCleanup(func() {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, job2, true)
					})
					wl2Key = types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job2.Name, job2.UID), Namespace: ns.Name}
				})

				ginkgo.By("wait for job2 to have quota on flavor-1", func() {
					behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wl2Key)
				})

				ginkgo.By("wait for job1 to be admitted on flavor-2, without the admission check", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						wl1 := &kueue.Workload{}
						g.Expect(k8sClient.Get(ctx, wl1Key, wl1)).To(gomega.Succeed())
						g.Expect(workload.Status(wl1)).To(gomega.Equal(workload.StatusAdmitted))
						g.Expect(wl1.Status.AdmissionChecks).To(gomega.BeEmpty())
						psa := wl1.Status.Admission.PodSetAssignments
						g.Expect(psa).To(gomega.HaveLen(1))
						g.Expect(psa[0].Flavors).To(gomega.HaveKeyWithValue(corev1.ResourceCPU, flavor2Ref))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("submit a high-priority job3, which preempts job1 on flavor-2", func() {
					job3 := testingjob.MakeJob("job3", ns.Name).
						Queue(kueue.LocalQueueName(lq.Name)).
						WorkloadPriorityClass(priorityClassName).
						Request(corev1.ResourceCPU, "500m").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, job3)
					ginkgo.DeferCleanup(func() {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, job3, true)
					})
				})

				ginkgo.By("check that the preemption of job1 clears its admission", func() {
					behavioral.ExpectWorkloadsToBePreemptedByKeys(ctx, k8sClient, wl1Key)
					gomega.Eventually(func(g gomega.Gomega) {
						wl1 := &kueue.Workload{}
						g.Expect(k8sClient.Get(ctx, wl1Key, wl1)).To(gomega.Succeed())
						g.Expect(workload.HasQuotaReservation(wl1)).To(gomega.BeFalse())
						g.Expect(wl1.Status.Admission).To(gomega.BeNil())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("check that job1 gets quota on flavor-1 again once it is free", func() {
					integration.FinishWorkloads(ctx, k8sClient, utiltestingapi.MakeWorkload(wl2Key.Name, wl2Key.Namespace).Obj())
					gomega.Eventually(func(g gomega.Gomega) {
						wl1 := &kueue.Workload{}
						g.Expect(k8sClient.Get(ctx, wl1Key, wl1)).To(gomega.Succeed())
						g.Expect(workload.Status(wl1)).To(gomega.Equal(workload.StatusQuotaReserved))
						psa := wl1.Status.Admission.PodSetAssignments
						g.Expect(psa).To(gomega.HaveLen(1))
						g.Expect(psa[0].Flavors).To(gomega.HaveKeyWithValue(corev1.ResourceCPU, flavor1Ref))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})
		})

		ginkgo.It("Should be successfully re-admitted on another flavor without an admission check", framework.SlowSpec, func() {
			ginkgo.By("Set up ClusterQueue and LocalQueue", func() {
				cq = utiltestingapi.MakeClusterQueue("cluster-queue").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas(rf1.Name).Resource(corev1.ResourceCPU, "0.75").Obj(),
						*utiltestingapi.MakeFlavorQuotas(rf2.Name).Resource(corev1.ResourceCPU, "0.5").Obj(),
					).
					AdmissionCheckStrategy(kueue.AdmissionCheckStrategyRule{
						Name:      ac1Ref,
						OnFlavors: []kueue.ResourceFlavorReference{flavor1Ref},
					}).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, cq)
				behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

				lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, lq)
				behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
			})

			jobName := "job1"
			ginkgo.By("submit the Job", func() {
				jobBuilder := testingjob.MakeJob(jobName, ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Request(corev1.ResourceCPU, "500m").
					PodLabel(batchv1.JobNameLabel, jobName)
				job1 := jobBuilder.Obj()
				behavioral.MustCreate(ctx, k8sClient, job1)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, job1, true)
				})
				wl1Key = types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job1.Name, job1.UID), Namespace: ns.Name}
			})

			ginkgo.By("await for wl1 to be created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verify workload podTemplate has job-name label set correctly", func() {
				gomega.Expect(wlObj.Spec.PodSets[0].Template.GetLabels()).To(gomega.BeComparableTo(map[string]string{
					batchv1.JobNameLabel: jobName}))
			})

			ginkgo.By("await for wl1 to have QuotaReserved on flavor-1", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusQuotaReserved))
					psa := wlObj.Status.Admission.PodSetAssignments
					g.Expect(psa).Should(gomega.HaveLen(1))
					g.Expect(psa[0].Flavors).To(gomega.Equal(map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: flavor1Ref,
					}))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for the ProvisioningRequest on flavor-1 to be created", func() {
				provReqKey = types.NamespacedName{
					Namespace: wl1Key.Namespace,
					Name:      provisioning.ProvisioningRequestName(wl1Key.Name, ac1Ref, 1),
				}

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("set the ProvisioningRequest on flavor-1 as Provisioned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for wl1 to be Admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("submit a high-priority job2", func() {
				jobBuilder := testingjob.MakeJob("job2", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					WorkloadPriorityClass(priorityClassName).
					Request(corev1.ResourceCPU, "750m")
				job2 := jobBuilder.Obj()
				behavioral.MustCreate(ctx, k8sClient, job2)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, job2, true)
				})
				wl2Key = types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job2.Name, job2.UID), Namespace: ns.Name}
			})

			ginkgo.By("await for wl2 to be created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl2Key, &wlObj)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for wl2 to have QuotaReserved on flavor-2", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl2Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusQuotaReserved))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for wl1 to be Admitted on flavor-2", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusAdmitted))
					psa := wlObj.Status.Admission.PodSetAssignments
					g.Expect(psa).Should(gomega.HaveLen(1))
					g.Expect(psa[0].Flavors).To(gomega.Equal(map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: flavor2Ref,
					}))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for wl1 to have status for AdmissionCheck1 cleared", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(admissioncheck.FindAdmissionCheck(wlObj.Status.AdmissionChecks, ac1Ref)).To(gomega.BeNil())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should be successfully re-admitted on another flavor with another admission check", framework.SlowSpec, func() {
			ginkgo.By("Set up ClusterQueue and LocalQueue", func() {
				cq = utiltestingapi.MakeClusterQueue("cluster-queue").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas(rf1.Name).Resource(corev1.ResourceCPU, "0.75").Obj(),
						*utiltestingapi.MakeFlavorQuotas(rf2.Name).Resource(corev1.ResourceCPU, "0.5").Obj(),
					).
					AdmissionCheckStrategy(
						kueue.AdmissionCheckStrategyRule{
							Name:      ac1Ref,
							OnFlavors: []kueue.ResourceFlavorReference{flavor1Ref},
						},
						kueue.AdmissionCheckStrategyRule{
							Name:      ac2Ref,
							OnFlavors: []kueue.ResourceFlavorReference{flavor2Ref},
						},
					).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, cq)
				behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

				lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, lq)
				behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
			})

			ginkgo.By("submit the Job", func() {
				jobBuilder := testingjob.MakeJob("job1", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Request(corev1.ResourceCPU, "500m")
				job1 := jobBuilder.Obj()
				behavioral.MustCreate(ctx, k8sClient, job1)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, job1, true)
				})
				wl1Key = types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job1.Name, job1.UID), Namespace: ns.Name}
			})

			ginkgo.By("await for wl1 to be created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for wl1 to have QuotaReserved on flavor-1", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusQuotaReserved))
					psa := wlObj.Status.Admission.PodSetAssignments
					g.Expect(psa).Should(gomega.HaveLen(1))
					g.Expect(psa[0].Flavors).To(gomega.Equal(map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: flavor1Ref,
					}))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for the ProvisioningRequest on flavor-1 to be created", func() {
				provReqKey = types.NamespacedName{
					Namespace: wl1Key.Namespace,
					Name:      provisioning.ProvisioningRequestName(wl1Key.Name, ac1Ref, 1),
				}

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("set the ProvisioningRequest on flavor-1 as Provisioned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for wl1 to be Admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("submit a high-priority job2", func() {
				jobBuilder := testingjob.MakeJob("job2", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					WorkloadPriorityClass(priorityClassName).
					Request(corev1.ResourceCPU, "750m")
				job2 := jobBuilder.Obj()
				behavioral.MustCreate(ctx, k8sClient, job2)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, job2, true)
				})
				wl2Key = types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job2.Name, job2.UID), Namespace: ns.Name}
			})

			ginkgo.By("await for wl2 to be created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl2Key, &wlObj)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for wl2 to have QuotaReserved", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl2Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusQuotaReserved))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for the ProvisioningRequest on flavor-2 (for wl1) to be created", func() {
				provReqKey2 = types.NamespacedName{
					Namespace: wl1Key.Namespace,
					Name:      provisioning.ProvisioningRequestName(wl1Key.Name, ac2Ref, 1),
				}

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey2, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("set the ProvisioningRequest on flavor-2 as Provisioned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey2, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for wl1 to be Admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for wl1 to have status Ready for AdmissionCheck2", func() {
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wl1Key, ac2Name, kueue.CheckStateReady)
			})

			ginkgo.By("await for wl1 to have status for AdmissionCheck1 cleared", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(admissioncheck.FindAdmissionCheck(wlObj.Status.AdmissionChecks, ac1Ref)).To(gomega.BeNil())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should be successfully re-admitted on another flavor with a decimal memory request", framework.SlowSpec, func() {
			ginkgo.By("Set up ClusterQueue and LocalQueue", func() {
				cq = utiltestingapi.MakeClusterQueue("cluster-queue").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas(rf1.Name).
							Resource(corev1.ResourceCPU, "0.75").
							Resource(corev1.ResourceMemory, "5G").
							Obj(),
						*utiltestingapi.MakeFlavorQuotas(rf2.Name).
							Resource(corev1.ResourceCPU, "0.5").
							Resource(corev1.ResourceMemory, "5G").
							Obj(),
					).
					AdmissionCheckStrategy(kueue.AdmissionCheckStrategyRule{
						Name:      ac1Ref,
						OnFlavors: []kueue.ResourceFlavorReference{flavor1Ref},
					}).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, cq)
				behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

				lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, lq)
				behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
			})

			ginkgo.By("submit the Job", func() {
				job1 := testingjob.MakeJob("job1", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Request(corev1.ResourceCPU, "500m").
					Request(corev1.ResourceMemory, "220M").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, job1)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, job1, true)
				})
				wl1Key = types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job1.Name, job1.UID), Namespace: ns.Name}
			})

			ginkgo.By("await for wl1 to be created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for wl1 to have QuotaReserved on flavor-1", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusQuotaReserved))
					psa := wlObj.Status.Admission.PodSetAssignments
					g.Expect(psa).Should(gomega.HaveLen(1))
					g.Expect(psa[0].Flavors).To(gomega.Equal(map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU:    flavor1Ref,
						corev1.ResourceMemory: flavor1Ref,
					}))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for the ProvisioningRequest on flavor-1 to be created", func() {
				provReqKey = types.NamespacedName{
					Namespace: wl1Key.Namespace,
					Name:      provisioning.ProvisioningRequestName(wl1Key.Name, ac1Ref, 1),
				}

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("set the ProvisioningRequest on flavor-1 as Provisioned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("await for wl1 to be Admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("submit a high-priority job2", func() {
				job2 := testingjob.MakeJob("job2", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					WorkloadPriorityClass(priorityClassName).
					Request(corev1.ResourceCPU, "750m").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, job2)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, job2, true)
				})
				wl2Key = types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job2.Name, job2.UID), Namespace: ns.Name}
			})

			ginkgo.By("await for wl1 to be Admitted on flavor-2", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wl1Key, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusAdmitted))
					psa := wlObj.Status.Admission.PodSetAssignments
					g.Expect(psa).Should(gomega.HaveLen(1))
					g.Expect(psa[0].Flavors).To(gomega.Equal(map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU:    flavor2Ref,
						corev1.ResourceMemory: flavor2Ref,
					}))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	// This exercises a real elastic batch/v1 Job end to end through the actual
	// job reconciler, scheduler and ProvisioningRequest admission check, rather
	// than a hand-built Workload/annotation fixture: it is the integration-level
	// counterpart to the unit tests covering incremental-capacity requests for
	// WorkloadSlice replacements.
	ginkgo.When("An elastic Job scales up while a ProvisioningRequest admission check is enabled", func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesForProvisioningRequests, true)
		})

		ginkgo.It("Should replace an in-flight request and size the next request from admitted capacity", framework.SlowSpec, func() {
			// Reuse the shared outer cq/lq vars (rather than shadowing them with a
			// local declaration) so the shared AfterEach's cleanup - which deletes
			// cq/lq before checking that rf1/rf2 are no longer in use - actually
			// tears down this ClusterQueue/LocalQueue instead of silently no-oping
			// on nil and leaving rf1 (referenced by this CQ) stuck "still in use".
			ginkgo.By("Set up ClusterQueue and LocalQueue", func() {
				cq = utiltestingapi.MakeClusterQueue("cluster-queue-elastic").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf1.Name).Resource(corev1.ResourceCPU, "10").Obj()).
					AdmissionChecks(ac1Ref).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, cq)
				behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

				lq = utiltestingapi.MakeLocalQueue("queue-elastic", ns.Name).ClusterQueue(cq.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, lq)
				behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
			})

			var job *batchv1.Job
			var originKey types.NamespacedName
			ginkgo.By("submitting an elastic Job with 2 workers", func() {
				job = testingjob.MakeJob("elastic-job", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Parallelism(2).
					Completions(10).
					Request(corev1.ResourceCPU, "1").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, job)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, job, true)
				})
				// Elastic jobs fold the job's generation into the workload name hash
				// (see newWorkloadName in pkg/controller/jobframework/reconciler.go), so the
				// plain GetWorkloadNameForJob helper doesn't reproduce it. Discover the
				// origin workload by listing instead of predicting its name.
				gomega.Eventually(func(g gomega.Gomega) {
					workloads := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
					g.Expect(workloads.Items).To(gomega.HaveLen(1))
					originKey = client.ObjectKeyFromObject(&workloads.Items[0])
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("awaiting the origin slice's ProvisioningRequest and marking it Provisioned", func() {
				originReqKey := types.NamespacedName{
					Namespace: ns.Name,
					Name:      provisioning.ProvisioningRequestName(originKey.Name, ac1Ref, 1),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, originReqKey, &createdRequest)).Should(gomega.Succeed())
					g.Expect(createdRequest.Spec.PodSets).To(gomega.HaveLen(1))
					g.Expect(createdRequest.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Accepted,
						Status: metav1.ConditionTrue,
						Reason: "Reason",
					})
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("awaiting the origin slice to be Admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, originKey, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("scaling the Job up to 4 workers", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
					job.Spec.Parallelism = new(int32(4))
					g.Expect(k8sClient.Update(ctx, job)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			var intermediateKey types.NamespacedName
			ginkgo.By("awaiting an intermediate slice created by the real job controller, referencing the origin", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					workloads := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
					for i := range workloads.Items {
						wl := &workloads.Items[i]
						if wl.Name == originKey.Name {
							continue
						}
						if workloadslicing.ReplacementForKey(wl) != nil {
							intermediateKey = client.ObjectKeyFromObject(wl)
							g.Expect(wl.Annotations).To(gomega.HaveKeyWithValue(
								workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(&wlObj))))
							return
						}
					}
					g.Expect(intermediateKey).ToNot(gomega.Equal(types.NamespacedName{}), "no intermediate slice found yet")
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			intermediateReqKey := types.NamespacedName{
				Namespace: ns.Name,
				Name:      provisioning.ProvisioningRequestName(intermediateKey.Name, ac1Ref, 1),
			}
			ginkgo.By("checking the intermediate ProvisioningRequest asks for 2 additional workers and remains in flight", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, intermediateReqKey, &createdRequest)).Should(gomega.Succeed())
					g.Expect(createdRequest.Spec.PodSets).To(gomega.HaveLen(1))
					g.Expect(createdRequest.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
					g.Expect(apimeta.FindStatusCondition(createdRequest.Status.Conditions, autoscaling.Provisioned)).To(gomega.BeNil())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("scaling the Job again to 6 workers before the intermediate request is provisioned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
					job.Spec.Parallelism = new(int32(6))
					g.Expect(k8sClient.Update(ctx, job)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			var replacementKey types.NamespacedName
			ginkgo.By("awaiting the final replacement slice and its admitted-capacity snapshot", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					workloads := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
					for i := range workloads.Items {
						wl := &workloads.Items[i]
						replaced := workloadslicing.ReplacementForKey(wl)
						if replaced == nil || *replaced != workload.Reference(intermediateKey.String()) {
							continue
						}
						replacementKey = client.ObjectKeyFromObject(wl)
						return
					}
					g.Expect(replacementKey).ToNot(gomega.Equal(types.NamespacedName{}), "no final replacement slice found yet")
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			replacementReqKey := types.NamespacedName{
				Namespace: ns.Name,
				Name:      provisioning.ProvisioningRequestName(replacementKey.Name, ac1Ref, 1),
			}
			ginkgo.By("checking the final ProvisioningRequest asks for 4 workers beyond the last admitted count of 2", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, replacementReqKey, &createdRequest)).Should(gomega.Succeed())
					g.Expect(createdRequest.Spec.PodSets).To(gomega.HaveLen(1))
					g.Expect(createdRequest.Spec.PodSets[0].Count).To(gomega.Equal(int32(4)),
						"expected the delta from admitted capacity (6-2=4), not from the in-flight request")
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking the intermediate slice is replaced and its ProvisioningRequest is deleted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					intermediate := &kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, intermediateKey, intermediate)).Should(gomega.Succeed())
					finished := apimeta.FindStatusCondition(intermediate.Status.Conditions, kueue.WorkloadFinished)
					g.Expect(finished).ToNot(gomega.BeNil())
					g.Expect(finished.Status).To(gomega.Equal(metav1.ConditionTrue))
					g.Expect(finished.Reason).To(gomega.Equal(kueue.WorkloadSliceReplaced))
					g.Expect(k8sClient.Get(ctx, intermediateReqKey, &autoscaling.ProvisioningRequest{})).Should(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("marking the final ProvisioningRequest Provisioned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, replacementReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Accepted,
						Status: metav1.ConditionTrue,
						Reason: "Reason",
					})
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("awaiting the final replacement slice to become Admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, replacementKey, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking the Job itself stays running across both resizes", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
					g.Expect(job.Spec.Suspend).ToNot(gomega.HaveValue(gomega.BeTrue()))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			// batch/v1 Job deletion is defaulted to the legacy "orphan" propagation
			// policy, which makes the API server stamp the Job with the built-in
			// metav1.FinalizerOrphanDependents finalizer; only the (non-running-in-envtest)
			// garbage-collector controller ever clears that finalizer once dependents are
			// orphaned, so left alone the Job would stay in Terminating forever here. Force-clear
			// it directly (the same fallback util.DeleteNamespace's own cleanup uses for other
			// resources) rather than waiting on a controller that envtest never starts.
			ginkgo.By("deleting the Job and clearing its workloads", func() {
				gomega.Expect(client.IgnoreNotFound(behavioral.DeleteObject(ctx, k8sClient, job))).To(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					newJob := &batchv1.Job{}
					err := k8sClient.Get(ctx, client.ObjectKeyFromObject(job), newJob)
					if err == nil && controllerutil.RemoveFinalizer(newJob, metav1.FinalizerOrphanDependents) {
						g.Expect(k8sClient.Update(ctx, newJob)).Should(gomega.Succeed())
					}
					g.Expect(err).Should(utiltesting.BeNotFoundError())
				}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
				// Kueue only marks orphaned Workloads Finished and releases their quota;
				// it never deletes them (that's left to the separate, unconfigured-here
				// workload-retention controller), so wait for the Finished condition rather
				// than for the Workloads to disappear.
				workloads := &kueue.WorkloadList{}
				gomega.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).To(gomega.Succeed())
				for i := range workloads.Items {
					behavioral.ExpectWorkloadToFinishWithTimeout(ctx, k8sClient, client.ObjectKeyFromObject(&workloads.Items[i]), behavioral.LongTimeout)
				}
			})
		})

		ginkgo.It("Should keep a replaced admitted slice's booked request until its booking expires", framework.SlowSpec, func() {
			ginkgo.By("Set up ClusterQueue and LocalQueue", func() {
				cq = utiltestingapi.MakeClusterQueue("cluster-queue-elastic-booked").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf1.Name).Resource(corev1.ResourceCPU, "10").Obj()).
					AdmissionChecks(ac1Ref).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, cq)
				behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

				lq = utiltestingapi.MakeLocalQueue("queue-elastic", ns.Name).ClusterQueue(cq.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, lq)
				behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
			})

			var job *batchv1.Job
			var originKey types.NamespacedName
			ginkgo.By("submitting an elastic Job with 2 workers", func() {
				job = testingjob.MakeJob("elastic-job", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Parallelism(2).
					Completions(10).
					Request(corev1.ResourceCPU, "1").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, job)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, job, true)
				})
				gomega.Eventually(func(g gomega.Gomega) {
					workloads := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
					g.Expect(workloads.Items).To(gomega.HaveLen(1))
					originKey = client.ObjectKeyFromObject(&workloads.Items[0])
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			originReqKey := types.NamespacedName{
				Namespace: ns.Name,
				Name:      provisioning.ProvisioningRequestName(originKey.Name, ac1Ref, 1),
			}
			ginkgo.By("marking the origin slice's ProvisioningRequest Provisioned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, originReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Accepted,
						Status: metav1.ConditionTrue,
						Reason: "Reason",
					})
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("awaiting the origin slice to be Admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, originKey, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("scaling the Job up to 4 workers", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
					job.Spec.Parallelism = new(int32(4))
					g.Expect(k8sClient.Update(ctx, job)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			var replacementKey types.NamespacedName
			ginkgo.By("awaiting the replacement slice referencing the origin", func() {
				origin := &kueue.Workload{}
				gomega.Expect(k8sClient.Get(ctx, originKey, origin)).To(gomega.Succeed())
				replacementKey = client.ObjectKeyFromObject(behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, origin))
			})

			replacementReqKey := types.NamespacedName{
				Namespace: ns.Name,
				Name:      provisioning.ProvisioningRequestName(replacementKey.Name, ac1Ref, 1),
			}
			ginkgo.By("checking the replacement request asks for the 2 additional workers", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, replacementReqKey, &createdRequest)).Should(gomega.Succeed())
					g.Expect(createdRequest.Spec.PodSets).To(gomega.HaveLen(1))
					g.Expect(createdRequest.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("marking the replacement request Provisioned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, replacementReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Accepted,
						Status: metav1.ConditionTrue,
						Reason: "Reason",
					})
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("awaiting the replacement slice to be Admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, replacementKey, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking the origin slice is replaced but its booked request is kept", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					origin := &kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, originKey, origin)).Should(gomega.Succeed())
					finished := apimeta.FindStatusCondition(origin.Status.Conditions, kueue.WorkloadFinished)
					g.Expect(finished).ToNot(gomega.BeNil())
					g.Expect(finished.Status).To(gomega.Equal(metav1.ConditionTrue))
					g.Expect(finished.Reason).To(gomega.Equal(kueue.WorkloadSliceReplaced))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, originReqKey, &createdRequest)).Should(gomega.Succeed())
					g.Expect(createdRequest.DeletionTimestamp.IsZero()).To(gomega.BeTrue())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			ginkgo.By("expiring the origin request's booking", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, originReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.BookingExpired,
						Status: metav1.ConditionTrue,
						Reason: "CapacityReservationTimeExpired",
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking the origin request is deleted once its booking expired", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, originReqKey, &autoscaling.ProvisioningRequest{})).Should(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking the replacement slice and its request are untouched", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, replacementKey, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.Status(&wlObj)).To(gomega.Equal(workload.StatusAdmitted))
					g.Expect(k8sClient.Get(ctx, replacementReqKey, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			// See the previous spec for why the Job's orphan finalizer has to be
			// cleared by hand and why the Workloads are awaited Finished, not gone.
			ginkgo.By("deleting the Job and clearing its workloads", func() {
				gomega.Expect(client.IgnoreNotFound(behavioral.DeleteObject(ctx, k8sClient, job))).To(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					newJob := &batchv1.Job{}
					err := k8sClient.Get(ctx, client.ObjectKeyFromObject(job), newJob)
					if err == nil && controllerutil.RemoveFinalizer(newJob, metav1.FinalizerOrphanDependents) {
						g.Expect(k8sClient.Update(ctx, newJob)).Should(gomega.Succeed())
					}
					g.Expect(err).Should(utiltesting.BeNotFoundError())
				}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
				workloads := &kueue.WorkloadList{}
				gomega.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).To(gomega.Succeed())
				for i := range workloads.Items {
					behavioral.ExpectWorkloadToFinishWithTimeout(ctx, k8sClient, client.ObjectKeyFromObject(&workloads.Items[i]), behavioral.LongTimeout)
				}
			})
		})

		ginkgo.It("Should delete a replaced slice's booked request when the slice was never admitted", framework.SlowSpec, func() {
			// A second, manually controlled check keeps every slice from being
			// admitted, so a slice can hold quota and a provisioned request and
			// still be replaced before admission.
			manualCheck := utiltestingapi.MakeAdmissionCheck("ac-manual").ControllerName("test.kueue.x-k8s.io/manual").Obj()
			ginkgo.By("Set up a manual AdmissionCheck, ClusterQueue and LocalQueue", func() {
				behavioral.MustCreate(ctx, k8sClient, manualCheck)
				behavioral.SetAdmissionCheckActive(ctx, k8sClient, manualCheck, metav1.ConditionTrue)

				cq = utiltestingapi.MakeClusterQueue("cluster-queue-elastic-unadmitted").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf1.Name).Resource(corev1.ResourceCPU, "10").Obj()).
					AdmissionChecks(ac1Ref, kueue.AdmissionCheckReference(manualCheck.Name)).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, cq)
				behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

				lq = utiltestingapi.MakeLocalQueue("queue-elastic", ns.Name).ClusterQueue(cq.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, lq)
				behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
			})

			var job *batchv1.Job
			var originKey types.NamespacedName
			ginkgo.By("submitting an elastic Job with 2 workers", func() {
				job = testingjob.MakeJob("elastic-job", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Parallelism(2).
					Completions(10).
					Request(corev1.ResourceCPU, "1").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, job)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, job, true)
				})
				gomega.Eventually(func(g gomega.Gomega) {
					workloads := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
					g.Expect(workloads.Items).To(gomega.HaveLen(1))
					originKey = client.ObjectKeyFromObject(&workloads.Items[0])
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			originReqKey := types.NamespacedName{
				Namespace: ns.Name,
				Name:      provisioning.ProvisioningRequestName(originKey.Name, ac1Ref, 1),
			}
			ginkgo.By("marking the origin slice's ProvisioningRequest Provisioned while the manual check keeps it from admission", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, originReqKey, &createdRequest)).Should(gomega.Succeed())
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Accepted,
						Status: metav1.ConditionTrue,
						Reason: "Reason",
					})
					apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
						Type:   autoscaling.Provisioned,
						Status: metav1.ConditionTrue,
						Reason: autoscaling.Provisioned,
					})
					g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, originKey, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.HasQuotaReservation(&wlObj)).To(gomega.BeTrue())
					check := admissioncheck.FindAdmissionCheck(wlObj.Status.AdmissionChecks, ac1Ref)
					g.Expect(check).NotTo(gomega.BeNil())
					g.Expect(check.State).To(gomega.Equal(kueue.CheckStateReady))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, originKey, &wlObj)).Should(gomega.Succeed())
					g.Expect(workload.IsAdmitted(&wlObj)).To(gomega.BeFalse())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			ginkgo.By("scaling the Job up to 4 workers", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
					job.Spec.Parallelism = new(int32(4))
					g.Expect(k8sClient.Update(ctx, job)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			var replacementKey types.NamespacedName
			ginkgo.By("awaiting the replacement slice referencing the origin", func() {
				origin := &kueue.Workload{}
				gomega.Expect(k8sClient.Get(ctx, originKey, origin)).To(gomega.Succeed())
				replacementKey = client.ObjectKeyFromObject(behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, origin))
			})

			ginkgo.By("checking the origin slice is replaced and its booked request deleted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					origin := &kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, originKey, origin)).Should(gomega.Succeed())
					finished := apimeta.FindStatusCondition(origin.Status.Conditions, kueue.WorkloadFinished)
					g.Expect(finished).ToNot(gomega.BeNil())
					g.Expect(finished.Status).To(gomega.Equal(metav1.ConditionTrue))
					g.Expect(finished.Reason).To(gomega.Equal(kueue.WorkloadSliceReplaced))
					g.Expect(k8sClient.Get(ctx, originReqKey, &autoscaling.ProvisioningRequest{})).Should(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			replacementReqKey := types.NamespacedName{
				Namespace: ns.Name,
				Name:      provisioning.ProvisioningRequestName(replacementKey.Name, ac1Ref, 1),
			}
			ginkgo.By("checking the replacement request asks for all 4 workers, as nothing was admitted before it", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, replacementReqKey, &createdRequest)).Should(gomega.Succeed())
					g.Expect(createdRequest.Spec.PodSets).To(gomega.HaveLen(1))
					g.Expect(createdRequest.Spec.PodSets[0].Count).To(gomega.Equal(int32(4)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("deleting the Job and clearing its workloads", func() {
				gomega.Expect(client.IgnoreNotFound(behavioral.DeleteObject(ctx, k8sClient, job))).To(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					newJob := &batchv1.Job{}
					err := k8sClient.Get(ctx, client.ObjectKeyFromObject(job), newJob)
					if err == nil && controllerutil.RemoveFinalizer(newJob, metav1.FinalizerOrphanDependents) {
						g.Expect(k8sClient.Update(ctx, newJob)).Should(gomega.Succeed())
					}
					g.Expect(err).Should(utiltesting.BeNotFoundError())
				}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
				workloads := &kueue.WorkloadList{}
				gomega.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).To(gomega.Succeed())
				for i := range workloads.Items {
					behavioral.ExpectWorkloadToFinishWithTimeout(ctx, k8sClient, client.ObjectKeyFromObject(&workloads.Items[i]), behavioral.LongTimeout)
				}
			})

			// The manual check's in-use finalizer is only released once no
			// ClusterQueue references it and the manager is still running, so
			// tear the queues down here rather than in the shared AfterEach.
			ginkgo.By("deleting the queues and the manual AdmissionCheck", func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, manualCheck, true)
			})
		})
	})
})
