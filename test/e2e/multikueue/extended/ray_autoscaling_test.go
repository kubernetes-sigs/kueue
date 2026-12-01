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

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	workloadraycluster "sigs.k8s.io/kueue/pkg/controller/jobs/raycluster"
	"sigs.k8s.io/kueue/pkg/util/podset"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingraycluster "sigs.k8s.io/kueue/pkg/util/testingjobs/raycluster"
	testingrayjob "sigs.k8s.io/kueue/pkg/util/testingjobs/rayjob"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/e2e"
)

type rayAutoscalingTestContext struct {
	managerNs         *corev1.Namespace
	managerCq         *kueue.ClusterQueue
	managerLq         *kueue.LocalQueue
	managerHighWPC    *kueue.WorkloadPriorityClass
	managerLowWPC     *kueue.WorkloadPriorityClass
	multiKueueAc      *kueue.AdmissionCheck
	kubernetesClients kubernetesClientsMap
}

func fastAutoscalerOptions() *rayv1.AutoscalerOptions {
	return &rayv1.AutoscalerOptions{
		IdleTimeoutSeconds: new(int32(1)),
		Env: []corev1.EnvVar{{
			Name:  "AUTOSCALER_UPDATE_INTERVAL_S",
			Value: "1",
		}},
	}
}

func liveRayWorkloadSlice(g gomega.Gomega, c client.Client, ns, sliceName string) *kueue.Workload {
	ginkgo.GinkgoHelper()
	wls := &kueue.WorkloadList{}
	g.Expect(c.List(ctx, wls, client.InNamespace(ns))).To(gomega.Succeed())
	var live []kueue.Workload
	for i := range wls.Items {
		if workloadslicing.SliceName(&wls.Items[i]) == sliceName &&
			!apimeta.IsStatusConditionTrue(wls.Items[i].Status.Conditions, kueue.WorkloadFinished) {
			live = append(live, wls.Items[i])
		}
	}
	g.Expect(live).To(gomega.HaveLen(1))
	return &live[0]
}

func registerRayAutoscalingTests(testContext func() rayAutoscalingTestContext) {
	ginkgo.Describe("Ray worker-side autoscaling", ginkgo.Label("feature:kuberay-multikueue-autoscaling"), func() {
		ginkgo.It("Should reflect worker-side autoscaler resizes (up, down, and up again) of a RayJob's child RayCluster back on the manager", func() {
			tc := testContext()
			runRayJobAutoscalingTest(tc.managerNs, tc.managerCq, tc.managerLq, tc.multiKueueAc, tc.kubernetesClients)
		})

		ginkgo.It("Should apply RayService Serve updates in place and reflect autoscaler resizes back on the manager", ginkgo.Serial, func() {
			tc := testContext()
			runRayServiceAutoscalingTest(tc.managerNs, tc.managerLq, tc.multiKueueAc, tc.kubernetesClients)
		})

		ginkgo.It("Should reflect worker-side autoscaler resizes (up, down, and up again) of an elastic RayCluster back on the manager", func() {
			tc := testContext()
			runRayClusterAutoscalingTest(tc.managerNs, tc.managerCq, tc.managerLq, tc.multiKueueAc, tc.kubernetesClients)
		})

		ginkgo.It("Should admit two consecutive RayCluster scale-ups one worker at a time", func() {
			tc := testContext()
			runRayClusterSequentialScaleUpTest(tc.managerNs, tc.managerLq, tc.multiKueueAc, tc.kubernetesClients)
		})

		ginkgo.It("Should re-admit a preempted autoscaled RayCluster using the replicas from the manager spec", func() {
			tc := testContext()
			runRayClusterReadmissionAfterPreemptionTest(
				tc.managerNs,
				tc.managerLq,
				tc.managerHighWPC,
				tc.managerLowWPC,
				tc.multiKueueAc,
				tc.kubernetesClients,
			)
		})

		ginkgo.It("Should stop an autoscaled RayCluster whose scale-up is preempted after the worker admits it but before the remote is repointed", func() {
			tc := testContext()
			runRayClusterPreemptionBeforeRepointTest(
				tc.managerNs,
				tc.managerLq,
				tc.managerHighWPC,
				tc.managerLowWPC,
				tc.multiKueueAc,
				tc.kubernetesClients,
			)
		})

		ginkgo.It("Should keep a RayJob running when its scale-up slice is replaced on the worker before the RayJob adopts it", func() {
			tc := testContext()
			runRayJobSliceReplacedBeforeAdoptionTest(tc.managerNs, tc.managerLq, tc.multiKueueAc, tc.kubernetesClients)
		})

		ginkgo.It("Should stop an autoscaled RayCluster whose scale-up is preempted on the manager before the worker admits it", func() {
			tc := testContext()
			runRayClusterPreemptionBeforeWorkerAdmissionTest(
				tc.managerNs,
				tc.managerCq,
				tc.managerLq,
				tc.managerHighWPC,
				tc.managerLowWPC,
				tc.multiKueueAc,
				tc.kubernetesClients,
			)
		})
	})
}

// prebuiltWorkloadMarkerCEL returns a CEL expression that evaluates to the
// prebuilt-workload marker of obj, read from the annotation or the label.
func prebuiltWorkloadMarkerCEL(obj string) string {
	const markerKey = "kueue.x-k8s.io/prebuilt-workload-name"
	return fmt.Sprintf("(has(%[1]s.metadata.annotations) && %[2]q in %[1]s.metadata.annotations ? %[1]s.metadata.annotations[%[2]q] : "+
		"(has(%[1]s.metadata.labels) && %[2]q in %[1]s.metadata.labels ? %[1]s.metadata.labels[%[2]q] : ''))", obj, markerKey)
}

// rejectUpdatesOnWorker creates a ValidatingAdmissionPolicy on a worker cluster
// that rejects updates of the matched objects for which expression is false.
// It returns the binding, so that the test can delete it to lift the rejection.
func rejectUpdatesOnWorker(workerClient client.Client, name string, resource schema.GroupResource, match, expression, message string) *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
	ginkgo.GinkgoHelper()
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
		Name: name,
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: new(admissionregistrationv1.Fail),
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					Operations:  []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
					APIGroups:   []string{resource.Group},
					APIVersions: []string{"*"},
					Resources:   []string{resource.Resource},
				}},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "scope", Expression: match}},
			Validations:     []admissionregistrationv1.Validation{{Expression: expression, Message: message}},
		},
	}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		Name: name,
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	behavioral.MustCreate(ctx, workerClient, policy)
	ginkgo.DeferCleanup(func() {
		behavioral.ExpectObjectToBeDeleted(ctx, workerClient, policy, true)
	})
	behavioral.MustCreate(ctx, workerClient, binding)
	ginkgo.DeferCleanup(func() {
		behavioral.ExpectObjectToBeDeleted(ctx, workerClient, binding, true)
	})
	return binding
}

