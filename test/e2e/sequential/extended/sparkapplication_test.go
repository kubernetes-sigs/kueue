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

package extended

import (
	"fmt"

	sparkv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	sparkcommon "github.com/kubeflow/spark-operator/v2/pkg/common"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobs/sparkapplication"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	sparkapplicationtesting "sigs.k8s.io/kueue/pkg/util/testingjobs/sparkapplication"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/e2e"
)

var _ = ginkgo.Describe("SparkApplication integration", ginkgo.Label("feature:spark"), ginkgo.Ordered, func() {
	var (
		ns                 *corev1.Namespace
		rf                 *kueue.ResourceFlavor
		cq                 *kueue.ClusterQueue
		lq                 *kueue.LocalQueue
		sa                 *corev1.ServiceAccount
		resourceFlavorName string
		clusterQueueName   string
		localQueueName     string
		serviceAccountName string
		roleBindingName    string
	)

	ginkgo.BeforeAll(func() {
		e2e.UpdateKueueConfigurationAndRestart(ctx, k8sClient, defaultKueueCfg, kindClusterName, func(cfg *configapi.Configuration) {
			cfg.Integrations.Frameworks = append(cfg.Integrations.Frameworks, sparkapplication.FrameworkName)
			cfg.FeatureGates[string(features.SparkApplicationIntegration)] = true
			cfg.FeatureGates[string(features.ElasticJobsViaWorkloadSlicesForSparkApplication)] = true
			cfg.FeatureGates[string(features.TopologyAwareScheduling)] = true
		})
	})

	ginkgo.BeforeEach(func() {
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "sparkapplication-e2e-")

		resourceFlavorName = "sparkapplication-rf-" + ns.Name
		clusterQueueName = "sparkapplication-cq-" + ns.Name
		localQueueName = "sparkapplication-lq-" + ns.Name
		serviceAccountName = "sparkapplication-sa-" + ns.Name
		roleBindingName = "sparkapplication-sa-edit-" + ns.Name

		sa = &corev1.ServiceAccount{
			Name:      serviceAccountName,
			Namespace: ns.Name,
		}
		behavioral.MustCreate(ctx, k8sClient, sa)

		rb := &rbacv1.RoleBinding{
			Name:      roleBindingName,
			Namespace: ns.Name,
			Subjects: []rbacv1.Subject{
				{
					Kind:      rbacv1.ServiceAccountKind,
					Name:      serviceAccountName,
					Namespace: ns.Name,
				},
			},
			RoleRef: rbacv1.RoleRef{
				Kind:     "ClusterRole",
				Name:     "edit",
				APIGroup: rbacv1.GroupName,
			},
		}
		behavioral.MustCreate(ctx, k8sClient, rb)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteAllSparkApplicationsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectAllPodsInNamespaceDeleted(ctx, k8sClient, ns)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, sa, true)
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.When("SparkApplication created", func() {
		ginkgo.BeforeEach(func() {
			rf = utiltestingapi.MakeResourceFlavor(resourceFlavorName).Obj()
			behavioral.MustCreate(ctx, k8sClient, rf)

			cq = utiltestingapi.MakeClusterQueue(clusterQueueName).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavorName).
						Resource(corev1.ResourceCPU, "2").
						Resource(corev1.ResourceMemory, "4Gi").
						Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
				}).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue(localQueueName, ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq)
		})
		ginkgo.AfterEach(func() {
			// Force remove workloads to be sure that cluster queue can be removed.
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
		})

		ginkgo.It("should run if admitted", func() {
			sparkImage := e2e.GetSparkTestImage()
			sparkApp := sparkapplicationtesting.MakeSparkApplication("sparkapplication-simple", ns.Name).
				Image(sparkImage).
				SparkVersion(e2e.VersionFromImage(sparkImage)).
				DriverServiceAccount(sa.Name).
				DriverCoreRequest("500m").
				DriverMemoryRequest("512m"). // 512MB
				ExecutorServiceAccount(sa.Name).
				ExecutorCoreRequest("500m").
				ExecutorMemoryRequest("512m"). // 512MB
				ExecutorInstances(1).
				Queue(lq.Name).
				Suspend(true).
				Obj()

			ginkgo.By("Create a SparkApplicatioon", func() {
				behavioral.MustCreate(ctx, k8sClient, sparkApp)
			})

			ginkgo.By("Waiting for SparkApplication to be Running", func() {
				createdSparkApp := &sparkv1beta2.SparkApplication{}

				gomega.Eventually(func(g gomega.Gomega) {
					// Fetch the SparkApplication object
					err := k8sClient.Get(ctx, client.ObjectKeyFromObject(sparkApp), createdSparkApp)
					g.Expect(err).ToNot(gomega.HaveOccurred(), "Failed to fetch SparkApplication")

					// Ensure SparkApplication's AppState.State is Running
					g.Expect(createdSparkApp.Status.AppState.State).To(gomega.Equal(sparkv1beta2.ApplicationStateRunning))
				}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			wlLookupKey := types.NamespacedName{
				Name:      sparkapplication.GetWorkloadNameForSparkApplication(sparkApp.Name, sparkApp.UID),
				Namespace: ns.Name,
			}
			createdWorkload := &kueue.Workload{}
			ginkgo.By("Check workload is created", func() {
				gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			})

			ginkgo.By("Check workload is admitted", func() {
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, createdWorkload)
			})

			ginkgo.By("Check the workload reserves the resources Spark requests for its Pods", func() {
				for _, ps := range createdWorkload.Spec.PodSets {
					pods := &corev1.PodList{}
					// The driver creates the executor Pods only once it is running, so
					// they may not exist yet when the SparkApplication becomes Running.
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), client.MatchingLabels{
							sparkcommon.LabelSparkAppName: sparkApp.Name,
							sparkcommon.LabelSparkRole:    string(ps.Name),
						})).To(gomega.Succeed())
						g.Expect(pods.Items).To(gomega.HaveLen(int(ps.Count)), "unexpected number of %s pods", ps.Name)
					}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
					want := ps.Template.Spec.Containers[0].Resources.Requests
					for _, pod := range pods.Items {
						got := pod.Spec.Containers[0].Resources.Requests
						for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
							gotQuantity, wantQuantity := got[res], want[res]
							gomega.Expect(gotQuantity.Equal(wantQuantity)).To(gomega.BeTrueBecause(
								"%s pod %s requests %s of %s, workload reserved %s", ps.Name, pod.Name, gotQuantity.String(), res, wantQuantity.String()))
						}
					}
				}
			})

			ginkgo.By("Check workload is finished", func() {
				// Using longer timeout instead of util.ExpectWorkloadToFinish
				// because SparkApplication may take longer time to finish
				gomega.Eventually(func(g gomega.Gomega) {
					var wl kueue.Workload
					g.Expect(k8sClient.Get(ctx, wlLookupKey, &wl)).To(gomega.Succeed())
					g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished), "it's finished")
				}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Delete the SparkApplication", func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, sparkApp, true)
			})

			ginkgo.By("Check workload is deleted", func() {
				behavioral.ExpectObjectToBeDeletedWithTimeout(ctx, k8sClient, createdWorkload, false, behavioral.LongTimeout)
			})
		})

		ginkgo.It("should scale the executors of an elastic SparkApplication with dynamic allocation", func() {
			sparkImage := e2e.GetSparkTestImage()
			sparkApp := sparkapplicationtesting.MakeSparkApplication("sparkapplication-elastic", ns.Name).
				Image(sparkImage).
				SparkVersion(e2e.VersionFromImage(sparkImage)).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				DriverServiceAccount(sa.Name).
				DriverCoreRequest("500m").
				DriverMemoryRequest("512m").
				ExecutorServiceAccount(sa.Name).
				ExecutorCoreRequest("500m").
				ExecutorMemoryRequest("512m").
				ExecutorInstances(1).
				DynamicAllocation(&sparkv1beta2.DynamicAllocation{Enabled: true, MaxExecutors: new(int32(3))}).
				Queue(lq.Name).
				Obj()
			// Enough tasks to keep a backlog, so the driver requests more executors.
			sparkApp.Spec.Arguments = []string{"10000"}
			behavioral.MustCreate(ctx, k8sClient, sparkApp)

			ginkgo.By("admitting the driver and the initial executor")
			initialSlice := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
			behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, initialSlice, sparkcommon.SparkRoleExecutor, 1)

			ginkgo.By("the driver scales up, and a new workload slice admits the new executors")
			scaleUpSlice := behavioral.ExpectNewWorkloadSliceWithTimeout(ctx, k8sClient, initialSlice, behavioral.LongTimeout)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, scaleUpSlice)
			e2e.ExpectSparkApplicationRunningExecutorsAtLeast(ctx, k8sClient, client.ObjectKeyFromObject(sparkApp), 2)

			ginkgo.By("the SparkApplication completes in its first submission, and every workload slice finishes")
			sparkApp = e2e.ExpectSparkApplicationToComplete(ctx, k8sClient, client.ObjectKeyFromObject(sparkApp))
			gomega.Expect(sparkApp.Status.SubmissionAttempts).To(gomega.Equal(int32(1)))
			behavioral.ExpectAllWorkloadsInNamespaceToFinish(ctx, k8sClient, ns.Name)
		})
	})

	ginkgo.When("SparkApplication created with partial scale-up", func() {
		ginkgo.BeforeEach(func() {
			rf = utiltestingapi.MakeResourceFlavor(resourceFlavorName).Obj()
			behavioral.MustCreate(ctx, k8sClient, rf)

			// "pods" is the constrained resource: the driver and 1 executor fit at first.
			cq = utiltestingapi.MakeClusterQueue(clusterQueueName).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavorName).
						Resource(corev1.ResourcePods, "2").
						Resource(corev1.ResourceCPU, "10").
						Resource(corev1.ResourceMemory, "16Gi").
						Obj(),
				).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue(localQueueName, ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})
		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
		})

		// raisePodsQuota models the KEP's "quota increases" step.
		raisePodsQuota := func(pods string) {
			ginkgo.GinkgoHelper()
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
				behavioral.SetFlavorResourceNominalQuota(cq, resourceFlavorName, corev1.ResourcePods, pods)
				g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		ginkgo.It("should partially admit a SparkApplication scale-up and finish it opportunistically", func() {
			sparkImage := e2e.GetSparkTestImage()
			sparkApp := sparkapplicationtesting.MakeSparkApplication("sparkapplication-partial-scaleup", ns.Name).
				Image(sparkImage).
				SparkVersion(e2e.VersionFromImage(sparkImage)).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
				DriverServiceAccount(sa.Name).
				DriverCoreRequest("500m").
				DriverMemoryRequest("512m").
				ExecutorServiceAccount(sa.Name).
				ExecutorCoreRequest("500m").
				ExecutorMemoryRequest("512m").
				ExecutorInstances(1).
				DynamicAllocation(&sparkv1beta2.DynamicAllocation{Enabled: true, MinExecutors: new(int32(1)), MaxExecutors: new(int32(5))}).
				Queue(lq.Name).
				Obj()
			// Enough tasks to keep a backlog, so the driver requests all 5 executors and keeps them
			// until the quota is raised.
			sparkApp.Spec.Arguments = []string{"50000"}
			sparkAppKey := client.ObjectKeyFromObject(sparkApp)

			ginkgo.By("Creating the elastic SparkApplication with the partial scale-up strategy", func() {
				behavioral.MustCreate(ctx, k8sClient, sparkApp)
			})

			var initialSlice *kueue.Workload
			ginkgo.By("Admitting the initial workload in full", func() {
				initialSlice = behavioral.ExpectSingleActiveWorkload(ctx, k8sClient, ns.Name)
				behavioral.ExpectPodSetAdmittedCountWithTimeout(ctx, k8sClient, initialSlice, sparkcommon.SparkRoleExecutor, 1, behavioral.LongTimeout)
				e2e.ExpectSparkApplicationRunningExecutorsAtLeast(ctx, k8sClient, sparkAppKey, 1)
				behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(cq), corev1.ResourcePods, 2)
			})

			// The scale-up slice does not fit at all, so it stays pending and follows the driver's
			// request in place until the driver asks for all 5 executors.
			var partialSlice *kueue.Workload
			ginkgo.By("Waiting for the driver to request 5 executors, more than the quota allows", func() {
				partialSlice = behavioral.ExpectNewWorkloadSliceWithTimeout(ctx, k8sClient, initialSlice, behavioral.LongTimeout)
				behavioral.ExpectWorkloadPodSetCount(ctx, k8sClient, client.ObjectKeyFromObject(partialSlice), sparkcommon.SparkRoleExecutor, 5)
				behavioral.ExpectWorkloadsToBePendingByKeysWithTimeout(ctx, k8sClient, behavioral.MediumTimeout, client.ObjectKeyFromObject(partialSlice))
				e2e.ExpectSparkApplicationExecutorPods(ctx, k8sClient, sparkAppKey, 1, 4)
			})

			// KEP step 1: 1 driver + 5 executors exceed the raised quota of 4 pods, so only 3
			// executors are admitted.
			ginkgo.By("Raising the ClusterQueue's pods quota to fit 3 executors", func() {
				raisePodsQuota("4")
			})

			var probe *kueue.Workload
			ginkgo.By("Admitting only as much of the scale-up as the quota allows", func() {
				executors := behavioral.ExpectWorkloadPodSetCount(ctx, k8sClient, client.ObjectKeyFromObject(partialSlice), sparkcommon.SparkRoleExecutor, 5)
				gomega.Expect(executors.MinCount).To(gomega.BeNil())
				behavioral.ExpectPodSetAdmittedCountWithTimeout(ctx, k8sClient, partialSlice, sparkcommon.SparkRoleExecutor, 3, behavioral.LongTimeout)
				behavioral.ExpectWorkloadToFinishWithTimeout(ctx, k8sClient, client.ObjectKeyFromObject(initialSlice), behavioral.LongTimeout)
				e2e.ExpectSparkApplicationExecutorPods(ctx, k8sClient, sparkAppKey, 3, 2)
				behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(cq), corev1.ResourcePods, 4)

				probe = behavioral.ExpectNewWorkloadSliceWithTimeout(ctx, k8sClient, partialSlice, behavioral.LongTimeout)
				behavioral.ExpectWorkloadPodSetCount(ctx, k8sClient, client.ObjectKeyFromObject(probe), sparkcommon.SparkRoleExecutor, 5)
				behavioral.ExpectWorkloadsToBePendingByKeysWithTimeout(ctx, k8sClient, behavioral.MediumTimeout, client.ObjectKeyFromObject(probe))
			})

			// KEP step 3.
			ginkgo.By("Raising the ClusterQueue's pods quota", func() {
				raisePodsQuota("6")
			})

			ginkgo.By("Admitting the probe for the full request and ungating the remaining executors", func() {
				behavioral.ExpectPodSetAdmittedCountWithTimeout(ctx, k8sClient, probe, sparkcommon.SparkRoleExecutor, 5, behavioral.LongTimeout)
				behavioral.ExpectWorkloadToFinishWithTimeout(ctx, k8sClient, client.ObjectKeyFromObject(partialSlice), behavioral.LongTimeout)
				e2e.ExpectSparkApplicationExecutorPods(ctx, k8sClient, sparkAppKey, 5, 0)
				behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(cq), corev1.ResourcePods, 6)
			})

			// KEP step 4: the driver releases the executors as the SparkApplication completes.
			ginkgo.By("Completing the SparkApplication, which finishes every workload slice and releases its quota", func() {
				sparkApp = e2e.ExpectSparkApplicationToComplete(ctx, k8sClient, sparkAppKey)
				gomega.Expect(sparkApp.Status.SubmissionAttempts).To(gomega.Equal(int32(1)))
				behavioral.ExpectAllWorkloadsInNamespaceToFinish(ctx, k8sClient, ns.Name)
				behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(cq), corev1.ResourcePods, 0)
			})
		})
	})

	ginkgo.When("SparkApplication created with TAS", func() {
		var (
			topology *kueue.Topology
		)

		ginkgo.BeforeEach(func() {
			topology = utiltestingapi.MakeDefaultOneLevelTopology("hostname-" + ns.Name)
			behavioral.MustCreate(ctx, k8sClient, topology)

			rf = utiltestingapi.MakeResourceFlavor(resourceFlavorName).
				NodeLabel("instance-type", "on-demand").TopologyName(topology.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, rf)
			cq = utiltestingapi.MakeClusterQueue(clusterQueueName).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavorName).
						Resource(corev1.ResourceCPU, "1").
						Resource(corev1.ResourceMemory, "2Gi").
						Obj(),
				).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue(localQueueName, ns.Name).ClusterQueue(clusterQueueName).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})
		ginkgo.AfterEach(func() {
			// Force remove workloads to be sure that cluster queue can be removed.
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		})

		ginkgo.It("should admit a SparkApplication via TAS", func() {
			sparkImage := e2e.GetSparkTestImage()
			sparkApp := sparkapplicationtesting.MakeSparkApplication("test-sparkapplication-tas", ns.Name).
				Image(sparkImage).
				SparkVersion(e2e.VersionFromImage(sparkImage)).
				DriverAnnotation(
					kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname,
				).
				DriverServiceAccount(sa.Name).
				DriverCoreRequest("500m").
				DriverMemoryRequest("512m"). // 512MB
				ExecutorAnnotation(
					kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname,
				).
				ExecutorServiceAccount(sa.Name).
				ExecutorCoreRequest("500m").
				ExecutorMemoryRequest("512m"). // 512MB
				ExecutorInstances(1).
				Queue(lq.Name).
				Suspend(true).
				Obj()

			ginkgo.By("Creating the SparkApplication", func() {
				behavioral.MustCreate(ctx, k8sClient, sparkApp)
			})

			ginkgo.By("waiting for the SparkApplication to be running", func() {
				sparkAppKey := client.ObjectKeyFromObject(sparkApp)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, sparkAppKey, sparkApp)).To(gomega.Succeed())
					g.Expect(sparkApp.Status.AppState.State).Should(gomega.Equal(sparkv1beta2.ApplicationStateRunning))
				}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verify the SparkApplication has nodeSelector set", func() {
				gomega.Expect(sparkApp.Spec.Driver.NodeSelector).To(gomega.Equal(
					map[string]string{
						"instance-type": "on-demand",
					},
				))
				gomega.Expect(sparkApp.Spec.Executor.NodeSelector).To(gomega.Equal(
					map[string]string{
						"instance-type": "on-demand",
					},
				))
			})

			wlLookupKey := types.NamespacedName{
				Name:      sparkapplication.GetWorkloadNameForSparkApplication(sparkApp.Name, sparkApp.UID),
				Namespace: ns.Name,
			}
			createdWorkload := &kueue.Workload{}

			ginkgo.By(fmt.Sprintf("await for admission of workload %q and verify TopologyAssignment", wlLookupKey), func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
					g.Expect(createdWorkload.Status.Admission).ShouldNot(gomega.BeNil())
				}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(createdWorkload.Status.Admission).ShouldNot(gomega.BeNil())
				gomega.Expect(createdWorkload.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(2))
				gomega.Expect(createdWorkload.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
					tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{{
							Count:  1,
							Values: []string{"kind-worker"},
						}},
					}),
				))
				gomega.Expect(createdWorkload.Status.Admission.PodSetAssignments[1].TopologyAssignment).Should(gomega.BeComparableTo(
					tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{{
							Count:  1,
							Values: []string{"kind-worker"},
						}},
					}),
				))
			})

			ginkgo.By(fmt.Sprintf("verify the workload %q gets finished", wlLookupKey), func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
					g.Expect(workload.HasQuotaReservation(createdWorkload)).Should(gomega.BeTrue())
					g.Expect(createdWorkload.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
				}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})
})
