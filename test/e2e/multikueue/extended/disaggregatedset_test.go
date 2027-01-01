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
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	workloaddisaggregatedset "sigs.k8s.io/kueue/pkg/controller/jobs/disaggregatedset"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingds "sigs.k8s.io/kueue/pkg/util/testingjobs/disaggregatedset"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/e2e"
)

type disaggregatedSetTestContext struct {
	managerNs         *corev1.Namespace
	managerLq         *kueue.LocalQueue
	multiKueueAc      *kueue.AdmissionCheck
	kubernetesClients kubernetesClientsMap
}

func registerDisaggregatedSetTests(contextProvider func() disaggregatedSetTestContext) {
	ginkgo.It("Should run, scale and roll out a DisaggregatedSet on a worker cluster", ginkgo.Label("feature:disaggregatedset"), func() {
		tc := contextProvider()

		prefill := testingds.MakeRole("prefill")
		decode := testingds.MakeRole("decode").WithLeader().Size(2)
		for _, role := range []*testingds.RoleWrapper{prefill, decode} {
			role.Image(e2e.GetAgnHostImage()).
				Args(e2e.BehaviorWaitForDeletion...).
				RequestAndLimit(corev1.ResourceCPU, "50m").
				RequestAndLimit(corev1.ResourceMemory, "50M").
				TerminationGracePeriod(1)
		}
		const podsPerSlice = 3
		ds := testingds.MakeDisaggregatedSet("ds", tc.managerNs.Name).
			Queue(tc.managerLq.Name).
			Slices(2).
			Roles(prefill, decode).
			Obj()

		ginkgo.By("Creating the DisaggregatedSet", func() {
			behavioral.MustCreate(ctx, k8sManagerClient, ds)
		})

		wlKeys := make([]types.NamespacedName, 3)
		for i := range wlKeys {
			wlKeys[i] = types.NamespacedName{
				Name:      workloaddisaggregatedset.GetWorkloadName(ds.UID, ds.Name, int32(i)),
				Namespace: ds.Namespace,
			}
		}

		admittedWorkerName := e2e.ExpectWorkloadsToBeAdmittedAndGetWorkerName(ctx, k8sManagerClient, wlKeys[0], tc.multiKueueAc.Name)
		workerClient := tc.kubernetesClients[admittedWorkerName].client

		remoteDS := &disaggregatedsetv1.DisaggregatedSet{}
		ginkgo.By("Verifying both slices run on the same worker", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				for _, key := range wlKeys[:2] {
					managerWl := &kueue.Workload{}
					g.Expect(k8sManagerClient.Get(ctx, key, managerWl)).To(gomega.Succeed())
					g.Expect(workload.ClusterName(managerWl)).To(gomega.Equal(admittedWorkerName))
				}
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadsToBeAdmittedByKeysWithTimeout(ctx, workerClient, behavioral.LongTimeout, wlKeys[:2]...)
			gomega.Eventually(func(g gomega.Gomega) {
				pods := &corev1.PodList{}
				g.Expect(workerClient.List(ctx, pods, client.InNamespace(ds.Namespace),
					client.MatchingLabels{disaggregatedsetv1.SetNameLabelKey: ds.Name})).To(gomega.Succeed())
				g.Expect(pods.Items).To(gomega.HaveLen(2 * podsPerSlice))
				for _, pod := range pods.Items {
					g.Expect(pod.Status.Phase).To(gomega.Equal(corev1.PodRunning))
				}
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(workerClient.Get(ctx, client.ObjectKeyFromObject(ds), remoteDS)).To(gomega.Succeed())
		})

		ginkgo.By("Verifying Pods on the manager cluster remain gated", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				pods := &corev1.PodList{}
				g.Expect(k8sManagerClient.List(ctx, pods, client.InNamespace(ds.Namespace),
					client.MatchingLabels{disaggregatedsetv1.SetNameLabelKey: ds.Name})).To(gomega.Succeed())
				g.Expect(pods.Items).ToNot(gomega.BeEmpty())
				for _, pod := range pods.Items {
					g.Expect(utilpod.HasGate(&pod, podconstants.SchedulingGateName)).To(gomega.BeTrue())
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Scaling down to one slice, the other slice keeps running", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(ds), ds)).To(gomega.Succeed())
				ds.Spec.Slices = new(int32(1))
				g.Expect(k8sManagerClient.Update(ctx, ds)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				pods := &corev1.PodList{}
				g.Expect(workerClient.List(ctx, pods, client.InNamespace(ds.Namespace),
					client.MatchingLabels{disaggregatedsetv1.SetNameLabelKey: ds.Name})).To(gomega.Succeed())
				g.Expect(pods.Items).To(gomega.HaveLen(podsPerSlice))
				for _, pod := range pods.Items {
					g.Expect(pod.Status.Phase).To(gomega.Equal(corev1.PodRunning))
				}
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(workerClient.Get(ctx, wlKeys[1], &kueue.Workload{})).To(utiltesting.BeNotFoundError())
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Scaling up to three slices, the new slices run on the same worker", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(ds), ds)).To(gomega.Succeed())
				ds.Spec.Slices = new(int32(3))
				g.Expect(k8sManagerClient.Update(ctx, ds)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				for _, key := range wlKeys {
					managerWl := &kueue.Workload{}
					g.Expect(k8sManagerClient.Get(ctx, key, managerWl)).To(gomega.Succeed())
					g.Expect(workload.ClusterName(managerWl)).To(gomega.Equal(admittedWorkerName))
				}
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadsToBeAdmittedByKeysWithTimeout(ctx, workerClient, behavioral.LongTimeout, wlKeys...)
			gomega.Eventually(func(g gomega.Gomega) {
				pods := &corev1.PodList{}
				g.Expect(workerClient.List(ctx, pods, client.InNamespace(ds.Namespace),
					client.MatchingLabels{disaggregatedsetv1.SetNameLabelKey: ds.Name})).To(gomega.Succeed())
				g.Expect(pods.Items).To(gomega.HaveLen(3 * podsPerSlice))
				for _, pod := range pods.Items {
					g.Expect(pod.Status.Phase).To(gomega.Equal(corev1.PodRunning))
				}
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Rolling out a changed template on the worker", func() {
			revision := corev1.EnvVar{Name: "REVISION", Value: "2"}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sManagerClient.Get(ctx, client.ObjectKeyFromObject(ds), ds)).To(gomega.Succeed())
				for i := range ds.Spec.Roles {
					lwt := &ds.Spec.Roles[i].Spec.LeaderWorkerTemplate
					lwt.WorkerTemplate.Spec.Containers[0].Env = []corev1.EnvVar{revision}
					if lwt.LeaderTemplate != nil {
						lwt.LeaderTemplate.Spec.Containers[0].Env = []corev1.EnvVar{revision}
					}
				}
				g.Expect(k8sManagerClient.Update(ctx, ds)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				pods := &corev1.PodList{}
				g.Expect(workerClient.List(ctx, pods, client.InNamespace(ds.Namespace),
					client.MatchingLabels{disaggregatedsetv1.SetNameLabelKey: ds.Name})).To(gomega.Succeed())
				g.Expect(pods.Items).To(gomega.HaveLen(3 * podsPerSlice))
				for _, pod := range pods.Items {
					g.Expect(pod.Status.Phase).To(gomega.Equal(corev1.PodRunning))
					g.Expect(pod.Spec.Containers[0].Env).To(gomega.ContainElement(revision))
				}
			}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				for _, key := range wlKeys {
					managerWl := &kueue.Workload{}
					g.Expect(k8sManagerClient.Get(ctx, key, managerWl)).To(gomega.Succeed())
					g.Expect(workload.ClusterName(managerWl)).To(gomega.Equal(admittedWorkerName))
				}
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadsToBeAdmittedByKeysWithTimeout(ctx, workerClient, behavioral.LongTimeout, wlKeys...)
			gotDS := &disaggregatedsetv1.DisaggregatedSet{}
			gomega.Expect(workerClient.Get(ctx, client.ObjectKeyFromObject(ds), gotDS)).To(gomega.Succeed())
			gomega.Expect(gotDS.UID).To(gomega.Equal(remoteDS.UID))
		})

		ginkgo.By("Deleting the DisaggregatedSet", func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sManagerClient, ds, true)
			behavioral.ExpectObjectToBeDeletedWithTimeout(ctx, workerClient, ds, false, behavioral.MediumTimeout)
		})

		ginkgo.By("Checking that all Workloads are deleted from the manager and worker clusters", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				for _, key := range wlKeys {
					g.Expect(k8sManagerClient.Get(ctx, key, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
					g.Expect(workerClient.Get(ctx, key, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
				}
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
}
