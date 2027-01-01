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
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	rayctrlcommon "github.com/ray-project/kuberay/ray-operator/controllers/ray/common"
	rayutils "github.com/ray-project/kuberay/ray-operator/controllers/ray/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	podcontroller "sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	workloadraycluster "sigs.k8s.io/kueue/pkg/controller/jobs/raycluster"
	workloadrayjob "sigs.k8s.io/kueue/pkg/controller/jobs/rayjob"
	workloadrayservice "sigs.k8s.io/kueue/pkg/controller/jobs/rayservice"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utilpodset "sigs.k8s.io/kueue/pkg/util/podset"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	testingraycluster "sigs.k8s.io/kueue/pkg/util/testingjobs/raycluster"
	testingrayjob "sigs.k8s.io/kueue/pkg/util/testingjobs/rayjob"
	testingrayservice "sigs.k8s.io/kueue/pkg/util/testingjobs/rayservice"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/e2e"
)

// findContainer returns the container with the given name, or nil if absent.
func findContainer(containers []corev1.Container, name string) *corev1.Container {
	for i := range containers {
		if containers[i].Name == name {
			return &containers[i]
		}
	}
	return nil
}

const (
	// objectStoreMemory is the Ray object store memory (bytes) set on each node
	// to avoid Ray auto-sizing it too large for the constrained test environment.
	objectStoreMemory = "100000000"
)

func rayServeCurlCmd(rayServiceName, query string) []string {
	serveSvcName := rayutils.GenerateServeServiceName(rayServiceName)
	return []string{"curl", "-sS", "--fail", "--max-time", "60", "--retry", "5", "--retry-connrefused", "--retry-delay", "2", fmt.Sprintf("http://%s:8000/%s", serveSvcName, query)}
}

func waitForRayServiceReadyToServe(rayService *rayv1.RayService) *rayv1.RayService {
	ginkgo.GinkgoHelper()
	createdRayService := &rayv1.RayService{}
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rayService), createdRayService)).To(gomega.Succeed())
		g.Expect(createdRayService.Spec.Suspend).To(gomega.BeFalse())
		g.Expect(apimeta.IsStatusConditionTrue(createdRayService.Status.Conditions, string(rayv1.RayServiceReady))).To(gomega.BeTrue())
	}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("RayService did not become ready to serve", createdRayService))
	return createdRayService
}

func startServeClientPod(ns string) *corev1.Pod {
	ginkgo.GinkgoHelper()
	pod := testingpod.MakePod("serve-client", ns).
		Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
		TerminationGracePeriod(1).
		Obj()
	gomega.Expect(k8sClient.Create(ctx, pod)).To(gomega.Succeed())
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
		g.Expect(pod.Status.Phase).To(gomega.Equal(corev1.PodRunning))
	}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
	return pod
}