func runRayClusterSequentialScaleUpTest(
	managerNs *corev1.Namespace,
	managerLq *kueue.LocalQueue,
	multiKueueAc *kueue.AdmissionCheck,
	kubernetesClients kubernetesClientsMap,
) {
	const (
		workerResource = "worker-unit"
		actorA         = "raycluster-sequential-scale-up-actor-a"
		actorB         = "raycluster-sequential-scale-up-actor-b"
	)

	rayCluster := testingraycluster.MakeCluster("raycluster-sequential-scale-up", managerNs.Name).
		Suspend(true).
		SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Queue(managerLq.Name).
		WithEnableAutoscaling(new(true)).
		WithAutoscalerOptions(fastAutoscalerOptions()).
		FirstWorkerGroupReplicas(0, 0, 2).
		RayStartParam(rayv1.HeadNode, "num-cpus", "0").
		RayStartParam(rayv1.WorkerNode, "resources", fmt.Sprintf(`'{%q: 1}'`, workerResource)).
		Request(rayv1.HeadNode, corev1.ResourceCPU, "750m").
		Limit(rayv1.HeadNode, corev1.ResourceCPU, "1").
		Request(rayv1.WorkerNode, corev1.ResourceCPU, "250m").
		Limit(rayv1.WorkerNode, corev1.ResourceCPU, "400m").
		Image(rayv1.HeadNode, e2e.GetKuberayTestImage(), []string{}).
		Image(rayv1.WorkerNode, e2e.GetKuberayTestImage(), []string{}).
		TerminationGracePeriod(1).
		Obj()

	ginkgo.By("Creating the elastic RayCluster with zero initial workers", func() {
		behavioral.MustCreate(ctx, k8sManagerClient, rayCluster)
	})

	gomega.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(rayCluster), rayCluster)).To(gomega.Succeed())
	wlLookupKey := types.NamespacedName{
		Name:      jobframework.GetWorkloadNameForOwnerWithGVKAndGeneration(rayCluster.Name, rayCluster.UID, rayv1.GroupVersion.WithKind("RayCluster"), rayCluster.GetGeneration()),
		Namespace: managerNs.Name,
	}
	admittedWorkerName := e2e.ExpectWorkloadsToBeAdmittedAndGetWorkerName(ctx, k8sManagerClient, wlLookupKey, multiKueueAc.Name)
	// The Ray and autoscaler containers in the head Pod request 1250m in total,
	// exceeding worker2's 1200m ClusterQueue quota. This ensures placement on
	// worker1, where the Ray autoscaler has enough quota to scale up to two worker Pods.
	gomega.Expect(admittedWorkerName).To(gomega.HavePrefix("worker1-"))
	admittedWorker := kubernetesClients[admittedWorkerName]
	workerClient := admittedWorker.client
	rayClusterKey := client.ObjectKeyFromObject(rayCluster)

	ginkgo.By("Waiting for the zero-worker RayCluster to become ready on the worker cluster", func() {
		workerRayCluster := &rayv1.RayCluster{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(workerClient.Get(ctx, rayClusterKey, workerRayCluster)).To(gomega.Succeed())
			g.Expect(ptr.Deref(workerRayCluster.Spec.Suspend, true)).To(gomega.BeFalse())
			g.Expect(apimeta.IsStatusConditionTrue(workerRayCluster.Status.Conditions, string(rayv1.HeadPodReady))).To(gomega.BeTrue())
			g.Expect(workerRayCluster.Status.DesiredWorkerReplicas).To(gomega.Equal(int32(0)))
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("RayCluster did not become ready", workerRayCluster))
	})

	initialSlice := liveRayWorkloadSlice(gomega.Default, k8sManagerClient, managerNs.Name, wlLookupKey.Name)
	ginkgo.By("Creating the first actor so the autoscaler scales from zero to one worker", func() {
		e2e.CreateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, rayClusterKey, actorA, workerResource,
		)
	})

	var firstScaleUpSlice *kueue.Workload
	ginkgo.By("Checking the first scale-up is admitted and exactly one worker runs", func() {
		firstScaleUpSlice = behavioral.ExpectNewWorkloadSliceWithTimeout(ctx, k8sManagerClient, initialSlice, behavioral.MediumTimeout)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(firstScaleUpSlice), firstScaleUpSlice)).To(gomega.Succeed())

			workerPods, err := e2e.GetRayClusterWorkerPods(ctx, workerClient, rayClusterKey, corev1.PodRunning)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(workerPods).To(gomega.HaveLen(1))

			g.Expect(podset.FindPodSetByName(firstScaleUpSlice.Spec.PodSets, "workers-group-0").Count).To(gomega.Equal(int32(1)))
			g.Expect(apimeta.IsStatusConditionTrue(firstScaleUpSlice.Status.Conditions, kueue.WorkloadAdmitted)).To(gomega.BeTrue())
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.By("Creating the second actor so the autoscaler requests a second worker", func() {
		e2e.CreateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, rayClusterKey, actorB, workerResource,
		)
	})

	ginkgo.By("Checking the second scale-up is admitted and exactly two workers run", func() {
		secondScaleUpSlice := behavioral.ExpectNewWorkloadSliceWithTimeout(ctx, k8sManagerClient, firstScaleUpSlice, behavioral.MediumTimeout)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(secondScaleUpSlice), secondScaleUpSlice)).To(gomega.Succeed())

			workerPods, err := e2e.GetRayClusterWorkerPods(ctx, workerClient, rayClusterKey, corev1.PodRunning)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(workerPods).To(gomega.HaveLen(2))

			g.Expect(podset.FindPodSetByName(secondScaleUpSlice.Spec.PodSets, "workers-group-0").Count).To(gomega.Equal(int32(2)))
			g.Expect(apimeta.IsStatusConditionTrue(secondScaleUpSlice.Status.Conditions, kueue.WorkloadAdmitted)).To(gomega.BeTrue())
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})
}

func runRayJobAutoscalingTest(
	managerNs *corev1.Namespace,
	managerCq *kueue.ClusterQueue,
	managerLq *kueue.LocalQueue,
	multiKueueAc *kueue.AdmissionCheck,
	kubernetesClients kubernetesClientsMap,
) {
	const (
		workerResource = "worker-unit"
		actorA         = "rayjob-actor-a"
		actorB         = "rayjob-actor-b"
		actorC         = "rayjob-actor-c"
	)
	rayJob := testingrayjob.MakeJob("rayjob-autoscale", managerNs.Name).
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Queue(managerLq.Name).
		WithSubmissionMode(rayv1.K8sJobMode).
		EnableInTreeAutoscaling().
		Entrypoint("python -c \"import time; time.sleep(3600)\"").
		RayStartParam(rayv1.HeadNode, "num-cpus", "0").
		RayStartParam(rayv1.WorkerNode, "resources", fmt.Sprintf(`'{%q: 1}'`, workerResource)).
		RequestAndLimit(rayv1.HeadNode, corev1.ResourceCPU, "750m").
		RequestAndLimit(rayv1.WorkerNode, corev1.ResourceCPU, "250m").
		// Keep the total CPU request at 2 cores when the RayCluster scales to two
		// workers, matching the manager and worker1 ClusterQueue quotas.
		WithSubmitterPodTemplate(corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "rayjob-submitter",
						Image: e2e.GetKuberayTestImage(),
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
							Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
						},
					},
				},
				RestartPolicy: corev1.RestartPolicyNever,
			},
		}).
		Image(rayv1.HeadNode, e2e.GetKuberayTestImage()).
		Image(rayv1.WorkerNode, e2e.GetKuberayTestImage()).
		Obj()
	rayJob.Spec.RayClusterSpec.AutoscalerOptions = fastAutoscalerOptions()
	rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Replicas = new(int32(0))
	rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].MinReplicas = new(int32(0))
	rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].MaxReplicas = new(int32(2))

	ginkgo.By("Creating the elastic autoscaling RayJob", func() {
		behavioral.MustCreate(ctx, k8sManagerClient, rayJob)
	})

	workloads := behavioral.ExpectWorkloadsInNamespace(ctx, k8sManagerClient, managerNs.Name, 1)
	wlLookupKey := client.ObjectKeyFromObject(&workloads[0])
	admittedWorkerName := e2e.ExpectWorkloadsToBeAdmittedAndGetWorkerName(ctx, k8sManagerClient, wlLookupKey, multiKueueAc.Name)
	// The Ray and autoscaler containers in the head Pod request 1250m in total,
	// exceeding worker2's 1200m ClusterQueue quota. This ensures placement on
	// worker1, where the Ray autoscaler has enough quota to scale up to two worker Pods.
	gomega.Expect(admittedWorkerName).To(gomega.HavePrefix("worker1-"))
	admittedWorker := kubernetesClients[admittedWorkerName]
	workerClient := admittedWorker.client

	workerRayJob := &rayv1.RayJob{}
	workerRayCluster := &rayv1.RayCluster{}
	ginkgo.By("Waiting for the RayJob to create its child RayCluster on the worker cluster", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(workerClient.Get(ctx, client.ObjectKeyFromObject(rayJob), workerRayJob)).To(gomega.Succeed())
			g.Expect(workerRayJob.Status.RayClusterName).NotTo(gomega.BeEmpty())
			g.Expect(workerClient.Get(ctx, client.ObjectKey{Name: workerRayJob.Status.RayClusterName, Namespace: workerRayJob.Namespace}, workerRayCluster)).To(gomega.Succeed())
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("RayJob did not create its child RayCluster", workerRayJob))
	})
	childKey := client.ObjectKeyFromObject(workerRayCluster)

	ginkgo.By("Waiting for the zero-worker child RayCluster to become ready on the worker cluster", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(workerClient.Get(ctx, childKey, workerRayCluster)).To(gomega.Succeed())
			g.Expect(ptr.Deref(workerRayCluster.Spec.Suspend, false)).To(gomega.BeFalse())
			g.Expect(apimeta.IsStatusConditionTrue(workerRayCluster.Status.Conditions, string(rayv1.HeadPodReady))).To(gomega.BeTrue())
			g.Expect(workerRayCluster.Status.DesiredWorkerReplicas).To(gomega.Equal(int32(0)))
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("RayJob child RayCluster did not become ready", workerRayCluster))
	})

	ginkgo.By("Creating two detached actors so the autoscaler scales the child up to two workers", func() {
		e2e.CreateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, childKey, actorA, workerResource,
		)
		e2e.CreateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, childKey, actorB, workerResource,
		)
	})

	var upSliceName string
	ginkgo.By("Checking the scale-up is reflected on the manager", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			workerPods, err := e2e.GetRayClusterWorkerPods(ctx, workerClient, childKey, corev1.PodRunning)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(workerPods).To(gomega.HaveLen(2))

			createdRayJob := &rayv1.RayJob{}
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(rayJob), createdRayJob)).To(gomega.Succeed())
			g.Expect(createdRayJob.Annotations).To(gomega.HaveKeyWithValue(
				workloadraycluster.RayClusterPodsetReplicaSizesAnnotation, `[{"name":"workers-group-0","count":2}]`))

			managerCQ := &kueue.ClusterQueue{}
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(managerCq), managerCQ)).To(gomega.Succeed())
			g.Expect(managerCQ.Status.AdmittedWorkloads).To(gomega.Equal(int32(1)))
			upSlice := liveRayWorkloadSlice(g, k8sManagerClient, managerNs.Name, wlLookupKey.Name)
			upSliceName = upSlice.Name
			g.Expect(podset.FindPodSetByName(upSlice.Spec.PodSets, "workers-group-0").Count).To(gomega.Equal(int32(2)))
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.By("Terminating both actors so the autoscaler scales the child back down to zero workers", func() {
		e2e.TerminateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, childKey, actorA,
		)
		e2e.TerminateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, childKey, actorB,
		)
	})

	ginkgo.By("Checking the scale-down is reflected on the manager", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			workerPods, err := e2e.GetRayClusterWorkerPods(ctx, workerClient, childKey, corev1.PodRunning)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(workerPods).To(gomega.BeEmpty())

			createdRayJob := &rayv1.RayJob{}
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(rayJob), createdRayJob)).To(gomega.Succeed())
			g.Expect(createdRayJob.Annotations).To(gomega.HaveKeyWithValue(
				workloadraycluster.RayClusterPodsetReplicaSizesAnnotation, `[{"name":"workers-group-0","count":0}]`))

			managerCQ := &kueue.ClusterQueue{}
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(managerCq), managerCQ)).To(gomega.Succeed())
			g.Expect(managerCQ.Status.AdmittedWorkloads).To(gomega.Equal(int32(1)))
			downSlice := liveRayWorkloadSlice(g, k8sManagerClient, managerNs.Name, wlLookupKey.Name)
			g.Expect(downSlice.Name).To(gomega.Equal(upSliceName))
			g.Expect(podset.FindPodSetByName(downSlice.Spec.PodSets, "workers-group-0").Count).To(gomega.Equal(int32(0)))
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.By("Creating one detached actor so the autoscaler scales the child back up to one worker", func() {
		e2e.CreateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, childKey, actorC, workerResource,
		)
	})

	ginkgo.By("Checking the second scale-up is reflected on the manager", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			workerPods, err := e2e.GetRayClusterWorkerPods(ctx, workerClient, childKey, corev1.PodRunning)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(workerPods).To(gomega.HaveLen(1))

			createdRayJob := &rayv1.RayJob{}
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(rayJob), createdRayJob)).To(gomega.Succeed())
			g.Expect(createdRayJob.Annotations).To(gomega.HaveKeyWithValue(
				workloadraycluster.RayClusterPodsetReplicaSizesAnnotation, `[{"name":"workers-group-0","count":1}]`))

			managerCQ := &kueue.ClusterQueue{}
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(managerCq), managerCQ)).To(gomega.Succeed())
			g.Expect(managerCQ.Status.AdmittedWorkloads).To(gomega.Equal(int32(1)))
			newUpSlice := liveRayWorkloadSlice(g, k8sManagerClient, managerNs.Name, wlLookupKey.Name)
			g.Expect(newUpSlice.Name).NotTo(gomega.Equal(upSliceName))
			g.Expect(podset.FindPodSetByName(newUpSlice.Spec.PodSets, "workers-group-0").Count).To(gomega.Equal(int32(1)))
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})
}

