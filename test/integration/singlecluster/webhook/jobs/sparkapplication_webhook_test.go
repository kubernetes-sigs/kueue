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
	sparkappv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobs/sparkapplication"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingspark "sigs.k8s.io/kueue/pkg/util/testingjobs/sparkapplication"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("SparkApplication Webhook", func() {
	var ns *corev1.Namespace

	ginkgo.When("With manageJobsWithoutQueueName disabled", func() {
		ginkgo.BeforeEach(func() {
			fwk.StartManagerForSpec(ctx, cfg, managerSetup(sparkapplication.SetupWebhook))
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "sparkapplication-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		})

		ginkgo.It("should reject removing the queue name from an unsuspended SparkApplication", func() {
			app := testingspark.MakeSparkApplication("sparkapp", ns.Name).Queue("queue-name").Obj()
			behavioral.MustCreate(ctx, k8sClient, app)

			lookupKey := types.NamespacedName{Name: app.Name, Namespace: app.Namespace}
			createdApp := &sparkappv1beta2.SparkApplication{}
			gomega.Expect(k8sClient.Get(ctx, lookupKey, createdApp)).Should(gomega.Succeed())

			// Simulate an unsuspended application updating other fields while retaining the queue name.
			createdApp.Spec.Suspend = new(false)
			gomega.Expect(k8sClient.Update(ctx, createdApp)).Should(gomega.Succeed())

			// Simulate an unsuspended application dropping its queue name to become unmanaged.
			gomega.Expect(k8sClient.Get(ctx, lookupKey, createdApp)).Should(gomega.Succeed())
			delete(createdApp.Labels, controllerconstants.QueueLabel)
			err := k8sClient.Update(ctx, createdApp)
			gomega.Expect(err).Should(gomega.HaveOccurred())
			gomega.Expect(err).Should(utiltesting.BeForbiddenError())
		})

		ginkgo.When("ElasticJobsViaWorkloadSlicesForSparkApplication is enabled", func() {
			ginkgo.BeforeEach(func() {
				features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesForSparkApplication, true)
			})

			ginkgo.It("should gate the executors of an elastic SparkApplication and keep the gate on update", func() {
				app := testingspark.MakeSparkApplication("sparkapp", ns.Name).
					Queue("queue-name").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true, MaxExecutors: new(int32(4))}).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, app)

				ginkgo.By("checking the executor template has the ElasticJobSchedulingGate")
				lookupKey := types.NamespacedName{Name: app.Name, Namespace: app.Namespace}
				createdApp := &sparkappv1beta2.SparkApplication{}
				gomega.Expect(k8sClient.Get(ctx, lookupKey, createdApp)).Should(gomega.Succeed())
				gomega.Expect(createdApp.Spec.Executor.Template).ShouldNot(gomega.BeNil())
				gomega.Expect(createdApp.Spec.Executor.Template.Spec.SchedulingGates).Should(
					gomega.ContainElement(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}))

				ginkgo.By("checking the ElasticJobSchedulingGate cannot be removed")
				createdApp.Spec.Executor.Template.Spec.SchedulingGates = nil
				err := k8sClient.Update(ctx, createdApp)
				gomega.Expect(err).Should(gomega.HaveOccurred())
				gomega.Expect(err).Should(utiltesting.BeForbiddenError())
			})

			ginkgo.It("should reject an elastic SparkApplication managed by MultiKueue", func() {
				app := testingspark.MakeSparkApplication("sparkapp", ns.Name).
					Queue("queue-name").
					ManagedBy(kueue.MultiKueueControllerName).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Obj()
				err := k8sClient.Create(ctx, app)
				gomega.Expect(err).Should(gomega.HaveOccurred())
				gomega.Expect(err).Should(utiltesting.BeForbiddenError())
			})

			ginkgo.When("ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp is enabled", func() {
				ginkgo.BeforeEach(func() {
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp, true)
				})

				ginkgo.It("should reject a negative partial scale-up min start count on the executors on create", func() {
					app := testingspark.MakeSparkApplication("sparkapp", ns.Name).
						Queue("queue-name").
						Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
						DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true, MaxExecutors: new(int32(4))}).
						ExecutorAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").
						Obj()
					gomega.Expect(k8sClient.Create(ctx, app)).Should(integration.BeForbiddenErrorWithMessage(
						"spec.executor.annotations[" + kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation + `]: Invalid value: "-1": must be a non-negative integer`))
				})

				ginkgo.It("should reject a negative partial scale-up min start count set on the executors on update", func() {
					app := testingspark.MakeSparkApplication("sparkapp", ns.Name).
						Queue("queue-name").
						Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
						DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true, MaxExecutors: new(int32(4))}).
						ExecutorAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, app)

					createdApp := &sparkappv1beta2.SparkApplication{}
					gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: app.Name, Namespace: app.Namespace}, createdApp)).Should(gomega.Succeed())
					createdApp.Spec.Executor.Annotations[kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation] = "-1"
					gomega.Expect(k8sClient.Update(ctx, createdApp)).Should(integration.BeForbiddenErrorWithMessage(
						"spec.executor.annotations[" + kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation + `]: Invalid value: "-1": must be a non-negative integer`))
				})

				ginkgo.It("should allow changing the partial scale-up min start count of the executors", func() {
					app := testingspark.MakeSparkApplication("sparkapp", ns.Name).
						Queue("queue-name").
						Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
						DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true, MaxExecutors: new(int32(4))}).
						ExecutorAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, app)

					createdApp := &sparkappv1beta2.SparkApplication{}
					gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: app.Name, Namespace: app.Namespace}, createdApp)).Should(gomega.Succeed())
					createdApp.Spec.Executor.Annotations[kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation] = "2"
					gomega.Expect(k8sClient.Update(ctx, createdApp)).Should(gomega.Succeed())
				})
			})
		})
	})
})
