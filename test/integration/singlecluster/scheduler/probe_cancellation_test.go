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

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	apiconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

// The job reconciler cancels the pending scale-up probe of a slice that a partial preemption asked to shrink, with a delete conditioned on the UID and resourceVersion it read.
// These specs run that step against the API server, at a fixed point relative to the scheduler's admission write of the probe.
// No job reconciler runs in this suite, so the specs call its workload slice step, and nothing else deletes the probe.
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
		// Each spec creates its own copy.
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

	// An admission lands before the job reconciler cancels the probe from a copy it read before that admission.
	// The delete is conditioned on that copy, so it fails, and the admitted probe keeps its reservation and finalizer.
	ginkgo.DescribeTable("keeps an admission that lands before the cancellation", func(useMergePatch bool) {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadRequestUseMergePatch, useMergePatch)
		heldCh := make(chan struct{}, 1)
		writtenCh := make(chan error, 1)
		releaseCh := make(chan struct{})
		// The hooks run in the scheduler's goroutines, so they compare a copy of the name rather than read probe, which the spec writes.
		probeName := probe.Name
		setFakeSubResourcePatchSpec(func(obj client.Object) (fakeClientUsage, error) {
			if wl, ok := obj.(*kueue.Workload); ok && wl.Name == probeName && workload.HasQuotaReservation(wl) {
				select {
				case heldCh <- struct{}{}:
					ginkgo.GinkgoLogr.Info("Holding the admission write of the probe until the spec releases it", "workload", klog.KObj(wl))
					<-releaseCh
				default:
				}
			}
			return fallThrough, nil
		})
		setFakeSubResourcePatchResponseHookSpec(func(obj client.Object, err error) (fakeClientUsage, error) {
			if wl, ok := obj.(*kueue.Workload); ok && wl.Name == probeName && workload.HasQuotaReservation(wl) {
				select {
				case writtenCh <- err:
				default:
				}
			}
			return fallThrough, nil
		})
		ginkgo.DeferCleanup(func() {
			select {
			case <-releaseCh:
			default:
				close(releaseCh)
			}
		})
		behavioral.MustCreate(ctx, k8sClient, probe)
		gomega.Eventually(heldCh, behavioral.Timeout, behavioral.Interval).Should(gomega.Receive())

		ginkgo.By("asking the slice to shrink to one Pod, and reading the workloads before the admission of the probe lands")
		gomega.Eventually(func(g gomega.Gomega) {
			got := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), got)).To(gomega.Succeed())
			g.Expect(got.Status.Admission).NotTo(gomega.BeNil())
			got.Status.Admission.PodSetAssignments[0].PartialPreemption = &kueue.PodSetPartialPreemptionStatus{RetainedCount: new(int32(1))}
			g.Expect(k8sClient.Status().Update(ctx, got)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		stale := &kueue.WorkloadList{}
		gomega.Expect(k8sClient.List(ctx, stale, client.InNamespace(ns.Name))).To(gomega.Succeed())

		ginkgo.By("letting the admission of the probe land")
		close(releaseCh)
		var admissionErr error
		gomega.Eventually(writtenCh, behavioral.Timeout, behavioral.Interval).Should(gomega.Receive(&admissionErr))
		gomega.Expect(admissionErr).To(gomega.Succeed())
		behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, probe)

		ginkgo.By("cancelling the probe from the copy read before the admission")
		slices := &workloadslicing.Manager{Client: &jobReconcilerClient{Client: k8sClient, stale: stale}}
		_, _, err := slices.EnsureWorkloadSlices(ctx, probe.Spec.PodSets, job, batchv1.SchemeGroupVersion.WithKind("Job"))
		gomega.Expect(err).To(gomega.Satisfy(apierrors.IsConflict))
		got := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(probe), got)).To(gomega.Succeed())
		gomega.Expect(got.UID).To(gomega.Equal(probe.UID))
		gomega.Expect(got.DeletionTimestamp).To(gomega.BeNil())
		gomega.Expect(controllerutil.ContainsFinalizer(got, kueue.ResourceInUseFinalizerName)).To(gomega.BeTrue())
		behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, probe)
	},
		ginkgo.Entry("with server-side apply", false),
		ginkgo.Entry("with merge patch", true),
	)

	// The job reconciler cancels the probe while its admission write is in flight.
	// The write is conditioned on the copy the scheduler nominated, so it fails instead of reserving quota for a probe that is being deleted.
	// The scheduler then drops the probe it assumed in its cache, and the job reconciler finishes the deletion.
	ginkgo.DescribeTable("drops an in-flight admission of a cancelled probe", func(useMergePatch bool) {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadRequestUseMergePatch, useMergePatch)
		heldCh := make(chan struct{}, 1)
		writtenCh := make(chan error, 1)
		releaseCh := make(chan struct{})
		// The hooks run in the scheduler's goroutines, so they compare a copy of the name rather than read probe, which the spec writes.
		probeName := probe.Name
		setFakeSubResourcePatchSpec(func(obj client.Object) (fakeClientUsage, error) {
			if wl, ok := obj.(*kueue.Workload); ok && wl.Name == probeName && workload.HasQuotaReservation(wl) {
				select {
				case heldCh <- struct{}{}:
					ginkgo.GinkgoLogr.Info("Holding the admission write of the probe until the spec releases it", "workload", klog.KObj(wl))
					<-releaseCh
				default:
				}
			}
			return fallThrough, nil
		})
		setFakeSubResourcePatchResponseHookSpec(func(obj client.Object, err error) (fakeClientUsage, error) {
			if wl, ok := obj.(*kueue.Workload); ok && wl.Name == probeName && workload.HasQuotaReservation(wl) {
				select {
				case writtenCh <- err:
				default:
				}
			}
			return fallThrough, nil
		})
		ginkgo.DeferCleanup(func() {
			select {
			case <-releaseCh:
			default:
				close(releaseCh)
			}
		})
		behavioral.MustCreate(ctx, k8sClient, probe)
		gomega.Eventually(heldCh, behavioral.Timeout, behavioral.Interval).Should(gomega.Receive())

		ginkgo.By("asking the slice to shrink to one Pod and cancelling its probe while the admission of the probe is held")
		gomega.Eventually(func(g gomega.Gomega) {
			got := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), got)).To(gomega.Succeed())
			g.Expect(got.Status.Admission).NotTo(gomega.BeNil())
			got.Status.Admission.PodSetAssignments[0].PartialPreemption = &kueue.PodSetPartialPreemptionStatus{RetainedCount: new(int32(1))}
			g.Expect(k8sClient.Status().Update(ctx, got)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		slices := &workloadslicing.Manager{Client: &jobReconcilerClient{Client: k8sClient}}
		_, _, err := slices.EnsureWorkloadSlices(ctx, probe.Spec.PodSets, job, batchv1.SchemeGroupVersion.WithKind("Job"))
		gomega.Expect(err).To(gomega.Succeed())
		deleting := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(probe), deleting)).To(gomega.Succeed())
		gomega.Expect(deleting.DeletionTimestamp).NotTo(gomega.BeNil())
		gomega.Expect(controllerutil.ContainsFinalizer(deleting, kueue.ResourceInUseFinalizerName)).To(gomega.BeTrue())

		ginkgo.By("letting the admission write of the probe run, which the API server refuses")
		close(releaseCh)
		var admissionErr error
		gomega.Eventually(writtenCh, behavioral.Timeout, behavioral.Interval).Should(gomega.Receive(&admissionErr))
		gomega.Expect(admissionErr).To(gomega.Satisfy(apierrors.IsConflict))
		// The slice keeps its reservation while it shrinks, so once the scheduler drops the assumed probe, the slice alone reserves quota.
		behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(probe), deleting)).To(gomega.Succeed())
		gomega.Expect(deleting.Status.Conditions).NotTo(utiltesting.HaveConditionStatusTrue(kueue.WorkloadQuotaReserved))

		ginkgo.By("finishing the cancellation")
		_, _, err = slices.EnsureWorkloadSlices(ctx, probe.Spec.PodSets, job, batchv1.SchemeGroupVersion.WithKind("Job"))
		gomega.Expect(err).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, probe, false)
	},
		ginkgo.Entry("with server-side apply", false),
		ginkgo.Entry("with merge patch", true),
	)

	// The job reconciler cancels a probe from a copy read before the probe was deleted and created again with the same name.
	// The delete is conditioned on the UID and resourceVersion of that copy, so it does not reach the new probe.
	ginkgo.It("does not delete a probe created again with the same name", func() {
		ginkgo.By("queueing a probe that does not fit (12 CPU), and asking the slice to shrink to one Pod")
		probe.Spec.PodSets[0].Count = 12
		recreated := probe.DeepCopy()
		behavioral.MustCreate(ctx, k8sClient, probe)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, probe)
		gomega.Eventually(func(g gomega.Gomega) {
			got := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), got)).To(gomega.Succeed())
			g.Expect(got.Status.Admission).NotTo(gomega.BeNil())
			got.Status.Admission.PodSetAssignments[0].PartialPreemption = &kueue.PodSetPartialPreemptionStatus{RetainedCount: new(int32(1))}
			g.Expect(k8sClient.Status().Update(ctx, got)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		stale := &kueue.WorkloadList{}
		gomega.Expect(k8sClient.List(ctx, stale, client.InNamespace(ns.Name))).To(gomega.Succeed())

		ginkgo.By("deleting the probe and creating it again with the same name")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(probe), probe)).To(gomega.Succeed())
			g.Expect(workload.RemoveFinalizer(ctx, k8sClient, probe)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, probe, true)
		behavioral.MustCreate(ctx, k8sClient, recreated)

		ginkgo.By("cancelling the probe from the copy read before it was created again")
		slices := &workloadslicing.Manager{Client: &jobReconcilerClient{Client: k8sClient, stale: stale}}
		_, _, err := slices.EnsureWorkloadSlices(ctx, probe.Spec.PodSets, job, batchv1.SchemeGroupVersion.WithKind("Job"))
		gomega.Expect(err).To(gomega.Satisfy(apierrors.IsConflict))
		gomega.Expect(recreated.UID).NotTo(gomega.Equal(probe.UID))
		got := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(recreated), got)).To(gomega.Succeed())
		gomega.Expect(got.UID).To(gomega.Equal(recreated.UID))
		gomega.Expect(got.DeletionTimestamp).To(gomega.BeNil())
		gomega.Expect(controllerutil.ContainsFinalizer(got, kueue.ResourceInUseFinalizerName)).To(gomega.BeTrue())
	})
})

// jobReconcilerClient is the client of the job reconciler's workload slice step in these specs.
// The job reconciler lists the workloads of a job through a cache index that a direct client lacks.
// List returns every workload of the namespace instead, which holds only the workloads of the job.
// When stale is set, List returns it, as an informer cache that has not observed later writes would.
type jobReconcilerClient struct {
	client.Client
	stale *kueue.WorkloadList
}

func (c *jobReconcilerClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	wls, ok := list.(*kueue.WorkloadList)
	if !ok {
		return c.Client.List(ctx, list, opts...)
	}
	if c.stale != nil {
		c.stale.DeepCopyInto(wls)
		return nil
	}
	listOpts := &client.ListOptions{}
	listOpts.ApplyOptions(opts)
	return c.Client.List(ctx, wls, client.InNamespace(listOpts.Namespace))
}