func runRayClusterAutoscalingTest(
	managerNs *corev1.Namespace,
	managerCq *kueue.ClusterQueue,
	managerLq *kueue.LocalQueue,
	multiKueueAc *kueue.AdmissionCheck,
	kubernetesClients kubernetesClientsMap,
) {
	const (
		workerResource = "worker-unit"
		actorA         = "raycluster-actor-a"
		actorB         = "raycluster-actor-b"
		actorC         = "raycluster-actor-c"
	)
	rayCluster := testingraycluster.MakeCluster("raycluster-autoscale", managerNs.Name).
		Suspend(true).
		SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Queue(managerLq.Name).
		WithEnableAutoscaling(new(true)).
		WithAutoscalerOptions(fastAutoscalerOptions()).
		FirstWorkerGroupReplicas(0, 0, 2).
		RayStartParam(rayv1.HeadNode, "num-cpus", "0").
		RayStartParam(rayv1.WorkerNode, "resources", fmt.Sprintf(`'{%q: 1}'`, workerResource)).
		Request(rayv1.HeadNode, corev1.ResourceCPU, "750m").
		Limit(rayv1.HeadNode, corev1.ResourceCPU, "1").
		Request(rayv1.WorkerNode, corev1.ResourceCPU, "250m").
		Limit(rayv1.WorkerNode, corev1.ResourceCPU, "400m").
		Image(rayv1.HeadNode, e2e.GetKuberayTestImage(), []string{}).
		Image(rayv1.WorkerNode, e2e.GetKuberayTestImage(), []string{}).
		TerminationGracePeriod(1).
		Obj()

	ginkgo.By("Creating the elastic autoscaling RayCluster", func() {
		behavioral.MustCreate(ctx, k8sManagerClient, rayCluster)
	})

	gomega.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(rayCluster), rayCluster)).To(gomega.Succeed())
	wlLookupKey := types.NamespacedName{
		Name:      jobframework.GetWorkloadNameForOwnerWithGVKAndGeneration(rayCluster.Name, rayCluster.UID, rayv1.GroupVersion.WithKind("RayCluster"), rayCluster.GetGeneration()),
		Namespace: managerNs.Name,
	}
	admittedWorkerName := e2e.ExpectWorkloadsToBeAdmittedAndGetWorkerName(ctx, k8sManagerClient, wlLookupKey, multiKueueAc.Name)
	// The Ray and autoscaler containers in the head Pod request 1250m in total,
	// exceeding worker2's 1200m ClusterQueue quota. This ensures placement on
	// worker1, where the Ray autoscaler has enough quota to scale up to two worker Pods.
	gomega.Expect(admittedWorkerName).To(gomega.HavePrefix("worker1-"))
	admittedWorker := kubernetesClients[admittedWorkerName]
	workerClient := admittedWorker.client
	rayClusterKey := client.ObjectKeyFromObject(rayCluster)

	ginkgo.By("Waiting for the zero-worker RayCluster to become ready on the worker cluster", func() {
		workerRayCluster := &rayv1.RayCluster{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(workerClient.Get(ctx, rayClusterKey, workerRayCluster)).To(gomega.Succeed())
			g.Expect(ptr.Deref(workerRayCluster.Spec.Suspend, true)).To(gomega.BeFalse())
			g.Expect(apimeta.IsStatusConditionTrue(workerRayCluster.Status.Conditions, string(rayv1.HeadPodReady))).To(gomega.BeTrue())
			g.Expect(workerRayCluster.Status.DesiredWorkerReplicas).To(gomega.Equal(int32(0)))
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("RayCluster did not become ready", workerRayCluster))
	})

	ginkgo.By("Creating two detached actors so the autoscaler scales up to two workers", func() {
		e2e.CreateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, rayClusterKey, actorA, workerResource,
		)
		e2e.CreateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, rayClusterKey, actorB, workerResource,
		)
	})

	var upSliceName string
	ginkgo.By("Checking the scale-up is reflected on the manager and worker", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			workerPods, err := e2e.GetRayClusterWorkerPods(ctx, workerClient, rayClusterKey, corev1.PodRunning)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(workerPods).To(gomega.HaveLen(2))

			createdRayCluster := &rayv1.RayCluster{}
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(rayCluster), createdRayCluster)).To(gomega.Succeed())
			g.Expect(createdRayCluster.Annotations).To(gomega.HaveKeyWithValue(
				workloadraycluster.RayClusterPodsetReplicaSizesAnnotation, `[{"name":"workers-group-0","count":2}]`))
			g.Expect(createdRayCluster.Status.DesiredWorkerReplicas).To(gomega.Equal(int32(2)))

			managerCQ := &kueue.ClusterQueue{}
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(managerCq), managerCQ)).To(gomega.Succeed())
			g.Expect(managerCQ.Status.AdmittedWorkloads).To(gomega.Equal(int32(1)))
			upSlice := liveRayWorkloadSlice(g, k8sManagerClient, managerNs.Name, wlLookupKey.Name)
			upSliceName = upSlice.Name
			g.Expect(podset.FindPodSetByName(upSlice.Spec.PodSets, "workers-group-0").Count).To(gomega.Equal(int32(2)))

			workerSlice := liveRayWorkloadSlice(g, workerClient, managerNs.Name, wlLookupKey.Name)
			g.Expect(apimeta.IsStatusConditionTrue(workerSlice.Status.Conditions, kueue.WorkloadAdmitted)).To(gomega.BeTrue())
			g.Expect(podset.FindPodSetByName(workerSlice.Spec.PodSets, "workers-group-0").Count).To(gomega.Equal(int32(2)))
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.By("Checking the worker RayCluster keeps the autoscaled size", func() {
		gomega.Consistently(func(g gomega.Gomega) {
			workerRayCluster := &rayv1.RayCluster{}
			g.Expect(workerClient.Get(ctx, rayClusterKey, workerRayCluster)).To(gomega.Succeed())
			g.Expect(ptr.Deref(workerRayCluster.Spec.WorkerGroupSpecs[0].Replicas, -1)).To(gomega.BeEquivalentTo(int32(2)))
			g.Expect(ptr.Deref(workerRayCluster.Spec.Suspend, false)).To(gomega.BeFalse())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.By("Terminating both actors so the autoscaler scales back down to zero workers", func() {
		e2e.TerminateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, rayClusterKey, actorA,
		)
		e2e.TerminateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, rayClusterKey, actorB,
		)
	})

	ginkgo.By("Checking the scale-down is reflected on the manager and worker", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			workerPods, err := e2e.GetRayClusterWorkerPods(ctx, workerClient, rayClusterKey, corev1.PodRunning)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(workerPods).To(gomega.BeEmpty())

			createdRayCluster := &rayv1.RayCluster{}
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(rayCluster), createdRayCluster)).To(gomega.Succeed())
			g.Expect(createdRayCluster.Annotations).To(gomega.HaveKeyWithValue(
				workloadraycluster.RayClusterPodsetReplicaSizesAnnotation, `[{"name":"workers-group-0","count":0}]`))
			g.Expect(createdRayCluster.Status.DesiredWorkerReplicas).To(gomega.Equal(int32(0)))

			managerCQ := &kueue.ClusterQueue{}
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(managerCq), managerCQ)).To(gomega.Succeed())
			g.Expect(managerCQ.Status.AdmittedWorkloads).To(gomega.Equal(int32(1)))
			downSlice := liveRayWorkloadSlice(g, k8sManagerClient, managerNs.Name, wlLookupKey.Name)
			g.Expect(downSlice.Name).To(gomega.Equal(upSliceName))
			g.Expect(podset.FindPodSetByName(downSlice.Spec.PodSets, "workers-group-0").Count).To(gomega.Equal(int32(0)))

			workerSlice := liveRayWorkloadSlice(g, workerClient, managerNs.Name, wlLookupKey.Name)
			g.Expect(apimeta.IsStatusConditionTrue(workerSlice.Status.Conditions, kueue.WorkloadAdmitted)).To(gomega.BeTrue())
			g.Expect(podset.FindPodSetByName(workerSlice.Spec.PodSets, "workers-group-0").Count).To(gomega.Equal(int32(0)))
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.By("Checking the worker RayCluster keeps running at the scaled-down size", func() {
		gomega.Consistently(func(g gomega.Gomega) {
			workerRayCluster := &rayv1.RayCluster{}
			g.Expect(workerClient.Get(ctx, rayClusterKey, workerRayCluster)).To(gomega.Succeed())
			g.Expect(ptr.Deref(workerRayCluster.Spec.WorkerGroupSpecs[0].Replicas, -1)).To(gomega.BeEquivalentTo(int32(0)))
			g.Expect(ptr.Deref(workerRayCluster.Spec.Suspend, false)).To(gomega.BeFalse())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.By("Creating one detached actor so the autoscaler scales back up to one worker", func() {
		e2e.CreateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, rayClusterKey, actorC, workerResource,
		)
	})

	ginkgo.By("Checking the second scale-up is reflected on the manager and worker", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			workerPods, err := e2e.GetRayClusterWorkerPods(ctx, workerClient, rayClusterKey, corev1.PodRunning)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(workerPods).To(gomega.HaveLen(1))

			createdRayCluster := &rayv1.RayCluster{}
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(rayCluster), createdRayCluster)).To(gomega.Succeed())
			g.Expect(createdRayCluster.Annotations).To(gomega.HaveKeyWithValue(
				workloadraycluster.RayClusterPodsetReplicaSizesAnnotation, `[{"name":"workers-group-0","count":1}]`))
			g.Expect(createdRayCluster.Status.DesiredWorkerReplicas).To(gomega.Equal(int32(1)))

			managerCQ := &kueue.ClusterQueue{}
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(managerCq), managerCQ)).To(gomega.Succeed())
			g.Expect(managerCQ.Status.AdmittedWorkloads).To(gomega.Equal(int32(1)))
			newUpSlice := liveRayWorkloadSlice(g, k8sManagerClient, managerNs.Name, wlLookupKey.Name)
			g.Expect(newUpSlice.Name).NotTo(gomega.Equal(upSliceName))
			g.Expect(podset.FindPodSetByName(newUpSlice.Spec.PodSets, "workers-group-0").Count).To(gomega.Equal(int32(1)))

			workerSlice := liveRayWorkloadSlice(g, workerClient, managerNs.Name, wlLookupKey.Name)
			g.Expect(apimeta.IsStatusConditionTrue(workerSlice.Status.Conditions, kueue.WorkloadAdmitted)).To(gomega.BeTrue())
			g.Expect(podset.FindPodSetByName(workerSlice.Spec.PodSets, "workers-group-0").Count).To(gomega.Equal(int32(1)))
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.By("Checking the worker RayCluster keeps the re-scaled-up size", func() {
		gomega.Consistently(func(g gomega.Gomega) {
			workerRayCluster := &rayv1.RayCluster{}
			g.Expect(workerClient.Get(ctx, rayClusterKey, workerRayCluster)).To(gomega.Succeed())
			g.Expect(ptr.Deref(workerRayCluster.Spec.WorkerGroupSpecs[0].Replicas, -1)).To(gomega.BeEquivalentTo(int32(1)))
			g.Expect(ptr.Deref(workerRayCluster.Spec.Suspend, false)).To(gomega.BeFalse())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})
}

func runRayClusterReadmissionAfterPreemptionTest(
	managerNs *corev1.Namespace,
	managerLq *kueue.LocalQueue,
	managerHighWPC *kueue.WorkloadPriorityClass,
	managerLowWPC *kueue.WorkloadPriorityClass,
	multiKueueAc *kueue.AdmissionCheck,
	kubernetesClients kubernetesClientsMap,
) {
	const (
		workerResource = "worker-unit"
		actorA         = "raycluster-preemption-actor-a"
		actorB         = "raycluster-preemption-actor-b"
	)
	rayCluster := testingraycluster.MakeCluster("raycluster-preemption", managerNs.Name).
		Suspend(true).
		SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Queue(managerLq.Name).
		WorkloadPriorityClass(managerLowWPC.Name).
		WithEnableAutoscaling(new(true)).
		WithAutoscalerOptions(fastAutoscalerOptions()).
		FirstWorkerGroupReplicas(1, 1, 2).
		RayStartParam(rayv1.HeadNode, "num-cpus", "0").
		RayStartParam(rayv1.WorkerNode, "resources", fmt.Sprintf(`'{%q: 1}'`, workerResource)).
		Request(rayv1.HeadNode, corev1.ResourceCPU, "500m").
		Limit(rayv1.HeadNode, corev1.ResourceCPU, "1").
		Request(rayv1.WorkerNode, corev1.ResourceCPU, "250m").
		Limit(rayv1.WorkerNode, corev1.ResourceCPU, "400m").
		Image(rayv1.HeadNode, e2e.GetKuberayTestImage(), []string{}).
		Image(rayv1.WorkerNode, e2e.GetKuberayTestImage(), []string{}).
		TerminationGracePeriod(1).
		Obj()

	ginkgo.By("Creating the low-priority elastic RayCluster with one worker in its manager spec", func() {
		behavioral.MustCreate(ctx, k8sManagerClient, rayCluster)
	})

	gomega.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(rayCluster), rayCluster)).To(gomega.Succeed())
	wlLookupKey := types.NamespacedName{
		Name:      jobframework.GetWorkloadNameForOwnerWithGVKAndGeneration(rayCluster.Name, rayCluster.UID, rayv1.GroupVersion.WithKind("RayCluster"), rayCluster.GetGeneration()),
		Namespace: managerNs.Name,
	}
	admittedWorkerName := e2e.ExpectWorkloadsToBeAdmittedAndGetWorkerName(ctx, k8sManagerClient, wlLookupKey, multiKueueAc.Name)
	// The head Pod (Ray and autoscaler containers) plus the initial worker request
	// 1250m in total, exceeding worker2's 1200m ClusterQueue quota. This ensures
	// placement on worker1, where the autoscaler can scale up to two worker Pods.
	gomega.Expect(admittedWorkerName).To(gomega.HavePrefix("worker1-"))
	admittedWorker := kubernetesClients[admittedWorkerName]
	workerClient := admittedWorker.client
	rayClusterKey := client.ObjectKeyFromObject(rayCluster)

	ginkgo.By("Creating two actors so the worker-side autoscaler scales from one worker to two", func() {
		e2e.CreateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, rayClusterKey, actorA, workerResource,
		)
		e2e.CreateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, rayClusterKey, actorB, workerResource,
		)
	})

	var (
		scaledSlice         *kueue.Workload
		workerRayClusterUID types.UID
	)
	ginkgo.By("Checking the manager spec stays at one worker while the runtime annotation and workload slice reflect two", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			workerPods, err := e2e.GetRayClusterWorkerPods(ctx, workerClient, rayClusterKey, corev1.PodRunning)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(workerPods).To(gomega.HaveLen(2))

			workerRayCluster := &rayv1.RayCluster{}
			g.Expect(workerClient.Get(ctx, rayClusterKey, workerRayCluster)).To(gomega.Succeed())
			workerRayClusterUID = workerRayCluster.UID

			createdRayCluster := &rayv1.RayCluster{}
			g.Expect(k8sManagerClient.Get(ctx, rayClusterKey, createdRayCluster)).To(gomega.Succeed())
			g.Expect(ptr.Deref(createdRayCluster.Spec.WorkerGroupSpecs[0].Replicas, -1)).To(gomega.Equal(int32(1)))
			g.Expect(createdRayCluster.Annotations).To(gomega.HaveKeyWithValue(
				workloadraycluster.RayClusterPodsetReplicaSizesAnnotation, `[{"name":"workers-group-0","count":2}]`))

			createdSlice := liveRayWorkloadSlice(g, k8sManagerClient, managerNs.Name, wlLookupKey.Name)
			g.Expect(workload.IsAdmitted(createdSlice)).To(gomega.BeTrue())
			g.Expect(podset.FindPodSetByName(createdSlice.Spec.PodSets, "workers-group-0").Count).To(gomega.Equal(int32(2)))
			scaledSlice = createdSlice.DeepCopy()
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	// The manager ClusterQueue has 2 CPU. Including the autoscaler sidecar, the
	// scaled RayCluster reserves 1500m (1 CPU head + two 250m workers), so this
	// 750m high-priority Job preempts it. While the Job remains admitted, the
	// remaining 1250m is exactly enough for the RayCluster's manager spec (1 CPU
	// head + one 250m worker), but not for the stale two-worker runtime state.
	// Requesting two units of the virtual high-cost GPU resource forces the Job
	// onto worker1 because worker2 has quota for only one.
	highJob := testingjob.MakeJob("raycluster-preemptor", managerNs.Name).
		Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
		WorkloadPriorityClass(managerHighWPC.Name).
		Queue(kueue.LocalQueueName(managerLq.Name)).
		RequestAndLimit(corev1.ResourceCPU, "750m").
		RequestAndLimit(corev1.ResourceName(extraResourceGPUHighCost), "2").
		TerminationGracePeriod(1).
		Obj()
	ginkgo.By("Creating a high-priority Job that preempts the autoscaled RayCluster", func() {
		behavioral.MustCreate(ctx, k8sManagerClient, highJob)
	})
	highWlKey := types.NamespacedName{
		Name:      workloadjob.GetWorkloadNameForJob(highJob.Name, highJob.UID),
		Namespace: managerNs.Name,
	}

	ginkgo.By("Checking the scaled RayCluster has been preempted and the high-priority Job remains admitted", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			createdSlice := &kueue.Workload{}
			g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(scaledSlice), createdSlice)).To(gomega.Succeed())
			g.Expect(createdSlice.Status.SchedulingStats).NotTo(gomega.BeNil())
			g.Expect(createdSlice.Status.SchedulingStats.Evictions).To(gomega.ContainElement(gomega.And(
				gomega.HaveField("Reason", kueue.WorkloadEvictedByPreemption),
				gomega.HaveField("Count", gomega.BeNumerically(">=", 1)),
			)))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		highJobWorkerName := e2e.ExpectWorkloadsToBeAdmittedAndGetWorkerName(ctx, k8sManagerClient, highWlKey, multiKueueAc.Name)
		gomega.Expect(highJobWorkerName).To(gomega.HavePrefix("worker1-"))
	})

	ginkgo.By("Checking the high-priority Job exists on worker1 and not on worker2", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sWorker1Client.Get(ctx, client.ObjectKeyFromObject(highJob), highJob.DeepCopy())).To(gomega.Succeed())
			g.Expect(k8sWorker2Client.Get(ctx, client.ObjectKeyFromObject(highJob), highJob.DeepCopy())).To(utiltesting.BeNotFoundError())
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.By("Checking the RayCluster is re-admitted from its one-worker manager spec", func() {
		readmittedSliceKey := client.ObjectKeyFromObject(scaledSlice)
		gomega.Eventually(func(g gomega.Gomega) {
			highWl := &kueue.Workload{}
			g.Expect(k8sManagerClient.Get(ctx, highWlKey, highWl)).To(gomega.Succeed())
			g.Expect(workload.IsAdmitted(highWl)).To(gomega.BeTrue())

			createdRayCluster := &rayv1.RayCluster{}
			g.Expect(k8sManagerClient.Get(ctx, rayClusterKey, createdRayCluster)).To(gomega.Succeed())
			g.Expect(ptr.Deref(createdRayCluster.Spec.WorkerGroupSpecs[0].Replicas, -1)).To(gomega.Equal(int32(1)))

			workerRayCluster := &rayv1.RayCluster{}
			g.Expect(workerClient.Get(ctx, rayClusterKey, workerRayCluster)).To(gomega.Succeed())
			g.Expect(workerRayCluster.UID).NotTo(gomega.Equal(workerRayClusterUID))
			g.Expect(ptr.Deref(workerRayCluster.Spec.WorkerGroupSpecs[0].Replicas, -1)).To(gomega.Equal(int32(1)))

			createdSlice := &kueue.Workload{}
			g.Expect(k8sManagerClient.Get(ctx, readmittedSliceKey, createdSlice)).To(gomega.Succeed())
			g.Expect(podset.FindPodSetByName(createdSlice.Spec.PodSets, "workers-group-0").Count).To(gomega.Equal(int32(1)))
			g.Expect(workload.IsAdmitted(createdSlice)).To(gomega.BeTrue())
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())

		readmittedWorkerName := e2e.ExpectWorkloadsToBeAdmittedAndGetWorkerName(ctx, k8sManagerClient, readmittedSliceKey, multiKueueAc.Name)
		gomega.Expect(readmittedWorkerName).To(gomega.HavePrefix("worker1-"))
	})
}

