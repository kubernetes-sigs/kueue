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
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

// A slice can be deactivated after the scheduler nominated its scale-up replacement, and before the admission of the replacement is written.
// The admission is conditioned only on the replacement, so it lands, and the scheduler's finish of the slice, conditioned on a copy read before the deactivation, fails.
// These specs hold the admission write at that point, and then run the job reconciler's workload slice step.
// No job reconciler runs in this suite, so the specs call that step, and they release the quota of an evicted workload as the job reconciler would.
var _ = ginkgo.Describe("Replacement admitted after the deactivation of the slice it replaces", func() {
	var (
		ns             *corev1.Namespace
		resourceFlavor *kueue.ResourceFlavor
		clusterQueue   *kueue.ClusterQueue
		localQueue     *kueue.LocalQueue
		job            *batchv1.Job
		slice          *kueue.Workload
		replacement    *kueue.Workload
	)

	ginkgo.BeforeEach(func() {
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "replacement-deactivation-")
		resourceFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, resourceFlavor)
		clusterQueue = utiltestingapi.MakeClusterQueue("replacement-deactivation").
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

		// The replacement that scales the slice up to 6 CPU fits once the slice's 4 CPU are freed.
		replacement = utiltestingapi.MakeWorkload("replacement", ns.Name).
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

	// admitAfterDeactivation holds the scheduler's admission write of the replacement, runs deactivate, and then lets the write land.
	// It returns once the replacement holds quota and the scheduler's attempt to finish the slice returned, with the error of that attempt.
	admitAfterDeactivation := func(deactivate func()) error {
		ginkgo.GinkgoHelper()
		held := make(chan struct{}, 1)
		release := make(chan struct{})
		ginkgo.DeferCleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})
		// The hooks run in the scheduler's goroutines, so they read copies of the names, not the objects that the spec writes to.
		replacementName, sliceName := replacement.Name, slice.Name
		setFakeSubResourcePatchSpec(func(obj client.Object) (fakeClientUsage, error) {
			if wl, ok := obj.(*kueue.Workload); ok && wl.Name == replacementName && workload.HasQuotaReservation(wl) {
				select {
				case held <- struct{}{}:
					<-release
				default:
				}
			}
			return fallThrough, nil
		})
		finished := make(chan error, 1)
		setFakeSubResourcePatchResponseHookSpec(func(obj client.Object, err error) (fakeClientUsage, error) {
			if wl, ok := obj.(*kueue.Workload); ok && wl.Name == sliceName && workload.IsFinished(wl) {
				select {
				case finished <- err:
				default:
				}
			}
			return fallThrough, nil
		})

		behavioral.MustCreate(ctx, k8sClient, replacement)
		gomega.Eventually(held, behavioral.Timeout, behavioral.Interval).Should(gomega.Receive())

		ginkgo.By("deactivating the slice while the admission of the replacement is held")
		deactivate()

		ginkgo.By("letting the admission of the replacement land")
		close(release)
		behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, replacement)
		var finishErr error
		gomega.Eventually(finished, behavioral.Timeout, behavioral.Interval).Should(gomega.Receive(&finishErr))
		setFakeSubResourcePatchSpec(nil)
		setFakeSubResourcePatchResponseHookSpec(nil)
		return finishErr
	}

	// runJobReconcilerStep runs the workload slice step of the job reconciler for the job, which asks for the replacement's 6 Pods.
	// It lists stale when set, as an informer cache that has not observed later writes would.
	runJobReconcilerStep := func(stale *kueue.WorkloadList) error {
		slices := &workloadslicing.Manager{Client: &jobReconcilerClient{Client: k8sClient, stale: stale}, Clock: behavioral.RealClock}
		_, _, err := slices.EnsureWorkloadSlices(ctx, replacement.Spec.PodSets, job, batchv1.SchemeGroupVersion.WithKind("Job"))
		return err
	}

	// expectDeactivatedReplacementReleasesQuota checks that the replacement took over the deactivation, and that no workload of the job holds quota afterwards.
	// The workload controller evicts the replacement with wantEvictedReason, and the spec releases its quota as the job reconciler would.
	// Reactivating the replacement then admits it again.
	expectDeactivatedReplacementReleasesQuota := func(wantEvictedReason string) {
		ginkgo.GinkgoHelper()
		ginkgo.By("running the job reconciler step, which deactivates the replacement and finishes the slice")
		// The workload controller evicts the slice concurrently, so the step is repeated, as a requeued reconcile would, until it reaches the end state.
		gotSlice := &kueue.Workload{}
		gotReplacement := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(runJobReconcilerStep(nil)).To(gomega.Succeed())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), gotSlice)).To(gomega.Succeed())
			g.Expect(gotSlice.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadFinished, kueue.WorkloadSliceReplaced))
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), gotReplacement)).To(gomega.Succeed())
			g.Expect(workload.IsActive(gotReplacement)).To(gomega.BeFalse(), "the replacement is still active")
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the replacement is evicted for its deactivation, and no workload of the job holds quota after its quota is released")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), gotReplacement)).To(gomega.Succeed())
			g.Expect(gotReplacement.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadEvicted, wantEvictedReason))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.FinishEvictionForWorkloads(ctx, k8sClient, replacement)
		behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 0)

		ginkgo.By("reactivating the replacement admits it again")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), gotReplacement)).To(gomega.Succeed())
			gotReplacement.Spec.Active = new(true)
			g.Expect(k8sClient.Update(ctx, gotReplacement)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, replacement)
	}

	deactivatedByUser := func(useMergePatch bool) {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadRequestUseMergePatch, useMergePatch)
		finishErr := admitAfterDeactivation(func() {
			behavioral.DeactivateWorkload(ctx, k8sClient, client.ObjectKeyFromObject(slice))
		})
		gomega.Expect(finishErr).To(gomega.Satisfy(apierrors.IsConflict))
		expectDeactivatedReplacementReleasesQuota(kueue.WorkloadDeactivated)
	}

	ginkgo.It("deactivates a replacement admitted after a user deactivated its slice with server-side apply", func() {
		deactivatedByUser(false)
	})

	ginkgo.It("deactivates a replacement admitted after a user deactivated its slice with merge patch", func() {
		deactivatedByUser(true)
	})

	// Kueue deactivates a workload by setting its DeactivationTarget condition, and the workload controller then sets spec.active.
	// The replacement takes over the cause, so its eviction reason carries it, and the afterDeactivatedByKueue retention policy applies to it.
	deactivatedByKueue := func(useMergePatch bool) {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadRequestUseMergePatch, useMergePatch)
		finishErr := admitAfterDeactivation(func() {
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), wl)).To(gomega.Succeed())
				g.Expect(workloadpatching.PatchAdmissionStatus(ctx, k8sClient, wl, behavioral.RealClock, func(wl *kueue.Workload) (bool, error) {
					return workload.SetDeactivationTarget(wl, kueue.WorkloadRequeuingLimitExceeded, "exceeding the maximum number of re-queuing retries"), nil
				})).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), wl)).To(gomega.Succeed())
				g.Expect(workload.IsActive(wl)).To(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
		gomega.Expect(finishErr).To(gomega.Satisfy(apierrors.IsConflict))
		expectDeactivatedReplacementReleasesQuota(workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded))
	}

	ginkgo.It("deactivates a replacement admitted after Kueue deactivated its slice with server-side apply", func() {
		deactivatedByKueue(false)
	})

	ginkgo.It("deactivates a replacement admitted after Kueue deactivated its slice with merge patch", func() {
		deactivatedByKueue(true)
	})

	// The job reconciler reads the slice as deactivated from a copy older than its reactivation.
	// It confirms that copy with a write conditioned on its resourceVersion before it deactivates anything, so the replacement keeps running.
	ginkgo.It("keeps the replacement active when the slice was reactivated after the copy the job reconciler read", func() {
		finishErr := admitAfterDeactivation(func() {
			behavioral.DeactivateWorkload(ctx, k8sClient, client.ObjectKeyFromObject(slice))
		})
		gomega.Expect(finishErr).To(gomega.Satisfy(apierrors.IsConflict))
		stale := &kueue.WorkloadList{}
		gomega.Expect(k8sClient.List(ctx, stale, client.InNamespace(ns.Name))).To(gomega.Succeed())

		ginkgo.By("reactivating the slice")
		gomega.Eventually(func(g gomega.Gomega) {
			wl := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), wl)).To(gomega.Succeed())
			wl.Spec.Active = new(true)
			g.Expect(k8sClient.Update(ctx, wl)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("running the job reconciler step from the copy read before the reactivation")
		gomega.Expect(runJobReconcilerStep(stale)).To(gomega.Satisfy(apierrors.IsConflict))
		gotReplacement := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), gotReplacement)).To(gomega.Succeed())
		gomega.Expect(workload.IsActive(gotReplacement)).To(gomega.BeTrue(), "the replacement was deactivated from a stale copy of the slice")
		gotSlice := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), gotSlice)).To(gomega.Succeed())
		gomega.Expect(gotSlice.Status.Conditions).NotTo(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))

		ginkgo.By("running the job reconciler step from a current copy finishes the slice, and keeps the replacement active")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(runJobReconcilerStep(nil)).To(gomega.Succeed())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), gotSlice)).To(gomega.Succeed())
			g.Expect(gotSlice.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadFinished, kueue.WorkloadSliceReplaced))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), gotReplacement)).To(gomega.Succeed())
		gomega.Expect(workload.IsActive(gotReplacement)).To(gomega.BeTrue())
		gomega.Expect(gotReplacement.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadQuotaReserved))
	})

	// The job reconciler confirms that the slice is deactivated, and then a user reactivates it, before the replacement is deactivated.
	// The finish of the slice fails with Conflict, and the retry reads the slice as active, so the handover stops.
	// The slice stays the job's workload, and the replacement deactivated for the handover is deleted, with its finalizer kept.
	// The job reconciler then removes that finalizer as for any deleted workload, which releases the quota and the name of the replacement.
	// The spec runs both writes against the API server in that order: the reactivation is made right after the confirmation returns.
	ginkgo.It("keeps the slice that a user reactivates while the job reconciler hands it over", func() {
		finishErr := admitAfterDeactivation(func() {
			behavioral.DeactivateWorkload(ctx, k8sClient, client.ObjectKeyFromObject(slice))
		})
		gomega.Expect(finishErr).To(gomega.Satisfy(apierrors.IsConflict))
		// The workload controller evicts the deactivated slice; the step starts after that, so the eviction does not land inside the handover.
		gomega.Eventually(func(g gomega.Gomega) {
			wl := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), wl)).To(gomega.Succeed())
			g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadEvicted, kueue.WorkloadDeactivated))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("running the job reconciler step, with the slice reactivated right after its deactivation is confirmed")
		stepClient := &reactivateAfterConfirmationClient{jobReconcilerClient: &jobReconcilerClient{Client: k8sClient}, slice: client.ObjectKeyFromObject(slice)}
		slices := &workloadslicing.Manager{Client: stepClient, Clock: testingclock.NewFakeClock(time.Now())}
		gomega.Eventually(func(g gomega.Gomega) {
			_, _, err := slices.EnsureWorkloadSlices(ctx, replacement.Spec.PodSets, job, batchv1.SchemeGroupVersion.WithKind("Job"))
			g.Expect(err).NotTo(gomega.HaveOccurred())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(stepClient.reactivated).To(gomega.BeTrue())

		gotSlice := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), gotSlice)).To(gomega.Succeed())
		gomega.Expect(workload.IsActive(gotSlice)).To(gomega.BeTrue())
		gomega.Expect(gotSlice.Status.Conditions).NotTo(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished), "the reactivated slice was finished")
		gotReplacement := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), gotReplacement)).To(gomega.Succeed())
		gomega.Expect(workload.IsActive(gotReplacement)).To(gomega.BeFalse())
		gomega.Expect(gotReplacement.DeletionTimestamp).NotTo(gomega.BeNil(), "the cancelled replacement is not being deleted")

		ginkgo.By("removing the finalizer of the cancelled replacement, as the job reconciler does for a deleted workload")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), gotReplacement)).To(gomega.Succeed())
			g.Expect(workload.RemoveFinalizer(ctx, k8sClient, gotReplacement)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, replacement, false)

		ginkgo.By("the reactivated slice is admitted again once its quota is released")
		behavioral.FinishEvictionForWorkloads(ctx, k8sClient, slice)
		behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, slice)
	})
})

// reactivateAfterConfirmationClient reactivates a slice right after the first successful patch of it, which is the job reconciler's confirmation of its deactivation.
type reactivateAfterConfirmationClient struct {
	*jobReconcilerClient
	slice       client.ObjectKey
	reactivated bool
}

func (c *reactivateAfterConfirmationClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if err := c.jobReconcilerClient.Patch(ctx, obj, patch, opts...); err != nil {
		return err
	}
	if c.reactivated || client.ObjectKeyFromObject(obj) != c.slice {
		return nil
	}
	c.reactivated = true
	wl := &kueue.Workload{}
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(k8sClient.Get(ctx, c.slice, wl)).To(gomega.Succeed())
		wl.Spec.Active = new(true)
		g.Expect(k8sClient.Update(ctx, wl)).To(gomega.Succeed())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	return nil
}