var _ = ginkgo.Describe("Kuberay", ginkgo.Label("area:singlecluster", "feature:kuberay"), func() {
	var (
		ns                 *corev1.Namespace
		rf                 *kueue.ResourceFlavor
		cq                 *kueue.ClusterQueue
		lq                 *kueue.LocalQueue
		resourceFlavorName string
		clusterQueueName   string
		localQueueName     string
	)

	ginkgo.BeforeEach(func() {
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "kuberay-e2e-")
		resourceFlavorName = "kuberay-rf-" + ns.Name
		clusterQueueName = "kuberay-cq-" + ns.Name
		localQueueName = "kuberay-lq-" + ns.Name

		rf = utiltestingapi.MakeResourceFlavor(resourceFlavorName).Obj()
		gomega.Expect(k8sClient.Create(ctx, rf)).To(gomega.Succeed())

		cq = utiltestingapi.MakeClusterQueue(clusterQueueName).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas(rf.Name).
					// Head + workers, plus 500m for the autoscaler sidecar that
					// BuildPodSets accounts for on in-tree-autoscaling clusters,
					// with enough headroom for the multi-step scale-up test to
					// reach 5 running workers (head 1 + sidecar 500m + submitter
					// 400m + 5x400m workers = 3.9 CPU).
					Resource(corev1.ResourceCPU, "4").
					Resource(corev1.ResourceMemory, "2Gi").Obj()).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

		lq = utiltestingapi.MakeLocalQueue(localQueueName, ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
		behavioral.ExpectAllPodsInNamespaceDeleted(ctx, k8sClient, ns)
	})

	ginkgo.It("Should run a rayjob if admitted", ginkgo.Label("shard:kuberay-a"), func() {
		kuberayTestImage := e2e.GetKuberayTestImage()

		rayJob := testingrayjob.MakeJob("rayjob", ns.Name).
			Queue(localQueueName).
			WithSubmissionMode(rayv1.K8sJobMode).
			Entrypoint(`python -c "import ray; ray.init(); print(ray.cluster_resources())"`).
			RequestAndLimit(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RayStartParam(rayv1.HeadNode, "object-store-memory", objectStoreMemory).
			RequestAndLimit(rayv1.WorkerNode, corev1.ResourceCPU, "400m").
			RayStartParam(rayv1.WorkerNode, "object-store-memory", objectStoreMemory).
			WithSubmitterPodTemplate(corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "rayjob-submitter",
							Image: kuberayTestImage,
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("300m"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("300m"),
								},
							},
						},
					},
					RestartPolicy: corev1.RestartPolicyOnFailure,
				},
			}).
			TerminationGracePeriod(1).
			Image(rayv1.HeadNode, kuberayTestImage).
			Image(rayv1.WorkerNode, kuberayTestImage).Obj()

		ginkgo.By("Creating the rayJob", func() {
			gomega.Expect(k8sClient.Create(ctx, rayJob)).Should(gomega.Succeed())
		})

		wlLookupKey := types.NamespacedName{Name: workloadrayjob.GetWorkloadNameForRayJob(rayJob.Name, rayJob.UID), Namespace: ns.Name}
		createdWorkload := &kueue.Workload{}
		ginkgo.By("Checking workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking workload is admitted", func() {
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, createdWorkload)
		})

		ginkgo.By("Waiting for the RayJob cluster become ready", func() {
			createdRayJob := &rayv1.RayJob{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rayJob), createdRayJob)).To(gomega.Succeed())
				g.Expect(createdRayJob.Spec.Suspend).To(gomega.BeFalse())
				g.Expect(createdRayJob.Status.JobDeploymentStatus).To(gomega.Equal(rayv1.JobDeploymentStatusRunning))
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("RayJob cluster did not become ready", createdRayJob))
		})

		ginkgo.By("Verify ray job worker pods have queue labels assigned", func() {
			pods := &corev1.PodList{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name))).To(gomega.Succeed())
				g.Expect(pods.Items).ToNot(gomega.BeEmpty())
				for _, pod := range pods.Items {
					g.Expect(pod.Labels[constants.ClusterQueueLabel]).To(gomega.Equal(clusterQueueName))
					g.Expect(pod.Labels[constants.LocalQueueLabel]).To(gomega.Equal(localQueueName))
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsgObjList("Worker pods missing expected queue labels", pods))
		})

		ginkgo.By("Waiting for the RayJob to finish", func() {
			createdRayJob := &rayv1.RayJob{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rayJob), createdRayJob)).To(gomega.Succeed())
				g.Expect(createdRayJob.Status.JobDeploymentStatus).To(gomega.Equal(rayv1.JobDeploymentStatusComplete))
				g.Expect(createdRayJob.Status.JobStatus).To(gomega.Equal(rayv1.JobStatusSucceeded))
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("RayJob did not finish successfully", createdRayJob))
		})
	})

	ginkgo.It("Should keep the workload admitted until KubeRay deletes the RayCluster retained by the TTL", ginkgo.Label("shard:kuberay-a"), func() {
		kuberayTestImage := e2e.GetKuberayTestImage()
		const ttlSecondsAfterFinished = 60

		rayJob := testingrayjob.MakeJob("rayjob-ttl", ns.Name).
			Queue(localQueueName).
			WithSubmissionMode(rayv1.K8sJobMode).
			TTLSecondsAfterFinished(ttlSecondsAfterFinished).
			Entrypoint("python -c \"import ray; ray.init(); print(ray.cluster_resources())\"").
			RequestAndLimit(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RequestAndLimit(rayv1.WorkerNode, corev1.ResourceCPU, "400m").
			TerminationGracePeriod(1).
			Image(rayv1.HeadNode, kuberayTestImage).
			Image(rayv1.WorkerNode, kuberayTestImage).Obj()

		ginkgo.By("Creating the rayJob", func() {
			gomega.Expect(k8sClient.Create(ctx, rayJob)).Should(gomega.Succeed())
		})

		wlLookupKey := types.NamespacedName{Name: workloadrayjob.GetWorkloadNameForRayJob(rayJob.Name, rayJob.UID), Namespace: ns.Name}
		createdWorkload := &kueue.Workload{}
		ginkgo.By("Checking workload is admitted", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, createdWorkload)
		})

		createdRayJob := &rayv1.RayJob{}
		ginkgo.By("Waiting for the RayJob to finish", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rayJob), createdRayJob)).To(gomega.Succeed())
				g.Expect(createdRayJob.Status.JobDeploymentStatus).To(gomega.Equal(rayv1.JobDeploymentStatusComplete))
				g.Expect(createdRayJob.Status.EndTime).NotTo(gomega.BeNil())
				g.Expect(createdRayJob.Status.RayClusterName).NotTo(gomega.BeEmpty())
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("RayJob did not finish", createdRayJob))
		})

		rayClusterKey := types.NamespacedName{Name: createdRayJob.Status.RayClusterName, Namespace: ns.Name}
		// Kueue releases the quota 30s before KubeRay's shutdown deadline to tolerate clock skew.
		cutoff := createdRayJob.Status.EndTime.Add(ttlSecondsAfterFinished*time.Second - 30*time.Second)
		gomega.Expect(time.Until(cutoff)).To(gomega.BeNumerically(">", 10*time.Second), "the RayJob completion was observed too late to check the retention window")
		ginkgo.By("Checking the workload stays admitted while KubeRay retains the RayCluster", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, rayClusterKey, &rayv1.RayCluster{})).To(gomega.Succeed())
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				g.Expect(createdWorkload.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				g.Expect(createdWorkload.Status.Conditions).NotTo(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
			}, time.Until(cutoff)-5*time.Second, behavioral.LongInterval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking the workload finishes after KubeRay deletes the RayCluster", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, rayClusterKey, &rayv1.RayCluster{})).To(utiltesting.BeNotFoundError())
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadToFinish(ctx, k8sClient, wlLookupKey)
			gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			finishedCond := apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadFinished)
			gomega.Expect(finishedCond.LastTransitionTime.Time).NotTo(gomega.BeTemporally("<", cutoff))
		})
	})

	ginkgo.It("Should run a rayjob with InTreeAutoscaling", ginkgo.Label("shard:kuberay-b"), func() {
		kuberayTestImage := e2e.GetKuberayTestImage()

		// Create ConfigMap with Python script
		configMap := &corev1.ConfigMap{
			Name:      "rayjob-autoscaling",
			Namespace: ns.Name,
			Data: map[string]string{
				"sample_code.py": `import ray
import os

ray.init()

@ray.remote(num_cpus=1)
def my_task(x, s):
    import time
    time.sleep(s)
    return x * x

# A queue of 20 short tasks (~200 task-seconds over at most 3 slots:
# 1 on head + 1 per worker) triggers scale-up to 2 workers and keeps
# both busy through pod replacement verification: pending tasks hold
# the demand no matter how long scale-up or replacement takes, and the
# job drains quickly once the queue is empty. With a few long tasks
# instead, their expiry races the autoscaler's idle scale-down
# (idleTimeoutSeconds=10) during verification.
print(ray.get([my_task.remote(i, 10) for i in range(20)]))`,
			},
		}

		volumes := []corev1.Volume{
			{
				Name: "script-volume",
				ConfigMap: &corev1.ConfigMapVolumeSource{
					Name: "rayjob-autoscaling",
				},
			},
		}
		volumeMounts := []corev1.VolumeMount{
			{
				Name:      "script-volume",
				MountPath: "/home/ray/samples",
			},
		}

		rayJob := testingrayjob.MakeJob("rayjob-autoscaling", ns.Name).
			Queue(localQueueName).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			EnableInTreeAutoscaling().
			MaxWorkerReplicas(2).
			WithSubmissionMode(rayv1.K8sJobMode).
			Entrypoint("python /home/ray/samples/sample_code.py").
			RequestAndLimit(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RayStartParam(rayv1.HeadNode, "object-store-memory", objectStoreMemory).
			RequestAndLimit(rayv1.WorkerNode, corev1.ResourceCPU, "400m").
			RayStartParam(rayv1.WorkerNode, "object-store-memory", objectStoreMemory).
			WithSubmitterPodTemplate(corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "rayjob-submitter",
							Image: kuberayTestImage,
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("400m"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("400m"),
								},
							},
						},
					},
					RestartPolicy: corev1.RestartPolicyOnFailure,
				},
			}).
			Image(rayv1.HeadNode, kuberayTestImage).
			Image(rayv1.WorkerNode, kuberayTestImage).
			Volumes(rayv1.HeadNode, volumes).
			VolumeMounts(rayv1.HeadNode, volumeMounts).
			TerminationGracePeriod(1).
			Obj()

		ginkgo.By("Creating the ConfigMap", func() {
			gomega.Expect(k8sClient.Create(ctx, configMap)).Should(gomega.Succeed())
		})

		ginkgo.By("Creating the rayJob", func() {
			gomega.Expect(k8sClient.Create(ctx, rayJob)).Should(gomega.Succeed())
		})

		ginkgo.By("Checking one workload is created", func() {
			workloadList := &kueue.WorkloadList{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.List(ctx, workloadList, client.InNamespace(ns.Name))).To(gomega.Succeed())
				g.Expect(workloadList.Items).NotTo(gomega.BeEmpty(), "Expected at least one workload in namespace")
				hasAdmittedWorkload := false
				for _, wl := range workloadList.Items {
					if workload.IsAdmitted(&wl) || workload.IsFinished(&wl) {
						hasAdmittedWorkload = true
						break
					}
				}
				g.Expect(hasAdmittedWorkload).To(gomega.BeTrue(), "Expected admitted workload")
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsgObjList("No admitted workload found in namespace", workloadList))
		})

		createdRayJob := &rayv1.RayJob{}
		ginkgo.By("Waiting for the RayJob cluster become ready", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rayJob), createdRayJob)).To(gomega.Succeed())
				g.Expect(createdRayJob.Spec.Suspend).To(gomega.BeFalse())
				g.Expect(createdRayJob.Status.JobDeploymentStatus).To(gomega.Equal(rayv1.JobDeploymentStatusRunning))
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("RayJob cluster did not become ready", createdRayJob))
		})
		rayClusterKey := client.ObjectKey{Namespace: createdRayJob.Namespace, Name: createdRayJob.Status.RayClusterName}

		ginkgo.By("Waiting for 3 pods in rayjob namespace", func() {
			// 3 rayjob pods: head, worker, submitter job
			podList := &corev1.PodList{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.List(ctx, podList, client.InNamespace(ns.Name))).To(gomega.Succeed())
				g.Expect(podList.Items).To(gomega.HaveLen(3), "Expected exactly 3 pods in rayjob namespace")
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Waiting for exactly 1 worker pod", func() {
			podList := &corev1.PodList{}
			gomega.Eventually(func(g gomega.Gomega) {
				workerPods, err := e2e.GetRayClusterWorkerPods(ctx, k8sClient, rayClusterKey, corev1.PodRunning)
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(workerPods).To(gomega.HaveLen(1), "Expected exactly 1 running worker Pod")
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsgObjList("Expected exactly 1 worker pod", podList))
		})

		ginkgo.By("Waiting for exactly 1 non-finished admitted workload", func() {
			workloadList := &kueue.WorkloadList{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.List(ctx, workloadList, client.InNamespace(ns.Name))).To(gomega.Succeed())
				activeWorkloads := behavioral.FindNonFinishedWorkloads(workloadList.Items)
				g.Expect(activeWorkloads).To(gomega.HaveLen(1), "Expected exactly 1 non-finished workload")
				g.Expect(workload.IsAdmitted(&activeWorkloads[0])).To(gomega.BeTrue(), "Expected admitted workload")
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Waiting for all 2 worker pods to be running", func() {
			podList := &corev1.PodList{}
			gomega.Eventually(func(g gomega.Gomega) {
				runningWorkers, err := e2e.GetRayClusterWorkerPods(ctx, k8sClient, rayClusterKey, corev1.PodRunning)
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(runningWorkers).To(gomega.HaveLen(2), "Expected 2 running worker pods")
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsgObjList("Did not observe 2 running worker pods", podList))
		})

		var deletedPodName string
		ginkgo.By("Deleting one worker pod", func() {
			runningWorkers, err := e2e.GetRayClusterWorkerPods(ctx, k8sClient, rayClusterKey, corev1.PodRunning)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(runningWorkers).NotTo(gomega.BeEmpty())
			deletedPodName = runningWorkers[0].Name
			gomega.Expect(k8sClient.Delete(ctx, &runningWorkers[0])).To(gomega.Succeed())
		})

		ginkgo.By("Waiting for a new worker pod to replace the deleted one", func() {
			podList := &corev1.PodList{}
			gomega.Eventually(func(g gomega.Gomega) {
				runningWorkers, err := e2e.GetRayClusterWorkerPods(ctx, k8sClient, rayClusterKey, corev1.PodRunning)
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(runningWorkers).To(gomega.HaveLen(2), "Expected 2 running worker pods after replacement")
				for _, pod := range runningWorkers {
					g.Expect(pod.Name).NotTo(gomega.Equal(deletedPodName), "Deleted pod should not be present among running workers")
				}
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsgObjList(fmt.Sprintf("Replacement worker pod did not appear after deleting %q", deletedPodName), podList))
		})

		ginkgo.By("Waiting for the RayJob to finish", func() {
			createdRayJob := &rayv1.RayJob{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rayJob), createdRayJob)).To(gomega.Succeed())
				g.Expect(createdRayJob.Status.JobDeploymentStatus).To(gomega.Equal(rayv1.JobDeploymentStatusComplete))
				g.Expect(createdRayJob.Status.JobStatus).To(gomega.Equal(rayv1.JobStatusSucceeded))
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("RayJob did not finish successfully", createdRayJob))
		})
	})

	ginkgo.It("Should run a rayjob with multi scale-up steps", ginkgo.Label("shard:kuberay-a"), func() {
		kuberayTestImage := e2e.GetKuberayTestImage()

		// Create ConfigMap with Python script that triggers multiple scale-up phases
		configMap := &corev1.ConfigMap{
			Name:      "rayjob-multi-scaleup",
			Namespace: ns.Name,
			Data: map[string]string{
				"sample_code.py": `import ray
import os

ray.init()

# Explicitly request 1 CPU per task to ensure deterministic resource demand.
# Without num_cpus, Ray may detect high logical CPU count from the host
# and not trigger autoscaling.
@ray.remote(num_cpus=1)
def my_task(x, s):
    import time
    time.sleep(s)
    return x * x

# run tasks in sequence to avoid triggering autoscaling in the beginning
print([ray.get(my_task.remote(i, 1)) for i in range(4)])

# run tasks in with low parallelism to trigger autoscaling (scaling up)
# but to still not scale up to the max size
print(ray.get([my_task.remote(i, 8) for i in range(4)]))

# run tasks in parallel to trigger autoscaling (scaling up)
# Use longer sleep (8s) to give autoscaler time to detect demand,
# create workload slices, and schedule new workers.
print(ray.get([my_task.remote(i, 8) for i in range(16)]))

# run tasks in sequence to trigger scaling down; 20 tasks (~25s with
# scheduling overhead) keep the job alive through idle detection
# (idleTimeoutSeconds=10) and the scale-down annotation update
print([ray.get(my_task.remote(i, 1)) for i in range(20)])`,
			},
		}

		volumes := []corev1.Volume{
			{
				Name: "script-volume",
				ConfigMap: &corev1.ConfigMapVolumeSource{
					Name: "rayjob-multi-scaleup",
				},
			},
		}
		volumeMounts := []corev1.VolumeMount{
			{
				Name:      "script-volume",
				MountPath: "/home/ray/samples",
			},
		}

		rayJob := testingrayjob.MakeJob("rayjob-multi-scaleup", ns.Name).
			Queue(localQueueName).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			EnableInTreeAutoscaling().
			WithSubmissionMode(rayv1.K8sJobMode).
			Entrypoint("python /home/ray/samples/sample_code.py").
			RequestAndLimit(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RayStartParam(rayv1.HeadNode, "object-store-memory", objectStoreMemory).
			RequestAndLimit(rayv1.WorkerNode, corev1.ResourceCPU, "400m").
			RayStartParam(rayv1.WorkerNode, "object-store-memory", objectStoreMemory).
			WithSubmitterPodTemplate(corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "rayjob-submitter",
							Image: kuberayTestImage,
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("400m"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("400m"),
								},
							},
						},
					},
					RestartPolicy: corev1.RestartPolicyOnFailure,
				},
			}).
			Image(rayv1.HeadNode, kuberayTestImage).
			Image(rayv1.WorkerNode, kuberayTestImage).
			Volumes(rayv1.HeadNode, volumes).
			VolumeMounts(rayv1.HeadNode, volumeMounts).
			TerminationGracePeriod(1).
			Obj()

		ginkgo.By("Creating the ConfigMap", func() {
			gomega.Expect(k8sClient.Create(ctx, configMap)).Should(gomega.Succeed())
		})

		ginkgo.By("Creating the rayJob", func() {
			gomega.Expect(k8sClient.Create(ctx, rayJob)).Should(gomega.Succeed())
		})

		ginkgo.By("Checking one workload is created", func() {
			workloadList := &kueue.WorkloadList{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.List(ctx, workloadList, client.InNamespace(ns.Name))).To(gomega.Succeed())
				g.Expect(workloadList.Items).NotTo(gomega.BeEmpty(), "Expected at least one workload in namespace")
				hasAdmittedWorkload := false
				for _, wl := range workloadList.Items {
					if workload.IsAdmitted(&wl) || workload.IsFinished(&wl) {
						hasAdmittedWorkload = true
						break
					}
				}
				g.Expect(hasAdmittedWorkload).To(gomega.BeTrue(), "Expected admitted workload")
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsgObjList("No admitted workload found in namespace", workloadList))
		})

		createdRayJob := &rayv1.RayJob{}
		ginkgo.By("Waiting for the RayJob cluster become ready", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rayJob), createdRayJob)).To(gomega.Succeed())
				g.Expect(createdRayJob.Spec.Suspend).To(gomega.BeFalse())
				g.Expect(createdRayJob.Status.JobDeploymentStatus).To(gomega.Equal(rayv1.JobDeploymentStatusRunning))
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("RayJob cluster did not become ready", createdRayJob))
		})
		rayClusterKey := client.ObjectKey{Namespace: createdRayJob.Namespace, Name: createdRayJob.Status.RayClusterName}

		// The Ray autoscaler can scale workers past minReplicas before the RayJob
		// transitions to JobDeploymentStatusRunning, so the initial pod and worker
		// counts are lower bounds rather than exact values (see issue #11582).
		ginkgo.By("Waiting for at least 3 pods in rayjob namespace", func() {
			// at least head + worker + submitter job
			podList := &corev1.PodList{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.List(ctx, podList, client.InNamespace(ns.Name))).To(gomega.Succeed())
				g.Expect(len(podList.Items)).To(gomega.BeNumerically(">=", 3), "Expected at least 3 pods in rayjob namespace")
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Waiting for at least 1 worker pod", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				workerPods, err := e2e.GetRayClusterWorkerPods(ctx, k8sClient, rayClusterKey, corev1.PodRunning)
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(workerPods).ToNot(gomega.BeEmpty(), "Expected at least 1 running worker Pod")
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed(), "Expected at least 1 worker pod")
		})

		ginkgo.By("Waiting for exactly 1 non-finished admitted workload", func() {
			workloadList := &kueue.WorkloadList{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.List(ctx, workloadList, client.InNamespace(ns.Name))).To(gomega.Succeed())
				activeWorkloads := behavioral.FindNonFinishedWorkloads(workloadList.Items)
				g.Expect(activeWorkloads).To(gomega.HaveLen(1), "Expected exactly 1 non-finished workload")
				g.Expect(workload.IsAdmitted(&activeWorkloads[0])).To(gomega.BeTrue(), "Expected admitted workload")
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Waiting for second scale-up to 5 workers due to high parallelism tasks", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				workerPods, err := e2e.GetRayClusterWorkerPods(ctx, k8sClient, rayClusterKey, corev1.PodRunning)
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(workerPods).To(gomega.HaveLen(5), "Expected exactly 5 running worker Pods after second scale-up")
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), "Did not scale up to 5 worker pods")
		})

		ginkgo.By("Waiting for at least 3 total workloads due to multiple scale-ups", func() {
			// Use >= 3 since multiple scale-up events should create additional workload slices.
			workloadList := &kueue.WorkloadList{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.List(ctx, workloadList, client.InNamespace(ns.Name))).To(gomega.Succeed())
				g.Expect(len(workloadList.Items)).To(gomega.BeNumerically(">=", 3), "Expected at least 3 workloads due to multiple scale-ups")
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsgObjList("Did not observe >=3 workloads from multiple scale-ups", workloadList))
		})

		ginkgo.By("Waiting for the RayJob to finish", func() {
			createdRayJob := &rayv1.RayJob{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rayJob), createdRayJob)).To(gomega.Succeed())
				g.Expect(createdRayJob.Status.JobDeploymentStatus).To(gomega.Equal(rayv1.JobDeploymentStatusComplete))
				g.Expect(createdRayJob.Status.JobStatus).To(gomega.Equal(rayv1.JobStatusSucceeded))
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("RayJob did not finish successfully", createdRayJob))
		})
	})

	ginkgo.It("Should account for the SidecarMode submitter in the head PodSet quota", ginkgo.Label("shard:kuberay-b"), func() {
		kuberayTestImage := e2e.GetKuberayTestImage()

		rayJob := testingrayjob.MakeJob("rayjob-sidecar", ns.Name).
			Queue(localQueueName).
			WithSubmissionMode(rayv1.SidecarMode).
			Entrypoint(`python -c "import ray; ray.init(); print(ray.cluster_resources())"`).
			RequestAndLimit(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RayStartParam(rayv1.HeadNode, "object-store-memory", objectStoreMemory).
			RequestAndLimit(rayv1.WorkerNode, corev1.ResourceCPU, "400m").
			RayStartParam(rayv1.WorkerNode, "object-store-memory", objectStoreMemory).
			TerminationGracePeriod(1).
			Image(rayv1.HeadNode, kuberayTestImage).
			Image(rayv1.WorkerNode, kuberayTestImage).Obj()

		ginkgo.By("Creating the rayJob", func() {
			gomega.Expect(k8sClient.Create(ctx, rayJob)).Should(gomega.Succeed())
		})

		// In SidecarMode KubeRay injects the job submitter as a container in the
		// head Pod, so Kueue must account for it on the head PodSet.
		createdWorkload := &kueue.Workload{}
		var kueueSubmitterRequests corev1.ResourceList
		ginkgo.By("Checking the workload is admitted and its head PodSet includes the submitter", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				workloadList := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, workloadList, client.InNamespace(ns.Name))).To(gomega.Succeed())
				active := behavioral.FindNonFinishedWorkloads(workloadList.Items)
				g.Expect(active).To(gomega.HaveLen(1), "expected exactly one non-finished workload")
				g.Expect(workload.IsAdmitted(&active[0])).To(gomega.BeTrue(), "workload should be admitted")
				*createdWorkload = active[0]
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

			headPodSet := utilpodset.FindPodSetByName(createdWorkload.Spec.PodSets, kueue.NewPodSetReference("head"))
			gomega.Expect(headPodSet).NotTo(gomega.BeNil(), "workload should have a head PodSet")

			submitter := findContainer(headPodSet.Template.Spec.Containers, "ray-job-submitter")
			gomega.Expect(submitter).NotTo(gomega.BeNil(), "head PodSet should include the submitter sidecar container")
			kueueSubmitterRequests = submitter.Resources.Requests
		})

		// Drift check: the resources Kueue accounted for must match the submitter
		// container KubeRay actually injects into the head Pod.
		ginkgo.By("Checking the accounted submitter resources match the real head Pod", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdRayJob := &rayv1.RayJob{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rayJob), createdRayJob)).To(gomega.Succeed())
				headPod, err := e2e.GetRayClusterHeadPod(ctx, k8sClient, client.ObjectKey{
					Namespace: ns.Name,
					Name:      createdRayJob.Status.RayClusterName,
				})
				g.Expect(err).NotTo(gomega.HaveOccurred())
				submitter := findContainer(headPod.Spec.Containers, "ray-job-submitter")
				g.Expect(submitter).NotTo(gomega.BeNil(), "KubeRay should inject the submitter container into the head Pod")
				g.Expect(kueueSubmitterRequests.Cpu().Cmp(*submitter.Resources.Requests.Cpu())).To(gomega.Equal(0),
					"Kueue's accounted submitter CPU should match the head Pod's")
				g.Expect(kueueSubmitterRequests.Memory().Cmp(*submitter.Resources.Requests.Memory())).To(gomega.Equal(0),
					"Kueue's accounted submitter memory should match the head Pod's")
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should run a RayCluster on worker if admitted", ginkgo.Label("shard:kuberay-a"), func() {
		kuberayTestImage := e2e.GetKuberayTestImage()

		raycluster := testingraycluster.MakeCluster("raycluster1", ns.Name).
			Suspend(true).
			Queue(localQueueName).
			RequestAndLimit(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RayStartParam(rayv1.HeadNode, "object-store-memory", objectStoreMemory).
			RequestAndLimit(rayv1.WorkerNode, corev1.ResourceCPU, "400m").
			RayStartParam(rayv1.WorkerNode, "object-store-memory", objectStoreMemory).
			Image(rayv1.HeadNode, kuberayTestImage, []string{}).
			Image(rayv1.WorkerNode, kuberayTestImage, []string{}).
			TerminationGracePeriod(1).
			Obj()

		ginkgo.By("Creating the RayCluster", func() {
			gomega.Expect(k8sClient.Create(ctx, raycluster)).Should(gomega.Succeed())
		})

		wlLookupKey := types.NamespacedName{Name: workloadraycluster.GetWorkloadNameForRayCluster(raycluster.Name, raycluster.UID), Namespace: ns.Name}
		createdWorkload := &kueue.Workload{}
		ginkgo.By("Checking workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking workload is admitted", func() {
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, createdWorkload)
		})

		ginkgo.By("Checking the RayCluster is ready", func() {
			createdRayCluster := &rayv1.RayCluster{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(raycluster), createdRayCluster)).To(gomega.Succeed())
				g.Expect(createdRayCluster.Status.DesiredWorkerReplicas).To(gomega.Equal(int32(1)))
				g.Expect(createdRayCluster.Status.ReadyWorkerReplicas).To(gomega.Equal(int32(1)))
				g.Expect(createdRayCluster.Status.AvailableWorkerReplicas).To(gomega.Equal(int32(1)))
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("RayCluster did not become ready", createdRayCluster))
		})
	})

	ginkgo.It("Should release quota when a partial scale-up RayCluster shrinks below its minimum", ginkgo.Label("shard:kuberay-a"), func() {
		ginkgo.By("Limiting the queue so another Pod cannot fit before scale-down", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
				behavioral.SetResourceNominalQuota(cq, corev1.ResourceCPU, "3")
				g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		kuberayTestImage := e2e.GetKuberayTestImage()
		rayCluster := testingraycluster.MakeCluster("raycluster-scale-down", ns.Name).
			Suspend(true).
			Queue(localQueueName).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			FirstWorkerGroupReplicas(4, 1, 4).
			RequestAndLimit(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RequestAndLimit(rayv1.WorkerNode, corev1.ResourceCPU, "400m").
			RayStartParam(rayv1.HeadNode, "object-store-memory", objectStoreMemory).
			RayStartParam(rayv1.WorkerNode, "object-store-memory", objectStoreMemory).
			Image(rayv1.HeadNode, kuberayTestImage, []string{}).
			Image(rayv1.WorkerNode, kuberayTestImage, []string{}).
			TerminationGracePeriod(1).
			Obj()
		gomega.Expect(k8sClient.Create(ctx, rayCluster)).To(gomega.Succeed())
		initialSlice := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, initialSlice, "workers-group-0", 4)
		gomega.Expect(initialSlice.Spec.PodSets[1].MinCount).To(gomega.Equal(new(int32(4))))
		initialUID := initialSlice.UID

		ginkgo.By("Waiting for all four workers to run", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				pods, err := e2e.GetRayClusterWorkerPods(ctx, k8sClient, client.ObjectKeyFromObject(rayCluster), corev1.PodRunning)
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(pods).To(gomega.HaveLen(4))
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Creating a Pod that must wait for one CPU of quota")
		waitingPod := testingpod.MakePod("waiting", ns.Name).
			Queue(localQueueName).
			Request(corev1.ResourceCPU, "1").
			Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
			TerminationGracePeriod(1).
			Obj()
		gomega.Expect(k8sClient.Create(ctx, waitingPod)).To(gomega.Succeed())
		waitingKey := client.ObjectKey{Namespace: ns.Name, Name: podcontroller.GetWorkloadNameForPod(waitingPod.Name, waitingPod.UID)}
		behavioral.ExpectWorkloadsToBePendingByKeys(ctx, k8sClient, waitingKey)

		ginkgo.By("Patching the RayCluster from four workers to one")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rayCluster), rayCluster)).To(gomega.Succeed())
			before := rayCluster.DeepCopy()
			rayCluster.Spec.WorkerGroupSpecs[0].Replicas = new(int32(1))
			g.Expect(k8sClient.Patch(ctx, rayCluster, client.MergeFrom(before))).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Updating the existing slice's count and minimum together")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(initialSlice), initialSlice)).To(gomega.Succeed())
			g.Expect(initialSlice.UID).To(gomega.Equal(initialUID))
			g.Expect(workload.IsAdmitted(initialSlice)).To(gomega.BeTrue())
			g.Expect(initialSlice.Spec.PodSets[1].Count).To(gomega.Equal(int32(1)))
			g.Expect(initialSlice.Spec.PodSets[1].MinCount).To(gomega.Equal(new(int32(1))))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Admitting and running the waiting Pod using the released quota")
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, waitingKey)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(waitingPod), waitingPod)).To(gomega.Succeed())
			g.Expect(waitingPod.Status.Phase).To(gomega.Equal(corev1.PodRunning))
			pods, err := e2e.GetRayClusterWorkerPods(ctx, k8sClient, client.ObjectKeyFromObject(rayCluster), corev1.PodRunning)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(pods).To(gomega.HaveLen(1))
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Accounting for one head, one worker, and the admitted waiting Pod", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
				g.Expect(cq.Status.FlavorsUsage).To(gomega.HaveLen(1))
				g.Expect(cq.Status.FlavorsUsage[0].Resources).NotTo(gomega.BeEmpty())
				cpuUsage := cq.Status.FlavorsUsage[0].Resources[0]
				g.Expect(cpuUsage.Name).To(gomega.Equal(corev1.ResourceCPU))
				g.Expect(cpuUsage.Total).To(gomega.Equal(resource.MustParse("2400m")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should account for the autoscaler sidecar in the head PodSet quota when in-tree autoscaling is enabled", ginkgo.Label("shard:kuberay-b"), func() {
		kuberayTestImage := e2e.GetKuberayTestImage()

		raycluster := testingraycluster.MakeCluster("raycluster-autoscaling", ns.Name).
			Suspend(true).
			Queue(localQueueName).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			WithEnableAutoscaling(new(true)).
			RequestAndLimit(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RayStartParam(rayv1.HeadNode, "object-store-memory", objectStoreMemory).
			RequestAndLimit(rayv1.WorkerNode, corev1.ResourceCPU, "400m").
			RayStartParam(rayv1.WorkerNode, "object-store-memory", objectStoreMemory).
			Image(rayv1.HeadNode, kuberayTestImage, []string{}).
			Image(rayv1.WorkerNode, kuberayTestImage, []string{}).
			TerminationGracePeriod(1).
			Obj()

		ginkgo.By("Creating the RayCluster", func() {
			gomega.Expect(k8sClient.Create(ctx, raycluster)).Should(gomega.Succeed())
		})

		// Elastic (workload-slice) jobs name their Workload with a generation
		// suffix, so look it up by listing the namespace rather than computing
		// the name.
		createdWorkload := &kueue.Workload{}
		ginkgo.By("Checking the workload is created and admitted", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				workloadList := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, workloadList, client.InNamespace(ns.Name))).To(gomega.Succeed())
				active := behavioral.FindNonFinishedWorkloads(workloadList.Items)
				g.Expect(active).To(gomega.HaveLen(1), "expected exactly one non-finished workload")
				g.Expect(workload.IsAdmitted(&active[0])).To(gomega.BeTrue(), "workload should be admitted")
				*createdWorkload = active[0]
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		// Kueue's view: the head PodSet must include the autoscaler sidecar that
		// KubeRay injects, otherwise its resources are not counted against quota.
		var kueueAutoscalerRequests corev1.ResourceList
		ginkgo.By("Checking the head PodSet includes the autoscaler sidecar container", func() {
			var headPodSet *kueue.PodSet
			for i := range createdWorkload.Spec.PodSets {
				if createdWorkload.Spec.PodSets[i].Name == "head" {
					headPodSet = &createdWorkload.Spec.PodSets[i]
					break
				}
			}
			gomega.Expect(headPodSet).NotTo(gomega.BeNil(), "workload should have a head PodSet")

			var autoscaler *corev1.Container
			for i := range headPodSet.Template.Spec.Containers {
				if headPodSet.Template.Spec.Containers[i].Name == "autoscaler" {
					autoscaler = &headPodSet.Template.Spec.Containers[i]
					break
				}
			}
			gomega.Expect(autoscaler).NotTo(gomega.BeNil(), "head PodSet should include the autoscaler sidecar container")
			kueueAutoscalerRequests = autoscaler.Resources.Requests
		})

		// Drift check: the resources Kueue accounted for must match the autoscaler
		// container that KubeRay actually injects into the head Pod.
		ginkgo.By("Checking the accounted autoscaler resources match the real head Pod", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				headPod, err := e2e.GetRayClusterHeadPod(ctx, k8sClient, client.ObjectKeyFromObject(raycluster))
				g.Expect(err).NotTo(gomega.HaveOccurred())
				var autoscaler *corev1.Container
				for i := range headPod.Spec.Containers {
					if headPod.Spec.Containers[i].Name == "autoscaler" {
						autoscaler = &headPod.Spec.Containers[i]
						break
					}
				}
				g.Expect(autoscaler).NotTo(gomega.BeNil(), "KubeRay should inject an autoscaler container into the head Pod")
				g.Expect(kueueAutoscalerRequests.Cpu().Cmp(*autoscaler.Resources.Requests.Cpu())).To(gomega.Equal(0),
					"Kueue's accounted autoscaler CPU should match the head Pod's")
				g.Expect(kueueAutoscalerRequests.Memory().Cmp(*autoscaler.Resources.Requests.Memory())).To(gomega.Equal(0),
					"Kueue's accounted autoscaler memory should match the head Pod's")
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should run a RayService if admitted", ginkgo.Label("shard:kuberay-a"), func() {
		kuberayTestImage := e2e.GetKuberayTestImage()

		// Create ConfigMap with a simple Ray Serve application
		configMap := &corev1.ConfigMap{
			Name:      "rayservice-hello",
			Namespace: ns.Name,
			Data: map[string]string{
				"hello_serve.py": `from ray import serve

@serve.deployment
class HelloWorld:
    def __call__(self, request):
        return "Hello, World!"

app = HelloWorld.bind()`,
			},
		}

		// serveConfigV2 configuration for the simple serve app
		serveConfigV2 := `applications:
  - name: hello_app
    import_path: hello_serve:app
    route_prefix: /
    deployments:
      - name: HelloWorld
        num_replicas: 1
        max_replicas_per_node: 1
        ray_actor_options:
          num_cpus: 0.2`

		volumes := []corev1.Volume{
			{
				Name: "code-sample",
				ConfigMap: &corev1.ConfigMapVolumeSource{
					Name: "rayservice-hello",
					Items: []corev1.KeyToPath{
						{
							Key:  "hello_serve.py",
							Path: "hello_serve.py",
						},
					},
				},
			},
		}
		volumeMounts := []corev1.VolumeMount{
			{
				Name:      "code-sample",
				MountPath: "/home/ray/samples",
			},
		}
		env := []corev1.EnvVar{
			{
				Name:  "PYTHONPATH",
				Value: "/home/ray/samples:$PYTHONPATH",
			},
		}

		rayService := testingrayservice.MakeService("rayservice-hello", ns.Name).
			Suspend(true).
			Queue(localQueueName).
			UpgradeStrategy(rayv1.RayServiceUpgradeNone).
			RequestAndLimit(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RequestAndLimit(rayv1.WorkerNode, corev1.ResourceCPU, "600m").
			Image(rayv1.HeadNode, kuberayTestImage).
			Image(rayv1.WorkerNode, kuberayTestImage).
			RayStartParam(rayv1.HeadNode, "object-store-memory", objectStoreMemory).
			WithServeConfigV2(serveConfigV2).
			Env(rayv1.HeadNode, env).
			Env(rayv1.WorkerNode, env).
			Volumes(rayv1.HeadNode, volumes).
			Volumes(rayv1.WorkerNode, volumes).
			VolumeMounts(rayv1.HeadNode, volumeMounts).
			VolumeMounts(rayv1.WorkerNode, volumeMounts).
			TerminationGracePeriod(1).
			Obj()

		ginkgo.By("Creating the ConfigMap", func() {
			gomega.Expect(k8sClient.Create(ctx, configMap)).Should(gomega.Succeed())
		})

		ginkgo.By("Creating the RayService", func() {
			gomega.Expect(k8sClient.Create(ctx, rayService)).Should(gomega.Succeed())
		})

		wlLookupKey := types.NamespacedName{Name: workloadrayservice.GetWorkloadNameForRayService(rayService.Name, rayService.UID), Namespace: ns.Name}
		createdWorkload := &kueue.Workload{}
		ginkgo.By("Checking workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking workload is admitted", func() {
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, createdWorkload)
		})

		ginkgo.By("Waiting for the RayService to be ready to serve traffic", func() {
			waitForRayServiceReadyToServe(rayService)
		})

		ginkgo.By("Verifying the RayService responds to HTTP requests via the serve service", func() {
			clientPod := startServeClientPod(ns.Name)
			cmd := rayServeCurlCmd(rayService.Name, "")
			stdout, stderr, err := e2e.KExecute(ctx, cfg, restClient, ns.Name, clientPod.Name, clientPod.Spec.Containers[0].Name, cmd)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "stderr: %s", string(stderr))
			gomega.Expect(string(stdout)).To(gomega.ContainSubstring("Hello, World!"))
		})
	})

	ginkgo.It("Should run the Redis cleanup Job when a GCS fault-tolerant RayService is deleted", ginkgo.Label("shard:kuberay-a"), func() {
		kuberayTestImage := e2e.GetKuberayTestImage()

		// Deploy an in-cluster Redis backing the RayCluster's GCS fault tolerance.
		redisLabels := map[string]string{"app": "redis-gcs-ft"}
		redisDeployment := &appsv1.Deployment{
			Name: "redis", Namespace: ns.Name,
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: redisLabels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: redisLabels},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name:            "redis",
							Image:           e2e.GetRedisTestImage(),
							ImagePullPolicy: corev1.PullIfNotPresent,
							Ports:           []corev1.ContainerPort{{ContainerPort: 6379}},
						}},
					},
				},
			},
		}
		redisService := &corev1.Service{
			Name: "redis", Namespace: ns.Name,
			Spec: corev1.ServiceSpec{
				Selector: redisLabels,
				Ports:    []corev1.ServicePort{{Port: 6379}},
			},
		}
		ginkgo.By("Deploying Redis", func() {
			gomega.Expect(k8sClient.Create(ctx, redisDeployment)).To(gomega.Succeed())
			gomega.Expect(k8sClient.Create(ctx, redisService)).To(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(redisDeployment), redisDeployment)).To(gomega.Succeed())
				g.Expect(redisDeployment.Status.ReadyReplicas).To(gomega.Equal(int32(1)))
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		rayService := testingrayservice.MakeService("rayservice-gcs-ft", ns.Name).
			Suspend(true).
			Queue(localQueueName).
			UpgradeStrategy(rayv1.RayServiceUpgradeNone).
			GCSFaultTolerance("redis:6379").
			RequestAndLimit(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RequestAndLimit(rayv1.WorkerNode, corev1.ResourceCPU, "600m").
			Image(rayv1.HeadNode, kuberayTestImage).
			Image(rayv1.WorkerNode, kuberayTestImage).
			RayStartParam(rayv1.HeadNode, "object-store-memory", objectStoreMemory).
			TerminationGracePeriod(1).
			Obj()

		ginkgo.By("Creating the RayService", func() {
			gomega.Expect(k8sClient.Create(ctx, rayService)).To(gomega.Succeed())
		})

		wlLookupKey := types.NamespacedName{Name: workloadrayservice.GetWorkloadNameForRayService(rayService.Name, rayService.UID), Namespace: ns.Name}
		createdWorkload := &kueue.Workload{}
		ginkgo.By("Checking the workload is created and admitted", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, createdWorkload)
		})

		ginkgo.By("Waiting for the RayCluster to be provisioned with the GCS cleanup finalizer", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				clusters := &rayv1.RayClusterList{}
				g.Expect(k8sClient.List(ctx, clusters, client.InNamespace(ns.Name))).To(gomega.Succeed())
				g.Expect(clusters.Items).To(gomega.HaveLen(1))
				g.Expect(clusters.Items[0].Finalizers).To(gomega.ContainElement("ray.io/gcs-ft-redis-cleanup-finalizer"))
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		// redisDBSize returns the number of keys in the Redis backing store by running
		// redis-cli in the Redis pod.
		redisDBSize := func(g gomega.Gomega) int {
			ginkgo.GinkgoHelper()
			pods := &corev1.PodList{}
			g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), client.MatchingLabels{"app": "redis-gcs-ft"})).To(gomega.Succeed())
			g.Expect(pods.Items).To(gomega.HaveLen(1))
			out, _, err := e2e.KExecute(ctx, cfg, restClient, ns.Name, pods.Items[0].Name, "redis", []string{"redis-cli", "DBSIZE"})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			size, err := strconv.Atoi(strings.TrimSpace(string(out)))
			g.Expect(err).NotTo(gomega.HaveOccurred())
			return size
		}

		ginkgo.By("Checking GCS fault tolerance populated Redis", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(redisDBSize(g)).To(gomega.BeNumerically(">", 0))
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Deleting the RayService", func() {
			gomega.Expect(k8sClient.Delete(ctx, rayService)).To(gomega.Succeed())
		})

		ginkgo.By("Verifying that the RayService is actually deleted", func() {
			behavioral.ExpectObjectToBeDeletedWithTimeout(ctx, k8sClient, rayService, false, behavioral.LongTimeout)
		})

		// Deferred finalization keeps the parent Workload admitted while KubeRay's Redis
		// cleanup Job runs, so the Job purges the RayCluster's GCS metadata namespace.
		// Without it the cleanup Job is gated forever and these keys leak until KubeRay's
		// ~300s safety timeout force-removes the finalizer.
		ginkgo.By("Checking Redis is cleaned up after the RayService is deleted", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(redisDBSize(g)).To(gomega.Equal(0))
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should run a rayservice with InTreeAutoscaling", ginkgo.Label("shard:kuberay-b"), func() {
		kuberayTestImage := e2e.GetKuberayTestImage()

		// Create ConfigMap with a Ray Serve application that supports a delay parameter
		configMap := &corev1.ConfigMap{
			Name:      "rayservice-autoscale",
			Namespace: ns.Name,
			Data: map[string]string{
				"hello_serve.py": `import asyncio
from ray import serve

@serve.deployment
class HelloWorld:
    async def __call__(self, request):
        delay = request.query_params.get("delay", "0")
        if float(delay) > 0:
            await asyncio.sleep(float(delay))
        return "Hello, World!"

app = HelloWorld.bind()`,
			},
		}

		// serveConfigV2 configuration for the simple serve app
		serveConfigV2 := `applications:
  - name: hello_app
    import_path: hello_serve:app
    route_prefix: /
    deployments:
      - name: HelloWorld
        autoscaling_config:
          min_replicas: 0
          max_replicas: 5
          target_ongoing_requests: 1
          upscaling_factor: 1.0
          upscale_delay_s: 2
          downscale_delay_s: 2
        max_replicas_per_node: 1
        ray_actor_options:
          num_cpus: 0.2`

		volumes := []corev1.Volume{
			{
				Name: "code-sample",
				ConfigMap: &corev1.ConfigMapVolumeSource{
					Name: "rayservice-autoscale",
					Items: []corev1.KeyToPath{
						{
							Key:  "hello_serve.py",
							Path: "hello_serve.py",
						},
					},
				},
			},
		}
		volumeMounts := []corev1.VolumeMount{
			{
				Name:      "code-sample",
				MountPath: "/home/ray/samples",
			},
		}
		env := []corev1.EnvVar{
			{
				Name:  "PYTHONPATH",
				Value: "/home/ray/samples:$PYTHONPATH",
			},
		}

		rayService := testingrayservice.MakeService("rayservice-autoscale", ns.Name).
			Suspend(true).
			Queue(localQueueName).
			RequestAndLimit(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RequestAndLimit(rayv1.WorkerNode, corev1.ResourceCPU, "400m").
			Image(rayv1.HeadNode, kuberayTestImage).
			Image(rayv1.WorkerNode, kuberayTestImage).
			RayStartParam(rayv1.HeadNode, "object-store-memory", objectStoreMemory).
			WithServeConfigV2(serveConfigV2).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			EnableInTreeAutoscaling().
			Env(rayv1.HeadNode, env).
			Env(rayv1.WorkerNode, env).
			Volumes(rayv1.HeadNode, volumes).
			Volumes(rayv1.WorkerNode, volumes).
			VolumeMounts(rayv1.HeadNode, volumeMounts).
			VolumeMounts(rayv1.WorkerNode, volumeMounts).
			TerminationGracePeriod(1).
			Obj()

		ginkgo.By("Creating the ConfigMap", func() {
			gomega.Expect(k8sClient.Create(ctx, configMap)).Should(gomega.Succeed())
		})

		ginkgo.By("Creating the RayService", func() {
			gomega.Expect(k8sClient.Create(ctx, rayService)).Should(gomega.Succeed())
		})

		ginkgo.By("Checking one non-finished workload is created and admitted", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				workloadList := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, workloadList, client.InNamespace(ns.Name))).To(gomega.Succeed())
				var activeWorkloads []kueue.Workload
				for i := range workloadList.Items {
					if !workload.IsFinished(&workloadList.Items[i]) {
						activeWorkloads = append(activeWorkloads, workloadList.Items[i])
					}
				}
				g.Expect(activeWorkloads).To(gomega.HaveLen(1), "Expected exactly 1 non-finished workload")
				g.Expect(workload.IsAdmitted(&activeWorkloads[0])).To(gomega.BeTrue(), "Expected admitted workload")
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		var rayClusterKey client.ObjectKey
		ginkgo.By("Waiting for the RayService to be ready to serve traffic", func() {
			createdRayService := waitForRayServiceReadyToServe(rayService)
			rayClusterKey = client.ObjectKey{
				Namespace: createdRayService.Namespace,
				Name:      createdRayService.Status.ActiveServiceStatus.RayClusterName,
			}
		})

		clientPod := startServeClientPod(ns.Name)
		ginkgo.By("Verifying the RayService responds to HTTP requests via the serve service", func() {
			cmd := rayServeCurlCmd(rayService.Name, "")
			stdout, stderr, err := e2e.KExecute(ctx, cfg, restClient, ns.Name, clientPod.Name, clientPod.Spec.Containers[0].Name, cmd)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "stderr: %s", string(stderr))
			gomega.Expect(string(stdout)).To(gomega.ContainSubstring("Hello, World!"))
		})

		ginkgo.By("Waiting for worker count to be zero due to autoscaling", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				runningWorkers, err := e2e.GetRayClusterWorkerPods(ctx, k8sClient, rayClusterKey, corev1.PodRunning)
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(runningWorkers).To(gomega.BeEmpty(), "Expected 0 running worker pod before sending load")
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Sending concurrent requests to trigger autoscaling", func() {
			// Send many concurrent slow requests so ongoing request count exceeds
			// the target_ongoing_requests=1 threshold, triggering Ray Serve autoscaling.
			// With max_replicas_per_node=1, new serve replicas require new Ray worker
			// nodes, which triggers the RayCluster autoscaler to add workers.
			cmd := rayServeCurlCmd(rayService.Name, "?delay=10")
			loadCtx, cancelLoad := context.WithCancel(ctx)
			var wg sync.WaitGroup
			for range 10 {
				wg.Go(func() {
					// Each exec blocks until its slow request completes; errors are
					// ignored — the assertion below observes the resulting scale-up.
					_, _, _ = e2e.KExecute(loadCtx, cfg, restClient, ns.Name, clientPod.Name, clientPod.Spec.Containers[0].Name, cmd)
				})
			}
			ginkgo.DeferCleanup(func() {
				cancelLoad()
				wg.Wait()
			})
		})

		ginkgo.By("Waiting for worker count to increase due to autoscaling", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				runningWorkers, err := e2e.GetRayClusterWorkerPods(ctx, k8sClient, rayClusterKey, corev1.PodRunning)
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(len(runningWorkers)).To(gomega.BeNumerically(">", 1),
					fmt.Sprintf("Expected more than %d running worker pods after autoscaling", 1))
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should gate a zero-downtime upgrade's pending RayCluster on queue quota", ginkgo.Label("shard:kuberay-a"), ginkgo.Serial, func() {
		kuberayTestImage := e2e.GetKuberayTestImage()

		countElasticGatedPods := func(g gomega.Gomega) int {
			podList := &corev1.PodList{}
			g.Expect(k8sClient.List(ctx, podList, client.InNamespace(ns.Name))).To(gomega.Succeed())
			gated := 0
			for i := range podList.Items {
				if utilpod.HasGate(&podList.Items[i], kueue.ElasticJobSchedulingGate) {
					gated++
				}
			}
			return gated
		}

		configMap := &corev1.ConfigMap{
			Name:      "rayservice-upgrade-gate",
			Namespace: ns.Name,
			Data: map[string]string{
				"hello_serve.py": `from ray import serve

@serve.deployment
class HelloWorld:
    def __call__(self, request):
        return "Hello, World!"

app = HelloWorld.bind()`,
			},
		}

		serveConfigV2 := `applications:
  - name: hello_app
    import_path: hello_serve:app
    route_prefix: /
    deployments:
      - name: HelloWorld
        num_replicas: 1
        max_replicas_per_node: 1
        ray_actor_options:
          num_cpus: 0.2`

		volumes := []corev1.Volume{
			{
				Name: "code-sample",
				ConfigMap: &corev1.ConfigMapVolumeSource{
					Name:  configMap.Name,
					Items: []corev1.KeyToPath{{Key: "hello_serve.py", Path: "hello_serve.py"}},
				},
			},
		}
		volumeMounts := []corev1.VolumeMount{{Name: "code-sample", MountPath: "/home/ray/samples"}}
		env := []corev1.EnvVar{{Name: "PYTHONPATH", Value: "/home/ray/samples:$PYTHONPATH"}}

		ginkgo.By("Limiting quota to fit one RayCluster but not the upgrade overlap", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				updatedCq := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), updatedCq)).To(gomega.Succeed())
				updatedCq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("3")
				g.Expect(k8sClient.Update(ctx, updatedCq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		rayService := testingrayservice.MakeService("rayservice-upgrade-gate", ns.Name).
			Suspend(true).
			Queue(localQueueName).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			RequestAndLimit(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RequestAndLimit(rayv1.WorkerNode, corev1.ResourceCPU, "1").
			Image(rayv1.HeadNode, kuberayTestImage).
			Image(rayv1.WorkerNode, kuberayTestImage).
			RayStartParam(rayv1.HeadNode, "object-store-memory", objectStoreMemory).
			WithServeConfigV2(serveConfigV2).
			Env(rayv1.HeadNode, env).
			Env(rayv1.WorkerNode, env).
			Volumes(rayv1.HeadNode, volumes).
			Volumes(rayv1.WorkerNode, volumes).
			VolumeMounts(rayv1.HeadNode, volumeMounts).
			VolumeMounts(rayv1.WorkerNode, volumeMounts).
			Obj()
		childRayClusters := func(g gomega.Gomega) []rayv1.RayCluster {
			rcList := &rayv1.RayClusterList{}
			options := rayctrlcommon.RayServiceRayClustersAssociationOptions(rayService).ToListOptions()
			g.Expect(k8sClient.List(ctx, rcList, options...)).To(gomega.Succeed())
			return rcList.Items
		}

		ginkgo.By("Creating the ConfigMap and RayService", func() {
			gomega.Expect(k8sClient.Create(ctx, configMap)).Should(gomega.Succeed())
			gomega.Expect(k8sClient.Create(ctx, rayService)).Should(gomega.Succeed())
		})

		var initialSlice *kueue.Workload
		ginkgo.By("Checking the initial workload is created and admitted", func() {
			initialSlice = &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
			behavioral.ExpectWorkloadsToBeAdmittedByKeysWithTimeout(ctx, k8sClient, behavioral.LongTimeout, client.ObjectKeyFromObject(initialSlice))
		})

		var initialClusterName string
		ginkgo.By("Waiting for the active RayCluster to run and the RayService to be ready", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdRayService := &rayv1.RayService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rayService), createdRayService)).To(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionTrue(createdRayService.Status.Conditions, string(rayv1.RayServiceReady))).To(gomega.BeTrue())
				rcs := childRayClusters(g)
				g.Expect(rcs).To(gomega.HaveLen(1))
				g.Expect(ptr.Deref(rcs[0].Spec.Suspend, false)).To(gomega.BeFalse())
				g.Expect(countElasticGatedPods(g)).To(gomega.Equal(0))
				initialClusterName = rcs[0].Name
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Triggering a zero-downtime upgrade by mutating the RayCluster spec", func() {
			// KubeRay treats an environment change as a zero-downtime upgrade.
			gomega.Eventually(func(g gomega.Gomega) {
				upgraded := &rayv1.RayService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rayService), upgraded)).To(gomega.Succeed())
				head := &upgraded.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.Containers[0]
				head.Env = append(head.Env, corev1.EnvVar{Name: "UPGRADE_TRIGGER", Value: "v2"})
				g.Expect(k8sClient.Update(ctx, upgraded)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Waiting for KubeRay to create the pending RayCluster with gated Pods", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				rcs := childRayClusters(g)
				g.Expect(rcs).To(gomega.HaveLen(2))
				for i := range rcs {
					g.Expect(ptr.Deref(rcs[i].Spec.Suspend, false)).To(gomega.BeFalse())
				}
				g.Expect(countElasticGatedPods(g)).To(gomega.Equal(2))
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		var upgradeSlice *kueue.Workload
		ginkgo.By("Checking the upgrade slice accounts for both clusters and stays pending", func() {
			upgradeSlice = behavioral.ExpectNewWorkloadSliceWithTimeout(ctx, k8sClient, initialSlice, behavioral.LongTimeout)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(upgradeSlice), upgradeSlice)).To(gomega.Succeed())
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(initialSlice), initialSlice)).To(gomega.Succeed())
				headPodSet := utilpodset.FindPodSetByName(upgradeSlice.Spec.PodSets, "head")
				g.Expect(headPodSet).NotTo(gomega.BeNil())
				if headPodSet == nil {
					return
				}
				g.Expect(headPodSet.Count).To(gomega.Equal(int32(2)))
				g.Expect(workload.IsAdmitted(upgradeSlice)).To(gomega.BeFalse())
				g.Expect(workload.IsAdmitted(initialSlice)).To(gomega.BeTrue())
				g.Expect(workload.IsFinished(initialSlice)).To(gomega.BeFalse())
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Verifying the pending RayCluster Pods stay gated while quota is insufficient", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				rcs := childRayClusters(g)
				g.Expect(rcs).To(gomega.HaveLen(2))
				g.Expect(countElasticGatedPods(g)).To(gomega.Equal(2))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("Adding quota so the upgrade slice fits", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				updatedCq := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), updatedCq)).To(gomega.Succeed())
				updatedCq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("10")
				g.Expect(k8sClient.Update(ctx, updatedCq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Verifying admission opens the pending RayCluster Pods' scheduling gates", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				rcs := childRayClusters(g)
				g.Expect(rcs).NotTo(gomega.BeEmpty())
				g.Expect(countElasticGatedPods(g)).To(gomega.Equal(0))
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Verifying the old RayCluster is deleted after promotion", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				rcs := childRayClusters(g)
				g.Expect(rcs).To(gomega.HaveLen(1))
				g.Expect(rcs[0].Name).NotTo(gomega.Equal(initialClusterName))
				g.Expect(countElasticGatedPods(g)).To(gomega.Equal(0))
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Verifying quota settles back to a single RayCluster's reservation", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				wlList := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, wlList, client.InNamespace(ns.Name))).To(gomega.Succeed())
				wls := behavioral.FindNonFinishedWorkloads(wlList.Items)
				g.Expect(wls).To(gomega.HaveLen(1))
				if len(wls) != 1 {
					return
				}
				g.Expect(workload.IsAdmitted(&wls[0])).To(gomega.BeTrue())
				g.Expect(wls[0].Spec.PodSets).To(gomega.HaveLen(2))
				headPodSet := utilpodset.FindPodSetByName(wls[0].Spec.PodSets, "head")
				workerPodSetName := kueue.NewPodSetReference(rayService.Spec.RayClusterSpec.WorkerGroupSpecs[0].GroupName)
				workerPodSet := utilpodset.FindPodSetByName(wls[0].Spec.PodSets, workerPodSetName)
				g.Expect(headPodSet).NotTo(gomega.BeNil())
				g.Expect(workerPodSet).NotTo(gomega.BeNil())
				if headPodSet == nil || workerPodSet == nil {
					return
				}
				g.Expect(headPodSet.Count).To(gomega.Equal(int32(1)))
				g.Expect(workerPodSet.Count).To(gomega.Equal(int32(1)))
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})