func runRayClusterPreemptionBeforeRepointTest(
	managerNs *corev1.Namespace,
	managerLq *kueue.LocalQueue,
	managerHighWPC *kueue.WorkloadPriorityClass,
	managerLowWPC *kueue.WorkloadPriorityClass,
	multiKueueAc *kueue.AdmissionCheck,
	kubernetesClients kubernetesClientsMap,
) {
	const (
		workerResource = "worker-unit"
		actor          = "raycluster-preempted-before-repoint-actor"
	)
	rayCluster := testingraycluster.MakeCluster("raycluster-preempted-before-repoint", managerNs.Name).
		Suspend(true).
		SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Queue(managerLq.Name).
		WorkloadPriorityClass(managerLowWPC.Name).
		WithEnableAutoscaling(new(true)).
		WithAutoscalerOptions(fastAutoscalerOptions()).
		FirstWorkerGroupReplicas(0, 0, 1).
		RayStartParam(rayv1.HeadNode, "num-cpus", "0").
		RayStartParam(rayv1.WorkerNode, "resources", fmt.Sprintf(`'{%q: 1}'`, workerResource)).
		Request(rayv1.HeadNode, corev1.ResourceCPU, "750m").
		Limit(rayv1.HeadNode, corev1.ResourceCPU, "1").
		Request(rayv1.WorkerNode, corev1.ResourceCPU, "250m").
		Limit(rayv1.WorkerNode, corev1.ResourceCPU, "400m").
		Image(rayv1.HeadNode, e2e.GetKuberayTestImage(), []string{}).
		Image(rayv1.WorkerNode, e2e.GetKuberayTestImage(), []string{}).
		TerminationGracePeriod(1).
		Obj()

	ginkgo.By("Creating the low-priority elastic RayCluster with zero initial workers", func() {
		behavioral.MustCreate(ctx, k8sManagerClient, rayCluster)
	})

	gomega.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(rayCluster), rayCluster)).To(gomega.Succeed())
	wlLookupKey := types.NamespacedName{
		Name:      jobframework.GetWorkloadNameForOwnerWithGVKAndGeneration(rayCluster.Name, rayCluster.UID, rayv1.GroupVersion.WithKind("RayCluster"), rayCluster.GetGeneration()),
		Namespace: managerNs.Name,
	}
	admittedWorkerName := e2e.ExpectWorkloadsToBeAdmittedAndGetWorkerName(ctx, k8sManagerClient, wlLookupKey, multiKueueAc.Name)
	// The Ray and autoscaler containers in the head Pod request 1250m in total,
	// exceeding worker2's 1200m ClusterQueue quota. This ensures placement on
	// worker1, which has quota for the 1500m scale-up.
	gomega.Expect(admittedWorkerName).To(gomega.HavePrefix("worker1-"))
	admittedWorker := kubernetesClients[admittedWorkerName]
	workerClient := admittedWorker.client
	rayClusterKey := client.ObjectKeyFromObject(rayCluster)

	var workerRayClusterUID types.UID
	// The manager keeps the quota of an evicted RayCluster while the status
	// copied from the worker reports it as ready.
	ginkgo.By("Waiting for the zero-worker RayCluster to be ready on the worker and on the manager", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			workerRayCluster := &rayv1.RayCluster{}
			g.Expect(workerClient.Get(ctx, rayClusterKey, workerRayCluster)).To(gomega.Succeed())
			g.Expect(ptr.Deref(workerRayCluster.Spec.Suspend, true)).To(gomega.BeFalse())
			g.Expect(workerRayCluster.Status.State).To(gomega.Equal(rayv1.Ready))
			g.Expect(workerRayCluster.Status.DesiredWorkerReplicas).To(gomega.Equal(int32(0)))
			workerRayClusterUID = workerRayCluster.UID

			managerRayCluster := &rayv1.RayCluster{}
			g.Expect(k8sManagerClient.Get(ctx, rayClusterKey, managerRayCluster)).To(gomega.Succeed())
			g.Expect(managerRayCluster.Status.State).To(gomega.Equal(rayv1.Ready))
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	initialSlice := liveRayWorkloadSlice(gomega.Default, k8sManagerClient, managerNs.Name, wlLookupKey.Name)

	// The manager repoints the remote RayCluster onto a replacement slice in the same
	// reconcile in which it observes the worker admission, so a preemption rarely
	// lands in between. Reject changes of the prebuilt-workload marker of this
	// RayCluster on worker1 to hold the remote on the initial slice.
	var binding *admissionregistrationv1.ValidatingAdmissionPolicyBinding
	ginkgo.By("Rejecting repoints of the remote RayCluster on worker1", func() {
		binding = rejectUpdatesOnWorker(workerClient, "reject-repoint-"+managerNs.Name,
			rayv1.GroupVersion.WithResource("rayclusters").GroupResource(),
			fmt.Sprintf("object.metadata.namespace == %q && object.metadata.name == %q", rayClusterKey.Namespace, rayClusterKey.Name),
			prebuiltWorkloadMarkerCEL("object")+" == "+prebuiltWorkloadMarkerCEL("oldObject"),
			"repointing the RayCluster is rejected by the test",
		)

		gomega.Eventually(func(g gomega.Gomega) {
			workerRayCluster := &rayv1.RayCluster{}
			g.Expect(workerClient.Get(ctx, rayClusterKey, workerRayCluster)).To(gomega.Succeed())
			jobframework.SetPrebuiltWorkloadName(workerRayCluster, "dry-run")
			err := workerClient.Update(ctx, workerRayCluster, client.DryRunAll)
			g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("repointing the RayCluster is rejected by the test")))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.By("Creating an actor so the worker-side autoscaler scales from zero workers to one", func() {
		e2e.CreateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, rayClusterKey, actor, workerResource,
		)
	})

	var scaleUpSliceKey types.NamespacedName
	ginkgo.By("Checking worker1 admits the scale-up slice while the remote RayCluster still points at the initial slice", func() {
		scaleUpSliceKey = client.ObjectKeyFromObject(behavioral.ExpectNewWorkloadSliceWithTimeout(ctx, k8sManagerClient, initialSlice, behavioral.MediumTimeout))
		gomega.Eventually(func(g gomega.Gomega) {
			workerSlice := &kueue.Workload{}
			g.Expect(workerClient.Get(ctx, scaleUpSliceKey, workerSlice)).To(gomega.Succeed())
			g.Expect(workload.IsAdmitted(workerSlice)).To(gomega.BeTrue())

			workerInitialSlice := &kueue.Workload{}
			g.Expect(workerClient.Get(ctx, client.ObjectKeyFromObject(initialSlice), workerInitialSlice)).To(gomega.Succeed())
			g.Expect(workloadslicing.IsReplaced(workerInitialSlice.Status)).To(gomega.BeTrue())

			workerRayCluster := &rayv1.RayCluster{}
			g.Expect(workerClient.Get(ctx, rayClusterKey, workerRayCluster)).To(gomega.Succeed())
			g.Expect(jobframework.PrebuiltWorkloadNameFor(workerRayCluster)).To(gomega.Equal(initialSlice.Name))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	// The manager ClusterQueue has 2 CPU and the scale-up slice reserves 1500m, so
	// this 750m high-priority Job preempts it. Requesting two units of the virtual
	// high-cost GPU resource forces the Job onto worker1, because worker2 has quota
	// for only one.
	highJob := testingjob.MakeJob("raycluster-preempted-before-repoint-preemptor", managerNs.Name).
		Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
		WorkloadPriorityClass(managerHighWPC.Name).
		Queue(kueue.LocalQueueName(managerLq.Name)).
		RequestAndLimit(corev1.ResourceCPU, "750m").
		RequestAndLimit(corev1.ResourceName(extraResourceGPUHighCost), "2").
		TerminationGracePeriod(1).
		Obj()
	ginkgo.By("Creating a high-priority Job that preempts the scale-up slice", func() {
		behavioral.MustCreate(ctx, k8sManagerClient, highJob)
	})
	highWlKey := types.NamespacedName{
		Name:      workloadjob.GetWorkloadNameForJob(highJob.Name, highJob.UID),
		Namespace: managerNs.Name,
	}

	ginkgo.By("Checking the scale-up slice is preempted on the manager and deactivated on worker1", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			managerSlice := &kueue.Workload{}
			g.Expect(k8sManagerClient.Get(ctx, scaleUpSliceKey, managerSlice)).To(gomega.Succeed())
			g.Expect(managerSlice.Status.SchedulingStats).NotTo(gomega.BeNil())
			g.Expect(managerSlice.Status.SchedulingStats.Evictions).To(gomega.ContainElement(
				gomega.HaveField("Reason", kueue.WorkloadEvictedByPreemption)))

			workerSlice := &kueue.Workload{}
			g.Expect(workerClient.Get(ctx, scaleUpSliceKey, workerSlice)).To(gomega.Succeed())
			g.Expect(workload.IsActive(workerSlice)).To(gomega.BeFalse())
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.By("Allowing repoints of the remote RayCluster again", func() {
		behavioral.ExpectObjectToBeDeleted(ctx, workerClient, binding, true)
	})

	ginkgo.By("Checking the original RayCluster stops on worker1 and the high-priority Job is admitted", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			workerRayCluster := &rayv1.RayCluster{}
			err := workerClient.Get(ctx, rayClusterKey, workerRayCluster)
			if err == nil {
				g.Expect(workerRayCluster.UID).NotTo(gomega.Equal(workerRayClusterUID))
			} else {
				g.Expect(err).To(utiltesting.BeNotFoundError())
			}
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())

		highJobWorkerName := e2e.ExpectWorkloadsToBeAdmittedAndGetWorkerName(ctx, k8sManagerClient, highWlKey, multiKueueAc.Name)
		gomega.Expect(highJobWorkerName).To(gomega.HavePrefix("worker1-"))
	})
}

// runRayJobSliceReplacedBeforeAdoptionTest covers two scale-ups that reach a
// worker in quick succession: the second scale-up slice replaces the first one
// before the worker RayJob adopts it, while the RayJob still points at the
// first one. Two ValidatingAdmissionPolicies on the worker hold that window
// open: one rejects adoption of new slices, the other rejects repoints of the
// RayJob.
func runRayJobSliceReplacedBeforeAdoptionTest(
	managerNs *corev1.Namespace,
	managerLq *kueue.LocalQueue,
	multiKueueAc *kueue.AdmissionCheck,
	kubernetesClients kubernetesClientsMap,
) {
	const (
		workerResource  = "worker-unit"
		actorA          = "rayjob-replaced-before-adoption-actor-a"
		actorB          = "rayjob-replaced-before-adoption-actor-b"
		adoptionMessage = "adopting a Workload slice is rejected by the test"
		repointMessage  = "repointing the RayJob is rejected by the test"
	)
	rayJob := testingrayjob.MakeJob("rayjob-replaced-before-adoption", managerNs.Name).
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Queue(managerLq.Name).
		WithSubmissionMode(rayv1.K8sJobMode).
		EnableInTreeAutoscaling().
		Entrypoint("python -c \"import time; time.sleep(3600)\"").
		RayStartParam(rayv1.HeadNode, "num-cpus", "0").
		RayStartParam(rayv1.WorkerNode, "resources", fmt.Sprintf(`'{%q: 1}'`, workerResource)).
		RequestAndLimit(rayv1.HeadNode, corev1.ResourceCPU, "750m").
		RequestAndLimit(rayv1.WorkerNode, corev1.ResourceCPU, "250m").
		// Keep the total CPU request at 2 cores when the RayCluster scales to two
		// workers, matching the manager and worker1 ClusterQueue quotas.
		WithSubmitterPodTemplate(corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "rayjob-submitter",
						Image: e2e.GetKuberayTestImage(),
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
							Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
						},
					},
				},
				RestartPolicy: corev1.RestartPolicyNever,
			},
		}).
		Image(rayv1.HeadNode, e2e.GetKuberayTestImage()).
		Image(rayv1.WorkerNode, e2e.GetKuberayTestImage()).
		Obj()
	rayJob.Spec.RayClusterSpec.AutoscalerOptions = fastAutoscalerOptions()
	rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Replicas = new(int32(0))
	rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].MinReplicas = new(int32(0))
	rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].MaxReplicas = new(int32(2))

	ginkgo.By("Creating the elastic autoscaling RayJob", func() {
		behavioral.MustCreate(ctx, k8sManagerClient, rayJob)
	})

	workloads := behavioral.ExpectWorkloadsInNamespace(ctx, k8sManagerClient, managerNs.Name, 1)
	initialSliceKey := client.ObjectKeyFromObject(&workloads[0])
	admittedWorkerName := e2e.ExpectWorkloadsToBeAdmittedAndGetWorkerName(ctx, k8sManagerClient, initialSliceKey, multiKueueAc.Name)
	// The Ray and autoscaler containers in the head Pod request 1250m in total,
	// exceeding worker2's 1200m ClusterQueue quota. This ensures placement on
	// worker1, where the Ray autoscaler has enough quota to scale up to two worker Pods.
	gomega.Expect(admittedWorkerName).To(gomega.HavePrefix("worker1-"))
	admittedWorker := kubernetesClients[admittedWorkerName]
	workerClient := admittedWorker.client
	rayJobKey := client.ObjectKeyFromObject(rayJob)

	workerRayJob := &rayv1.RayJob{}
	workerRayCluster := &rayv1.RayCluster{}
	ginkgo.By("Waiting for the worker RayJob to adopt the initial slice and for its child RayCluster to be ready", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(workerClient.Get(ctx, rayJobKey, workerRayJob)).To(gomega.Succeed())
			g.Expect(workerRayJob.Status.RayClusterName).NotTo(gomega.BeEmpty())
			g.Expect(workerClient.Get(ctx, client.ObjectKey{Name: workerRayJob.Status.RayClusterName, Namespace: workerRayJob.Namespace}, workerRayCluster)).To(gomega.Succeed())
			g.Expect(apimeta.IsStatusConditionTrue(workerRayCluster.Status.Conditions, string(rayv1.HeadPodReady))).To(gomega.BeTrue())

			workerInitialSlice := &kueue.Workload{}
			g.Expect(workerClient.Get(ctx, initialSliceKey, workerInitialSlice)).To(gomega.Succeed())
			g.Expect(workerInitialSlice.OwnerReferences).NotTo(gomega.BeEmpty())
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})
	childKey := client.ObjectKeyFromObject(workerRayCluster)
	childUID := workerRayCluster.UID

	var adoptionBinding *admissionregistrationv1.ValidatingAdmissionPolicyBinding
	ginkgo.By("Rejecting adoption of new slices on worker1", func() {
		hasRayJobOwner := func(obj string) string {
			return fmt.Sprintf("(has(%[1]s.metadata.ownerReferences) && %[1]s.metadata.ownerReferences.exists(r, r.kind == 'RayJob'))", obj)
		}
		adoptionBinding = rejectUpdatesOnWorker(workerClient, "reject-adoption-"+managerNs.Name,
			kueue.SchemeGroupVersion.WithResource("workloads").GroupResource(),
			fmt.Sprintf("object.metadata.namespace == %q", managerNs.Name),
			hasRayJobOwner("oldObject")+" || !"+hasRayJobOwner("object"),
			adoptionMessage,
		)

		// Probe with an inactive Workload that no controller acts on, because the
		// scale-up slice does not exist yet.
		probe := utiltestingapi.MakeWorkload("reject-adoption-probe", managerNs.Name).Active(false).Obj()
		behavioral.MustCreate(ctx, workerClient, probe)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, workerClient, probe, true)
		})
		gomega.Eventually(func(g gomega.Gomega) {
			wl := &kueue.Workload{}
			g.Expect(workerClient.Get(ctx, client.ObjectKeyFromObject(probe), wl)).To(gomega.Succeed())
			wl.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: rayv1.GroupVersion.String(),
				Kind:       "RayJob",
				Name:       rayJob.Name,
				UID:        workerRayJob.UID,
			}}
			err := workerClient.Update(ctx, wl, client.DryRunAll)
			g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(adoptionMessage)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.By("Creating an actor so the autoscaler scales the child up to one worker", func() {
		e2e.CreateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, childKey, actorA, workerResource,
		)
	})

	var sliceAKey types.NamespacedName
	ginkgo.By("Checking the worker RayJob points at the first scale-up slice, admitted on worker1 and not adopted", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(workerClient.Get(ctx, rayJobKey, workerRayJob)).To(gomega.Succeed())
			sliceAKey = types.NamespacedName{Name: jobframework.PrebuiltWorkloadNameFor(workerRayJob), Namespace: managerNs.Name}
			g.Expect(sliceAKey.Name).NotTo(gomega.Equal(initialSliceKey.Name))

			workerSliceA := &kueue.Workload{}
			g.Expect(workerClient.Get(ctx, sliceAKey, workerSliceA)).To(gomega.Succeed())
			g.Expect(workload.IsAdmitted(workerSliceA)).To(gomega.BeTrue())
			g.Expect(workerSliceA.OwnerReferences).To(gomega.BeEmpty())
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	var repointBinding *admissionregistrationv1.ValidatingAdmissionPolicyBinding
	ginkgo.By("Rejecting repoints of the worker RayJob", func() {
		repointBinding = rejectUpdatesOnWorker(workerClient, "reject-repoint-"+managerNs.Name,
			rayv1.GroupVersion.WithResource("rayjobs").GroupResource(),
			fmt.Sprintf("object.metadata.namespace == %q && object.metadata.name == %q", rayJobKey.Namespace, rayJobKey.Name),
			prebuiltWorkloadMarkerCEL("object")+" == "+prebuiltWorkloadMarkerCEL("oldObject"),
			repointMessage,
		)
		gomega.Eventually(func(g gomega.Gomega) {
			job := &rayv1.RayJob{}
			g.Expect(workerClient.Get(ctx, rayJobKey, job)).To(gomega.Succeed())
			jobframework.SetPrebuiltWorkloadName(job, "dry-run")
			err := workerClient.Update(ctx, job, client.DryRunAll)
			g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(repointMessage)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.By("Creating a second actor so the second scale-up slice replaces the first one on worker1", func() {
		e2e.CreateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, childKey, actorB, workerResource,
		)
		gomega.Eventually(func(g gomega.Gomega) {
			workerSliceA := &kueue.Workload{}
			g.Expect(workerClient.Get(ctx, sliceAKey, workerSliceA)).To(gomega.Succeed())
			g.Expect(workloadslicing.IsReplaced(workerSliceA.Status)).To(gomega.BeTrue())
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.By("Checking the worker RayJob keeps running its RayCluster while it points at the replaced slice", func() {
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(workerClient.Get(ctx, rayJobKey, workerRayJob)).To(gomega.Succeed())
			g.Expect(jobframework.PrebuiltWorkloadNameFor(workerRayJob)).To(gomega.Equal(sliceAKey.Name))
			g.Expect(workerRayJob.Spec.Suspend).To(gomega.BeFalse())
			child := &rayv1.RayCluster{}
			g.Expect(workerClient.Get(ctx, childKey, child)).To(gomega.Succeed())
			g.Expect(child.UID).To(gomega.Equal(childUID))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.By("Allowing adoption of slices and repoints of the worker RayJob again", func() {
		behavioral.ExpectObjectToBeDeleted(ctx, workerClient, repointBinding, true)
		behavioral.ExpectObjectToBeDeleted(ctx, workerClient, adoptionBinding, true)
	})

	ginkgo.By("Checking the worker RayJob runs two workers in its original RayCluster", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(workerClient.Get(ctx, rayJobKey, workerRayJob)).To(gomega.Succeed())
			g.Expect(workerRayJob.Spec.Suspend).To(gomega.BeFalse())
			g.Expect(jobframework.PrebuiltWorkloadNameFor(workerRayJob)).NotTo(gomega.Equal(sliceAKey.Name))

			child := &rayv1.RayCluster{}
			g.Expect(workerClient.Get(ctx, childKey, child)).To(gomega.Succeed())
			g.Expect(child.UID).To(gomega.Equal(childUID))
			workerPods, err := e2e.GetRayClusterWorkerPods(ctx, workerClient, childKey, corev1.PodRunning)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(workerPods).To(gomega.HaveLen(2))
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	// The worker RayJob never adopts the replaced slice, so the garbage
	// collector of worker1 does not delete it with the RayJob.
	var sliceName string
	ginkgo.By("Checking the replaced slice is not adopted by the worker RayJob", func() {
		workerSliceA := &kueue.Workload{}
		gomega.Expect(workerClient.Get(ctx, sliceAKey, workerSliceA)).To(gomega.Succeed())
		gomega.Expect(workloadslicing.IsReplaced(workerSliceA.Status)).To(gomega.BeTrue())
		gomega.Expect(workerSliceA.OwnerReferences).To(gomega.BeEmpty())
		sliceName = workloadslicing.SliceName(workerSliceA)
	})

	ginkgo.By("Deleting the RayJob on the manager", func() {
		gomega.Expect(k8sManagerClient.Delete(ctx, rayJob)).To(gomega.Succeed())
	})

	ginkgo.By("Checking all slices of the RayJob on worker1, including the replaced slice that was not adopted, are deleted", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(workerClient.Get(ctx, rayJobKey, &rayv1.RayJob{})).To(utiltesting.BeNotFoundError())
			wls := &kueue.WorkloadList{}
			g.Expect(workerClient.List(ctx, wls, client.InNamespace(managerNs.Name))).To(gomega.Succeed())
			var remaining []string
			for i := range wls.Items {
				if workloadslicing.SliceName(&wls.Items[i]) == sliceName {
					remaining = append(remaining, wls.Items[i].Name)
				}
			}
			g.Expect(remaining).To(gomega.BeEmpty())
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})
}

func runRayClusterPreemptionBeforeWorkerAdmissionTest(
	managerNs *corev1.Namespace,
	managerCq *kueue.ClusterQueue,
	managerLq *kueue.LocalQueue,
	managerHighWPC *kueue.WorkloadPriorityClass,
	managerLowWPC *kueue.WorkloadPriorityClass,
	multiKueueAc *kueue.AdmissionCheck,
	kubernetesClients kubernetesClientsMap,
) {
	const (
		workerResource = "worker-unit"
		actorName      = "raycluster-unadmitted-scale-up-actor"
	)
	rayCluster := testingraycluster.MakeCluster("raycluster-unadmitted-scale-up", managerNs.Name).
		Suspend(true).
		SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Queue(managerLq.Name).
		WorkloadPriorityClass(managerLowWPC.Name).
		WithEnableAutoscaling(new(true)).
		WithAutoscalerOptions(fastAutoscalerOptions()).
		FirstWorkerGroupReplicas(0, 0, 1).
		RayStartParam(rayv1.HeadNode, "num-cpus", "0").
		RayStartParam(rayv1.WorkerNode, "resources", fmt.Sprintf(`'{%q: 1}'`, workerResource)).
		Request(rayv1.HeadNode, corev1.ResourceCPU, "750m").
		Limit(rayv1.HeadNode, corev1.ResourceCPU, "1").
		Request(rayv1.WorkerNode, corev1.ResourceCPU, "250m").
		Limit(rayv1.WorkerNode, corev1.ResourceCPU, "400m").
		Image(rayv1.HeadNode, e2e.GetKuberayTestImage(), []string{}).
		Image(rayv1.WorkerNode, e2e.GetKuberayTestImage(), []string{}).
		TerminationGracePeriod(1).
		Obj()

	ginkgo.By("Creating the low-priority elastic RayCluster with no workers", func() {
		behavioral.MustCreate(ctx, k8sManagerClient, rayCluster)
	})

	gomega.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(rayCluster), rayCluster)).To(gomega.Succeed())
	wlLookupKey := types.NamespacedName{
		Name:      jobframework.GetWorkloadNameForOwnerWithGVKAndGeneration(rayCluster.Name, rayCluster.UID, rayv1.GroupVersion.WithKind("RayCluster"), rayCluster.GetGeneration()),
		Namespace: managerNs.Name,
	}
	admittedWorkerName := e2e.ExpectWorkloadsToBeAdmittedAndGetWorkerName(ctx, k8sManagerClient, wlLookupKey, multiKueueAc.Name)
	// The Ray and autoscaler containers in the head Pod request 1250m in total,
	// exceeding worker2's 1200m ClusterQueue quota. This ensures placement on
	// worker1.
	gomega.Expect(admittedWorkerName).To(gomega.HavePrefix("worker1-"))
	admittedWorker := kubernetesClients[admittedWorkerName]
	workerClient := admittedWorker.client
	rayClusterKey := client.ObjectKeyFromObject(rayCluster)

	// The manager keeps the quota of an evicted RayCluster while the status
	// copied from the worker reports it as ready.
	ginkgo.By("Waiting for the RayCluster to be ready on the worker and on the manager", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			workerRayCluster := &rayv1.RayCluster{}
			g.Expect(workerClient.Get(ctx, rayClusterKey, workerRayCluster)).To(gomega.Succeed())
			g.Expect(ptr.Deref(workerRayCluster.Spec.Suspend, true)).To(gomega.BeFalse())
			g.Expect(workerRayCluster.Status.State).To(gomega.Equal(rayv1.Ready))

			managerRayCluster := &rayv1.RayCluster{}
			g.Expect(k8sManagerClient.Get(ctx, rayClusterKey, managerRayCluster)).To(gomega.Succeed())
			g.Expect(managerRayCluster.Status.State).To(gomega.Equal(rayv1.Ready))
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	// Shrink worker1's ClusterQueue to exactly the running RayCluster, so that
	// worker1 cannot admit the 1500m scale-up slice while the manager can.
	ginkgo.By("Leaving worker1 no quota for a scale-up", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			workerCq := &kueue.ClusterQueue{}
			g.Expect(workerClient.Get(ctx, client.ObjectKeyFromObject(managerCq), workerCq)).To(gomega.Succeed())
			resources := workerCq.Spec.ResourceGroups[0].Flavors[0].Resources
			for i := range resources {
				if resources[i].Name == corev1.ResourceCPU {
					resources[i].NominalQuota = resource.MustParse("1250m")
				}
			}
			g.Expect(workerClient.Update(ctx, workerCq)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	initialSlice := liveRayWorkloadSlice(gomega.Default, k8sManagerClient, managerNs.Name, wlLookupKey.Name)
	ginkgo.By("Creating an actor so the worker-side autoscaler scales from zero workers to one", func() {
		e2e.CreateDetachedRayActor(
			ctx, workerClient, admittedWorker.cfg, admittedWorker.restClient, rayClusterKey, actorName, workerResource,
		)
	})

	var scaleUpSliceKey types.NamespacedName
	ginkgo.By("Checking the scale-up slice holds quota on the manager but is pending on worker1", func() {
		scaleUpSliceKey = client.ObjectKeyFromObject(behavioral.ExpectNewWorkloadSliceWithTimeout(ctx, k8sManagerClient, initialSlice, behavioral.MediumTimeout))
		gomega.Eventually(func(g gomega.Gomega) {
			managerSlice := &kueue.Workload{}
			g.Expect(k8sManagerClient.Get(ctx, scaleUpSliceKey, managerSlice)).To(gomega.Succeed())
			g.Expect(workload.HasQuotaReservation(managerSlice)).To(gomega.BeTrue())

			workerSlice := &kueue.Workload{}
			g.Expect(workerClient.Get(ctx, scaleUpSliceKey, workerSlice)).To(gomega.Succeed())
			g.Expect(workload.HasQuotaReservation(workerSlice)).To(gomega.BeFalse())

			workerInitialSlice := &kueue.Workload{}
			g.Expect(workerClient.Get(ctx, client.ObjectKeyFromObject(initialSlice), workerInitialSlice)).To(gomega.Succeed())
			g.Expect(workload.IsAdmitted(workerInitialSlice)).To(gomega.BeTrue())
			g.Expect(apimeta.IsStatusConditionTrue(workerInitialSlice.Status.Conditions, kueue.WorkloadFinished)).To(gomega.BeFalse())
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	// The manager ClusterQueue has 2 CPU and the scale-up slice reserves 1500m, so
	// this 750m high-priority Job preempts it. Requesting two units of the virtual
	// high-cost GPU resource forces the Job onto worker1, because worker2 has quota
	// for only one; the Job fits there only after the RayCluster stops.
	highJob := testingjob.MakeJob("raycluster-unadmitted-scale-up-preemptor", managerNs.Name).
		Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
		WorkloadPriorityClass(managerHighWPC.Name).
		Queue(kueue.LocalQueueName(managerLq.Name)).
		RequestAndLimit(corev1.ResourceCPU, "750m").
		RequestAndLimit(corev1.ResourceName(extraResourceGPUHighCost), "2").
		TerminationGracePeriod(1).
		Obj()
	ginkgo.By("Creating a high-priority Job that preempts the scale-up slice", func() {
		behavioral.MustCreate(ctx, k8sManagerClient, highJob)
	})
	highWlKey := types.NamespacedName{
		Name:      workloadjob.GetWorkloadNameForJob(highJob.Name, highJob.UID),
		Namespace: managerNs.Name,
	}

	ginkgo.By("Checking the scale-up slice is preempted on the manager", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			managerSlice := &kueue.Workload{}
			g.Expect(k8sManagerClient.Get(ctx, scaleUpSliceKey, managerSlice)).To(gomega.Succeed())
			g.Expect(managerSlice.Status.SchedulingStats).NotTo(gomega.BeNil())
			g.Expect(managerSlice.Status.SchedulingStats.Evictions).To(gomega.ContainElement(
				gomega.HaveField("Reason", kueue.WorkloadEvictedByPreemption)))
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	// The preempted slice is requeued with the manager's zero workers and is admitted again
	// on the manager next to the high-priority Job, but no worker has 1250m left for it
	// (worker1 keeps 500m, worker2 has 1200m), so the RayCluster is not recreated.
	ginkgo.By("Checking the RayCluster is deleted on worker1 and the high-priority Job is admitted there", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(workerClient.Get(ctx, rayClusterKey, &rayv1.RayCluster{})).To(utiltesting.BeNotFoundError())
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())

		highJobWorkerName := e2e.ExpectWorkloadsToBeAdmittedAndGetWorkerName(ctx, k8sManagerClient, highWlKey, multiKueueAc.Name)
		gomega.Expect(highJobWorkerName).To(gomega.HavePrefix("worker1-"))
	})
}
