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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

// The job reconciler cancels the pending scale-up probe of a deactivated slice with a delete conditioned on the UID and resourceVersion it read.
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
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()).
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

	// holdProbeAdmission holds the scheduler's admission write of the probe until release is called.
	// held receives once the write is held, after the probe was nominated and assumed in the scheduler cache.
	holdProbeAdmission := func() (held <-chan struct{}, release func()) {
		heldCh := make(chan struct{}, 1)
		releaseCh := make(chan struct{})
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
		released := false
		release = func() {
			if !released {
				released = true
				close(releaseCh)
			}
		}
		ginkgo.DeferCleanup(release)
		return heldCh, release
	}

	// cancelProbe runs the workload slice step of the job reconciler for the job, which asks for the probe's 6 Pods.
	// It lists stale when set, as an informer cache that has not observed later writes would.
	cancelProbe := func(stale *kueue.WorkloadList) error {
		slices := &workloadslicing.Manager{Client: &jobReconcilerClient{Client: k8sClient, stale: stale}}
		_, _, err := slices.EnsureWorkloadSlices(ctx, probe.Spec.PodSets, job, batchv1.SchemeGroupVersion.WithKind("Job"))
		return err
	}

	listWorkloads := func() *kueue.WorkloadList {
		ginkgo.GinkgoHelper()
		list := &kueue.WorkloadList{}
		gomega.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
		return list
	}

	expectProbeKept := func(uid string) {
		ginkgo.GinkgoHelper()
		got := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(probe), got)).To(gomega.Succeed())
		gomega.Expect(string(got.UID)).To(gomega.Equal(uid))
		gomega.Expect(got.DeletionTimestamp).To(gomega.BeNil())
		gomega.Expect(controllerutil.ContainsFinalizer(got, kueue.ResourceInUseFinalizerName)).To(gomega.BeTrue())
	}

	// An admission lands before the job reconciler cancels the probe from a copy it read before that admission.
	// The delete is conditioned on that copy, so it fails, and the admitted probe keeps its reservation and finalizer.
	admissionWinsOverCancellation := func(useMergePatch bool) {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadRequestUseMergePatch, useMergePatch)
		held, release := holdProbeAdmission()
		behavioral.MustCreate(ctx, k8sClient, probe)
		gomega.Eventually(held, behavioral.Timeout, behavioral.Interval).Should(gomega.Receive())

		ginkgo.By("deactivating the slice, and reading the workloads before the admission of the probe lands")
		behavioral.DeactivateWorkload(ctx, k8sClient, client.ObjectKeyFromObject(slice))
		stale := listWorkloads()

		ginkgo.By("letting the admission of the probe land")
		release()
		behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, probe)

		ginkgo.By("cancelling the probe from the copy read before the admission")
		gomega.Expect(cancelProbe(stale)).To(gomega.Satisfy(apierrors.IsConflict))
		expectProbeKept(string(probe.UID))
		behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, probe)
	}

	ginkgo.It("keeps an admission that lands before the cancellation with server-side apply", func() {
		admissionWinsOverCancellation(false)
	})

	ginkgo.It("keeps an admission that lands before the cancellation with merge patch", func() {
		admissionWinsOverCancellation(true)
	})

	// The job reconciler cancels the probe while its admission write is in flight.
	// The write is conditioned on the copy the scheduler nominated, so it fails instead of reserving quota for a probe that is being deleted.
	// The scheduler then drops the probe it assumed in its cache, and the job reconciler finishes the deletion.
	cancellationWinsOverAdmission := func(useMergePatch bool) {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadRequestUseMergePatch, useMergePatch)
		held, release := holdProbeAdmission()
		behavioral.MustCreate(ctx, k8sClient, probe)
		gomega.Eventually(held, behavioral.Timeout, behavioral.Interval).Should(gomega.Receive())

		ginkgo.By("deactivating the slice and cancelling its probe while the admission of the probe is held")
		behavioral.DeactivateWorkload(ctx, k8sClient, client.ObjectKeyFromObject(slice))
		gomega.Expect(cancelProbe(nil)).To(gomega.Succeed())
		deleting := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(probe), deleting)).To(gomega.Succeed())
		gomega.Expect(deleting.DeletionTimestamp).NotTo(gomega.BeNil())
		gomega.Expect(controllerutil.ContainsFinalizer(deleting, kueue.ResourceInUseFinalizerName)).To(gomega.BeTrue())

		ginkgo.By("letting the admission write of the probe run")
		release()
		behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 0)
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(probe), deleting)).To(gomega.Succeed())
		gomega.Expect(deleting.Status.Conditions).NotTo(utiltesting.HaveConditionStatusTrue(kueue.WorkloadQuotaReserved))

		ginkgo.By("finishing the cancellation")
		gomega.Expect(cancelProbe(nil)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, probe, false)
	}

	ginkgo.It("drops an in-flight admission of a cancelled probe with server-side apply", func() {
		cancellationWinsOverAdmission(false)
	})

	ginkgo.It("drops an in-flight admission of a cancelled probe with merge patch", func() {
		cancellationWinsOverAdmission(true)
	})

	// The job reconciler cancels a probe from a copy read before the probe was deleted and created again with the same name.
	// The delete is conditioned on the UID and resourceVersion of that copy, so it does not reach the new probe.
	ginkgo.It("does not delete a probe created again with the same name", func() {
		ginkgo.By("queueing a probe that does not fit (12 CPU), and deactivating the slice")
		probe.Spec.PodSets[0].Count = 12
		recreated := probe.DeepCopy()
		behavioral.MustCreate(ctx, k8sClient, probe)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, probe)
		behavioral.DeactivateWorkload(ctx, k8sClient, client.ObjectKeyFromObject(slice))
		stale := listWorkloads()

		ginkgo.By("deleting the probe and creating it again with the same name")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(probe), probe)).To(gomega.Succeed())
			g.Expect(workload.RemoveFinalizer(ctx, k8sClient, probe)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, probe, true)
		behavioral.MustCreate(ctx, k8sClient, recreated)

		ginkgo.By("cancelling the probe from the copy read before it was created again")
		gomega.Expect(cancelProbe(stale)).To(gomega.Satisfy(apierrors.IsConflict))
		gomega.Expect(recreated.UID).NotTo(gomega.Equal(probe.UID))
		expectProbeKept(string(recreated.UID))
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
