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

package scheduler

import (
	"context"
	"sync"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	apiconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

// No job reconciler runs in this suite, so the spec calls its workload slice step, and nothing else deletes the probe.
var _ = ginkgo.Describe("Cancellation of a pending scale-up probe", func() {
	var (
		ns             *corev1.Namespace
		resourceFlavor *kueue.ResourceFlavor
		clusterQueue   *kueue.ClusterQueue
		localQueue     *kueue.LocalQueue
		job            *batchv1.Job
		slice          *kueue.Workload
		probe          *kueue.Workload
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PartialPreemption, true)
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "probe-cancel-")
		resourceFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, resourceFlavor)
		clusterQueue = utiltestingapi.MakeClusterQueue("probe-cancel").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).Resource(corev1.ResourceCPU, "10").Obj()).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)
		localQueue = utiltestingapi.MakeLocalQueue("default", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)

		// This suite serves no Job webhook, so the Job is not created; the workloads only refer to it.
		job = testingjob.MakeJob("job", ns.Name).UID("job-uid").Obj()

		ginkgo.By("admitting the slice of the job (4 CPU)")
		slice = utiltestingapi.MakeWorkload("slice", ns.Name).
			OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), job.Name, string(job.UID)).
			Finalizers(kueue.ResourceInUseFinalizerName).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Annotation(kueue.WorkloadSliceNameAnnotation, "slice").
			Annotation(apiconstants.PartialPreemptionAnnotation, "true").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).PartialPreemptionMinRetainedCount(1).Request(corev1.ResourceCPU, "1").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, slice)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, slice)

		// The probe that scales the slice up to 6 CPU fits once the slice's 4 CPU are freed.
		probe = utiltestingapi.MakeWorkload("probe", ns.Name).
			OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), job.Name, string(job.UID)).
			Finalizers(kueue.ResourceInUseFinalizerName).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Annotation(kueue.WorkloadSliceNameAnnotation, "slice").
			Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(slice))).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 6).Request(corev1.ResourceCPU, "1").Obj()).
			Obj()
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, localQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
	})

	// Without a precondition on the delete request, the admitted probe would be deleted together with its reservation.
	ginkgo.It("keeps a probe admitted between the removal of its finalizer and the delete request", func() {
		heldCh := make(chan struct{}, 1)
		releaseCh := make(chan struct{})
		release := sync.OnceFunc(func() { close(releaseCh) })
		ginkgo.DeferCleanup(release)
		// The hook runs in the scheduler's goroutines, so it compares a copy of the name rather than read probe, which the spec writes.
		probeName := probe.Name
		setFakeSubResourcePatchSpec(func(obj client.Object) (fakeClientUsage, error) {
			if wl, ok := obj.(*kueue.Workload); ok && wl.Name == probeName && workload.HasQuotaReservation(wl) {
				select {
				case heldCh <- struct{}{}:
					<-releaseCh
				default:
				}
			}
			return fallThrough, nil
		})

		ginkgo.By("holding the admission write of the probe")
		behavioral.MustCreate(ctx, k8sClient, probe)
		gomega.Eventually(heldCh, behavioral.Timeout, behavioral.Interval).Should(gomega.Receive())

		ginkgo.By("asking the slice to shrink to one Pod, which withdraws the probe")
		gomega.Eventually(func(g gomega.Gomega) {
			got := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), got)).To(gomega.Succeed())
			g.Expect(got.Status.Admission).NotTo(gomega.BeNil())
			got.Status.Admission.PodSetAssignments[0].PartialPreemption = &kueue.PodSetPartialPreemptionStatus{RetainedCount: new(int32(1))}
			g.Expect(k8sClient.Status().Update(ctx, got)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("cancelling the probe, with its admission landing right before the delete request")
		slices := &workloadslicing.Manager{Client: &jobReconcilerClient{Client: k8sClient, beforeDelete: func() {
			release()
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, probe)
		}}}
		_, _, err := slices.EnsureWorkloadSlices(ctx, probe.Spec.PodSets, job, batchv1.SchemeGroupVersion.WithKind("Job"))
		gomega.Expect(err).To(gomega.Satisfy(apierrors.IsConflict))
		got := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(probe), got)).To(gomega.Succeed())
		gomega.Expect(got.UID).To(gomega.Equal(probe.UID))
		gomega.Expect(got.DeletionTimestamp).To(gomega.BeNil())
		behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, probe)
	})
})

// jobReconcilerClient is the client of the job reconciler's workload slice step in this spec.
// The job reconciler lists the workloads of a job through a cache index that a direct client lacks.
// List returns every workload of the namespace instead, which holds only the workloads of the job.
type jobReconcilerClient struct {
	client.Client
	beforeDelete func()
}

func (c *jobReconcilerClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	listOpts := &client.ListOptions{}
	listOpts.ApplyOptions(opts)
	return c.Client.List(ctx, list, client.InNamespace(listOpts.Namespace))
}

func (c *jobReconcilerClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	c.beforeDelete()
	return c.Client.Delete(ctx, obj, opts...)
}
