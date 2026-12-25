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
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/provisioning"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("Provisioning with LimitRange defaults",
	ginkgo.Label("controller:provisioning", "area:admissionchecks", "feature:provisioning"), func() {
		ginkgo.BeforeEach(func() {
			fwk.StartManagerForSpec(ctx, cfg, managerSetup(runScheduler, runJobController))
		})

		ginkgo.It("requests the LimitRange defaults that Kueue reserves quota for", func() {
			ginkgo.By("setting up queues, a LimitRange with CPU defaults and a ProvisioningRequest admission check")
			ns := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "limit-range-provisioning-")
			limitRange := utiltesting.MakeLimitRange("cpu-defaults", ns.Name).
				WithValue("DefaultRequest", corev1.ResourceCPU, "500m").
				WithValue("Default", corev1.ResourceCPU, "1").
				Obj()
			prc := utiltestingapi.MakeProvisioningRequestConfig("limit-range-config").
				ProvisioningClass("check-capacity.autoscaling.x-k8s.io").
				Obj()
			ac := utiltestingapi.MakeAdmissionCheck("limit-range-check").
				ControllerName(kueue.ProvisioningRequestControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, "ProvisioningRequestConfig", prc.Name).
				Obj()
			flavor := utiltestingapi.MakeResourceFlavor("limit-range-flavor").Obj()
			checkName := kueue.AdmissionCheckReference(ac.Name)
			cq := utiltestingapi.MakeClusterQueue("limit-range-cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).
					Resource(corev1.ResourceCPU, "4").Obj()).
				AdmissionChecks(checkName).
				Obj()
			lq := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()

			ginkgo.DeferCleanup(func() {
				gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prc, true)
			})

			behavioral.MustCreate(ctx, k8sClient, limitRange)
			behavioral.MustCreate(ctx, k8sClient, prc)
			behavioral.MustCreate(ctx, k8sClient, ac)
			behavioral.MustCreate(ctx, k8sClient, flavor)
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)
			behavioral.MustCreate(ctx, k8sClient, lq)
			behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)

			ginkgo.By("creating a Job without CPU requests or limits")
			job := testingjob.MakeJob("no-cpu", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)
			wlKey := types.NamespacedName{
				Namespace: ns.Name,
				Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
			}
			reqKey := types.NamespacedName{
				Namespace: ns.Name,
				Name:      provisioning.ProvisioningRequestName(wlKey.Name, checkName, 1),
			}

			ginkgo.By("checking that the quota includes the LimitRange default request and a ProvisioningRequest is created")
			var req autoscaling.ProvisioningRequest
			gomega.Eventually(func(g gomega.Gomega) {
				var wl kueue.Workload
				g.Expect(k8sClient.Get(ctx, wlKey, &wl)).To(gomega.Succeed())
				g.Expect(wl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(wl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
				g.Expect(wl.Status.Admission.PodSetAssignments[0].ResourceUsage).To(gomega.BeComparableTo(
					corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
				))
				g.Expect(k8sClient.Get(ctx, reqKey, &req)).To(gomega.Succeed())
				g.Expect(req.Spec.PodSets).To(gomega.HaveLen(1))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("checking that the ProvisioningRequest PodTemplate has the LimitRange defaults")
			var template corev1.PodTemplate
			templateKey := types.NamespacedName{Namespace: ns.Name, Name: req.Spec.PodSets[0].PodTemplateRef.Name}
			gomega.Expect(k8sClient.Get(ctx, templateKey, &template)).To(gomega.Succeed())
			gomega.Expect(template.Template.Spec.Containers).To(gomega.HaveLen(1))
			gomega.Expect(template.Template.Spec.Containers[0].Resources).To(gomega.BeComparableTo(corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			}))
		})
	})
