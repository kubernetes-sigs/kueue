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

package job

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/sets"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	pkgconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	tasindexer "sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

const (
	parallelism       = 4
	jobName           = "test-job"
	instanceKey       = "cloud.provider.com/instance"
	priorityClassName = "test-priority-class"
	priorityValue     = 10
	highPriorityValue = 20
	parentJobName     = jobName + "-parent"
	childJobName      = jobName + "-child"
)

var _ = ginkgo.Describe("Job controller", ginkgo.Label("job:batch", "area:jobs"), func() {
	var (
		ns              *corev1.Namespace
		unmanagedNsName string
		childLookupKey  types.NamespacedName
	)

	ginkgo.BeforeEach(func() {
		unmanagedNsName = "unmanaged-ns-" + rand.String(8)
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			jobframework.WithManageJobsWithoutQueueName(true),
			jobframework.WithManagedJobsNamespaceSelector(behavioral.NewNamespaceSelectorExcluding(unmanagedNsName)),
			jobframework.WithLabelKeysToCopy(sets.New("toCopyKey")),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
		childLookupKey = types.NamespacedName{Name: childJobName, Namespace: ns.Name}
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.It("Should propagate the wait-for-pods-ready annotation from job to workload on create and update", ginkgo.Label("feature:workloadlevelwaitforpodsready"), func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadLevelWaitForPodsReady, true)

		ginkgo.By("creating a job carrying the wait-for-pods-ready annotation")
		job := testingjob.MakeJob(jobName, ns.Name).
			Suspend(true).
			SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":100}`).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		ginkgo.By("checking the Workload is created with the annotation copied from the job")
		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Spec.WaitForPodsReady.TimeoutSeconds).Should(gomega.HaveValue(gomega.Equal(int64(100))))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		createdUID := createdWorkload.UID

		ginkgo.By("updating the annotation on the job to a smaller timeout")
		createdJob := &batchv1.Job{}
		jobLookupKey := types.NamespacedName{Name: job.Name, Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, jobLookupKey, createdJob)).Should(gomega.Succeed())
			createdJob.Annotations[constants.WaitForPodsReadyAnnotation] = `{"timeoutSeconds":50}`
			g.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the existing Workload's spec is updated in place")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Spec.WaitForPodsReady.TimeoutSeconds).Should(gomega.HaveValue(gomega.Equal(int64(50))))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("verifying the Workload was updated in place, not recreated", func() {
			gomega.Expect(createdWorkload.UID).Should(gomega.Equal(createdUID))
		})
		behavioral.ExpectEventAppeared(ctx, k8sClient, eventsv1.Event{
			Reason: jobframework.ReasonUpdatedWorkload,
			Type:   corev1.EventTypeNormal,
			Note:   "Updated workload spec WaitForPodsReady to timeoutSeconds=50",
		})
	})

	ginkgo.It("Should finish the Workload when the API server rejects starting the job", func() {
		ginkgo.By("creating a job whose pod template annotations are at the API size limit")
		const annotationKey = "example.com/data"
		job := testingjob.MakeJob(jobName, ns.Name).
			Queue("queue").
			PodAnnotation(annotationKey, strings.Repeat("x", apivalidation.TotalAnnotationSizeLimitB-len(annotationKey))).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("admitting the Workload")
		admission := utiltestingapi.MakeAdmission("cq").Obj()
		integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

		ginkgo.By("checking the Workload finishes with FailedToStart")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Status.Conditions).Should(
				utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadFinished, jobframework.FailedToStartFinishedReason),
			)
			finished := apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadFinished)
			g.Expect(finished.Message).Should(gomega.ContainSubstring("spec.template.annotations"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the job remains suspended")
		createdJob := &batchv1.Job{}
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(createdJob.Spec.Suspend, false)).Should(gomega.BeTrue())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should finish the workload of a job whose wait-for-pods-ready annotation was not validated", ginkgo.Label("feature:workloadlevelwaitforpodsready"), func() {
		ginkgo.By("creating a job with an invalid annotation while the feature gate is disabled, so the webhook does not validate it")
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadLevelWaitForPodsReady, false)
		job := testingjob.MakeJob(jobName, ns.Name).
			Suspend(true).
			SetAnnotation(constants.WaitForPodsReadyAnnotation, `{}`).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("enabling the feature gate")
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadLevelWaitForPodsReady, true)

		ginkgo.By("completing the job")
		createdJob := &batchv1.Job{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)).Should(gomega.Succeed())
			now := metav1.Now()
			createdJob.Status.StartTime = new(now)
			createdJob.Status.CompletionTime = new(now)
			createdJob.Status.Conditions = append(createdJob.Status.Conditions,
				batchv1.JobCondition{
					Type:               batchv1.JobSuccessCriteriaMet,
					Status:             corev1.ConditionTrue,
					LastProbeTime:      now,
					LastTransitionTime: now,
				},
				batchv1.JobCondition{
					Type:               batchv1.JobComplete,
					Status:             corev1.ConditionTrue,
					LastProbeTime:      now,
					LastTransitionTime: now,
				},
			)
			g.Expect(k8sClient.Status().Update(ctx, createdJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the workload is finished and keeps the cluster-level configuration")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
			g.Expect(createdWorkload.Spec.WaitForPodsReady).Should(gomega.BeNil())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	// A slice can be admitted after it was deactivated, for example when it took the deactivation of the slice it replaces.
	// The workload controller evicts it later, and it does not run in this suite, so the test plays the eviction itself.
	ginkgo.It("Should keep an elastic job suspended on its deactivated slice until the slice is evicted and reactivated", func() {
		job := testingjob.MakeJob(jobName, ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue("queue").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		slice := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			*slice = workloads.Items[0]
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		sliceKey := client.ObjectKeyFromObject(slice)
		setActive := func(active bool) {
			ginkgo.GinkgoHelper()
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, sliceKey, slice)).Should(gomega.Succeed())
				slice.Spec.Active = new(active)
				g.Expect(k8sClient.Update(ctx, slice)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}
		setEvicted := func(status metav1.ConditionStatus) {
			ginkgo.GinkgoHelper()
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, sliceKey, slice)).Should(gomega.Succeed())
				apimeta.SetStatusCondition(&slice.Status.Conditions, metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  status,
					Reason:  kueue.WorkloadDeactivated,
					Message: "The workload is deactivated",
				})
				g.Expect(k8sClient.Status().Update(ctx, slice)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}
		expectSuspended := func() {
			ginkgo.GinkgoHelper()
			createdJob := &batchv1.Job{}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)).Should(gomega.Succeed())
				g.Expect(ptr.Deref(createdJob.Spec.Suspend, false)).Should(gomega.BeTrue())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		}
		// The event is recorded where the job reconciler decides not to start the job, so the checks after it follow that decision.
		// The event names the waiting slice as its related object, so the wait on a later slice is not folded into the series of an earlier one.
		expectWaitingEvent := func(waiting *kueue.Workload) {
			ginkgo.GinkgoHelper()
			note := fmt.Sprintf("Workload slice %s/%s is admitted but deactivated, the job stays suspended until the slice is evicted", waiting.Namespace, waiting.Name)
			behavioral.ExpectEventAppeared(ctx, k8sClient, eventsv1.Event{
				Reason: jobframework.ReasonWaitingForSliceEviction,
				Type:   corev1.EventTypeNormal,
				Note:   note,
			})
			events, err := behavioral.EventsForObject(ctx, k8sClient, client.ObjectKeyFromObject(job))
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
			i := slices.IndexFunc(events, func(event eventsv1.Event) bool {
				return event.Reason == jobframework.ReasonWaitingForSliceEviction && event.Note == note
			})
			gomega.Expect(i).ShouldNot(gomega.Equal(-1))
			gomega.Expect(events[i].Related).ShouldNot(gomega.BeNil())
			gomega.Expect(events[i].Related.Kind).Should(gomega.Equal("Workload"))
			gomega.Expect(events[i].Related.Name).Should(gomega.Equal(waiting.Name))
		}
		admission := utiltestingapi.MakeAdmission("cq").Obj()

		ginkgo.By("admitting the slice after it was deactivated", func() {
			setActive(false)
			integration.SetQuotaReservation(ctx, k8sClient, sliceKey, admission)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, slice)
		})

		ginkgo.By("waiting for the job reconciler to keep the job suspended on the deactivated slice", func() {
			expectWaitingEvent(slice)
		})

		ginkgo.By("checking the job stays suspended while the slice waits for its eviction", expectSuspended)

		ginkgo.By("scaling the job up, which adds a slice replacing the admitted one", func() {
			createdJob := &batchv1.Job{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)).Should(gomega.Succeed())
				createdJob.Spec.Parallelism = new(int32(2))
				g.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		replacement := &kueue.Workload{}
		ginkgo.By("waiting for the replacement slice", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				workloads := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
				i := slices.IndexFunc(workloads.Items, func(wl kueue.Workload) bool {
					key := workloadslicing.ReplacementForKey(&wl)
					return key != nil && *key == workload.Key(slice)
				})
				g.Expect(i).ShouldNot(gomega.Equal(-1))
				*replacement = workloads.Items[i]
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		// The replacement reserves quota while the slice it replaces is deactivated, so the job reconciler passes the deactivation on before it finishes that slice.
		replacementAdmission := utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(2).Obj()).Obj()
		ginkgo.By("admitting the replacement slice", func() {
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(replacement), replacementAdmission)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, replacement)
		})

		ginkgo.By("waiting for the job reconciler to keep the job suspended on the replacement slice", func() {
			expectWaitingEvent(replacement)
		})

		ginkgo.By("checking the job stays suspended while the replacement slice waits for its eviction", expectSuspended)

		// The replacement is the job's workload from here on, so the eviction and the reactivation below act on it.
		sliceKey = client.ObjectKeyFromObject(replacement)
		admission = replacementAdmission

		ginkgo.By("evicting the slice, as the workload controller does for a deactivated workload", func() {
			setEvicted(metav1.ConditionTrue)
		})

		// The job reconciler releases the quota of an evicted slice where it decides to keep the job stopped, so the check below follows that decision.
		ginkgo.By("waiting for the job reconciler to release the quota of the evicted slice", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, sliceKey, slice)).Should(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(slice)).Should(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("checking the job stays suspended after the eviction", expectSuspended)

		ginkgo.By("reactivating and admitting the slice again", func() {
			setActive(true)
			setEvicted(metav1.ConditionFalse)
			integration.SetQuotaReservation(ctx, k8sClient, sliceKey, admission)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, slice)
		})

		ginkgo.By("checking the job starts on the reactivated slice", func() {
			createdJob := &batchv1.Job{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)).Should(gomega.Succeed())
				g.Expect(ptr.Deref(createdJob.Spec.Suspend, true)).Should(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should not crash the reconcile when a Workload has a non-controller owner reference matching the job", func() {
		ginkgo.By("creating a Workload that references the job name through a non-controller owner reference")
		craftedWl := utiltestingapi.MakeWorkload("crafted", ns.Name).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
			Obj()
		// The owner index that FindMatchingWorkloads uses matches any owner reference
		// of the job's kind, not only controller ones, so this Workload is selected
		// for the job below even though it has no controller owner.
		craftedWl.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: batchv1.SchemeGroupVersion.String(),
			Kind:       "Job",
			Name:       jobName,
			UID:        "not-the-real-job-uid",
		}}
		behavioral.MustCreate(ctx, k8sClient, craftedWl)

		ginkgo.By("creating the job, with a distinctive parallelism, whose name the crafted Workload references")
		job := testingjob.MakeJob(jobName, ns.Name).Suspend(true).Parallelism(3).Completions(3).Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		ginkgo.By("verifying the reconcile does not crash and does not hijack the crafted Workload")
		craftedKey := types.NamespacedName{Name: craftedWl.Name, Namespace: ns.Name}
		updatedWl := &kueue.Workload{}
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, craftedKey, updatedWl)).Should(gomega.Succeed())
			g.Expect(updatedWl.Spec.PodSets).ShouldNot(gomega.BeEmpty())
			g.Expect(updatedWl.Spec.PodSets[0].Count).Should(gomega.Equal(int32(1)))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("checking kueue creates its own workload for the job")
		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			g.Expect(metav1.IsControlledBy(createdWorkload, job)).To(gomega.BeTrue(), "The new Workload should be owned by the Job")
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should reconcile workload and job for all jobs", framework.SlowSpec, func() {
		ginkgo.By("checking the job gets suspended when created unsuspended")
		priorityClass := utiltesting.MakePriorityClass(priorityClassName).
			PriorityValue(int32(priorityValue)).Obj()
		behavioral.MustCreate(ctx, k8sClient, priorityClass)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(k8sClient.Delete(ctx, priorityClass)).To(gomega.Succeed())
		})
		job := testingjob.MakeJob(jobName, ns.Name).
			PriorityClass(priorityClassName).
			SetAnnotation("provreq.kueue.x-k8s.io/ValidUntilSeconds", "0").
			SetAnnotation("invalid-provreq-prefix/Foo", "Bar").
			Label("toCopyKey", "toCopyValue").
			Label("doNotCopyKey", "doNotCopyValue").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		lookupKey := types.NamespacedName{Name: jobName, Namespace: ns.Name}
		createdJob := &batchv1.Job{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the workload is created without queue assigned")
		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(createdWorkload.Spec.QueueName).Should(gomega.Equal(kueue.LocalQueueName("")), "The Workload shouldn't have .spec.queueName set")
		gomega.Expect(metav1.IsControlledBy(createdWorkload, job)).To(gomega.BeTrue(), "The Workload should be owned by the Job")

		createdTime := createdWorkload.CreationTimestamp

		ginkgo.By("checking the workload is created with workload priority", func() {
			behavioral.ExpectWorkloadsWithPodPriority(ctx, k8sClient, priorityClassName, priorityValue, wlLookupKey)
		})

		ginkgo.By("checking the workload is created with ProvisioningRequest annotations", func() {
			gomega.Expect(createdWorkload.Annotations).Should(gomega.Equal(map[string]string{"provreq.kueue.x-k8s.io/ValidUntilSeconds": "0"}))
		})

		gomega.Expect(createdWorkload.Labels["toCopyKey"]).Should(gomega.Equal("toCopyValue"))
		gomega.Expect(createdWorkload.Labels).ShouldNot(gomega.HaveKey("doNotCopyValue"))

		ginkgo.By("checking the workload is updated with queue name when the job does")
		var jobQueueName kueue.LocalQueueName = "test-queue"
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			createdJob.Labels[constants.QueueLabel] = string(jobQueueName)
			g.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Spec.QueueName).Should(gomega.Equal(jobQueueName))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the workload label is not updated when the job label is")
		newJobLabelValue := "updatedValue"
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			createdJob.Labels["toCopyKey"] = newJobLabelValue
			g.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Labels).Should(gomega.HaveKeyWithValue("toCopyKey", "toCopyValue"))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("updated workload should have the same created timestamp", func() {
			gomega.Expect(createdWorkload.CreationTimestamp).Should(gomega.Equal(createdTime))
		})

		ginkgo.By("checking a second non-matching workload is deleted")
		secondWl := &kueue.Workload{
			Name:      workloadjob.GetWorkloadNameForJob("second-workload", "test-uid"),
			Namespace: createdWorkload.Namespace,
			Spec:      *createdWorkload.Spec.DeepCopy(),
		}
		gomega.Expect(ctrl.SetControllerReference(createdJob, secondWl, k8sClient.Scheme())).Should(gomega.Succeed())
		secondWl.Spec.PodSets[0].Count++
		behavioral.MustCreate(ctx, k8sClient, secondWl)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, secondWl, false)
		// check the original wl is still there
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			ok, _ := utiltesting.CheckEventRecordedFor(ctx, k8sClient, "DeletedWorkload", corev1.EventTypeNormal, fmt.Sprintf("Deleted not matching Workload: %v", workload.Key(secondWl)), lookupKey)
			g.Expect(ok).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the job is unsuspended when workload is assigned")
		onDemandFlavor := utiltestingapi.MakeResourceFlavor("on-demand").NodeLabel(instanceKey, "on-demand").Obj()
		behavioral.MustCreate(ctx, k8sClient, onDemandFlavor)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, onDemandFlavor, true)
		})
		spotFlavor := utiltestingapi.MakeResourceFlavor("spot").NodeLabel(instanceKey, "spot").Obj()
		behavioral.MustCreate(ctx, k8sClient, spotFlavor)
		clusterQueue := utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
				*utiltestingapi.MakeFlavorQuotas("spot").Resource(corev1.ResourceCPU, "5").Obj(),
			).Obj()
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, "on-demand", "1m").
				Count(createdWorkload.Spec.PodSets[0].Count).
				Obj()).
			Obj()
		integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			ok, _ := utiltesting.CheckEventRecordedFor(ctx, k8sClient, "Started", corev1.EventTypeNormal, fmt.Sprintf("Admitted by clusterQueue %v", clusterQueue.Name), lookupKey)
			g.Expect(ok).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(createdJob.Spec.Template.Spec.NodeSelector).Should(gomega.HaveLen(1))
		gomega.Expect(createdJob.Spec.Template.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(onDemandFlavor.Name))
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Status.Conditions).Should(gomega.HaveLen(2))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		// We need to set startTime to the job since the kube-controller-manager doesn't exist in envtest.
		ginkgo.By("setting startTime to the job")
		now := metav1.Now()
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			createdJob.Status.StartTime = &now
			g.Expect(k8sClient.Status().Update(ctx, createdJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the job gets suspended when parallelism changes and the added node selectors are removed")
		newParallelism := int32(parallelism + 1)

		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdJob), createdJob)).Should(gomega.Succeed())
			createdJob.Spec.Parallelism = &newParallelism
			g.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
			g.Expect(createdJob.Status.StartTime).Should(gomega.BeNil())
			g.Expect(createdJob.Spec.Template.Spec.NodeSelector).Should(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			ok, _ := utiltesting.CheckEventRecordedFor(ctx, k8sClient, "DeletedWorkload", corev1.EventTypeNormal, fmt.Sprintf("Deleted not matching Workload: %v", wlLookupKey.String()), lookupKey)
			g.Expect(ok).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the workload is updated with new count")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Spec.PodSets[0].Count).Should(gomega.Equal(createdWorkload.Spec.PodSets[0].Count))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(createdWorkload.Status.Admission).Should(gomega.BeNil())

		ginkgo.By("checking the job is unsuspended and selectors added when workload is assigned again")
		admission = utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, "spot", "1m").
				Count(createdWorkload.Spec.PodSets[0].Count).
				Obj()).
			Obj()
		integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(createdJob.Spec.Template.Spec.NodeSelector).Should(gomega.HaveLen(1))
		gomega.Expect(createdJob.Spec.Template.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(spotFlavor.Name))
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Status.Conditions).Should(gomega.HaveLen(2))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("checking the workload is finished when job is completed")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			now := metav1.Now()
			createdJob.Status.StartTime = new(now)
			createdJob.Status.CompletionTime = new(now)
			createdJob.Status.Conditions = append(createdJob.Status.Conditions,
				batchv1.JobCondition{
					Type:               batchv1.JobSuccessCriteriaMet,
					Status:             corev1.ConditionTrue,
					LastProbeTime:      now,
					LastTransitionTime: now,
				},
				batchv1.JobCondition{
					Type:               batchv1.JobComplete,
					Status:             corev1.ConditionTrue,
					LastProbeTime:      now,
					LastTransitionTime: now,
				},
			)
			g.Expect(k8sClient.Status().Update(ctx, createdJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should reconcile job when queueName set by label", func() {
		ginkgo.By("checking the workload is created with correct queue name assigned")
		var jobQueueName kueue.LocalQueueName = "test-queue"
		job := testingjob.MakeJob(jobName, ns.Name).Label(constants.QueueLabel, "test-queue").Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(createdWorkload.Spec.QueueName).Should(gomega.Equal(jobQueueName))
	})

	ginkgo.It("Should not manage a job without a queue-name submitted to an unmanaged namespace", func() {
		unmanagedNs := utiltesting.MakeNamespace(unmanagedNsName)
		behavioral.MustCreate(ctx, k8sClient, unmanagedNs)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, unmanagedNs)).To(gomega.Succeed())
		})

		ginkgo.By("Creating an unsuspended job without a queue-name in an unmanaged namespace")
		job := testingjob.MakeJob(jobName, unmanagedNs.Name).Suspend(false).Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		ginkgo.By("The job is not suspended and a workload is not created")
		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		childWorkload := &kueue.Workload{}
		childWlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: job.Namespace}
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, job)).Should(gomega.Succeed())
			g.Expect(job.Spec.Suspend).Should(gomega.Equal(new(false)))
			g.Expect(k8sClient.Get(ctx, childWlLookupKey, childWorkload)).Should(utiltesting.BeNotFoundError())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should manage a job without a queue-name submitted to managed namespace", func() {
		ginkgo.By("Creating an unsuspended job without a queue-name in a")
		job := testingjob.MakeJob(jobName, ns.Name).Suspend(false).Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		ginkgo.By("The job is suspended and a workload is created")
		lookupKey := types.NamespacedName{Name: job.Name, Namespace: ns.Name}
		childWorkload := &kueue.Workload{}
		childWlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: job.Namespace}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, job)).Should(gomega.Succeed())
			g.Expect(job.Spec.Suspend).Should(gomega.Equal(new(true)))
			g.Expect(k8sClient.Get(ctx, childWlLookupKey, childWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.When("The parent job is managed by kueue", func() {
		ginkgo.When("SkipChildJobSuspension feature gate is disabled", func() {
			ginkgo.BeforeEach(func() {
				features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.SkipChildJobSuspension, false)
			})

			ginkgo.It("Should suspend a job if the parent workload does not exist", func() {
				ginkgo.By("creating the parent job")
				parentJob := testingjob.MakeJob(parentJobName, ns.Name).PrebuiltWorkloadLabel("missing").Obj()
				behavioral.MustCreate(ctx, k8sClient, parentJob)

				ginkgo.By("Creating the child job which uses the parent workload annotation")
				childJob := testingjob.MakeJob(childJobName, ns.Name).Suspend(false).Obj()
				gomega.Expect(ctrl.SetControllerReference(parentJob, childJob, k8sClient.Scheme())).To(gomega.Succeed())
				behavioral.MustCreate(ctx, k8sClient, childJob)

				ginkgo.By("checking that the child job is suspended")
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, childLookupKey, childJob)).Should(gomega.Succeed())
					g.Expect(childJob.Spec.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.It("Should change the suspension status of the child job when the parent's workload is not admitted", func() {
				ginkgo.By("Create a resource flavor")
				defaultFlavor := utiltestingapi.MakeResourceFlavor("default").NodeLabel(instanceKey, "default").Obj()
				behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
				})

				ginkgo.By("creating the parent job")
				parentJob := testingjob.MakeJob(parentJobName, ns.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, parentJob)

				ginkgo.By("waiting for the parent workload to be created")
				parentWorkload := &kueue.Workload{}
				parentWlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(parentJob.Name, parentJob.UID), Namespace: ns.Name}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, parentWlLookupKey, parentWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("Creating the child job with the parent-workload annotation")
				childJob := testingjob.MakeJob(childJobName, ns.Name).Suspend(false).Obj()
				gomega.Expect(ctrl.SetControllerReference(parentJob, childJob, k8sClient.Scheme())).To(gomega.Succeed())
				behavioral.MustCreate(ctx, k8sClient, childJob)

				ginkgo.By("checking that the child job is suspended")
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, childLookupKey, childJob)).Should(gomega.Succeed())
					g.Expect(childJob.Spec.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.When("SkipChildJobSuspension feature gate is enabled", func() {
			ginkgo.BeforeEach(func() {
				features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.SkipChildJobSuspension, true)
			})

			ginkgo.It("Should not suspend a job if the parent workload does not exist", func() {
				ginkgo.By("creating the parent job")
				parentJob := testingjob.MakeJob(parentJobName, ns.Name).PrebuiltWorkloadLabel("missing").Obj()
				behavioral.MustCreate(ctx, k8sClient, parentJob)

				ginkgo.By("Creating the child job which uses the parent workload annotation")
				childJob := testingjob.MakeJob(childJobName, ns.Name).Suspend(false).Obj()
				gomega.Expect(ctrl.SetControllerReference(parentJob, childJob, k8sClient.Scheme())).To(gomega.Succeed())
				behavioral.MustCreate(ctx, k8sClient, childJob)

				ginkgo.By("checking that the child job is not suspended")
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, childLookupKey, childJob)).Should(gomega.Succeed())
					g.Expect(childJob.Spec.Suspend).Should(gomega.Equal(new(false)))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			ginkgo.It("Should not change the suspension status of the child job when the parent's workload is not admitted", func() {
				ginkgo.By("Create a resource flavor")
				defaultFlavor := utiltestingapi.MakeResourceFlavor("default").NodeLabel(instanceKey, "default").Obj()
				behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
				})

				ginkgo.By("creating the parent job")
				parentJob := testingjob.MakeJob(parentJobName, ns.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, parentJob)

				ginkgo.By("waiting for the parent workload to be created")
				parentWorkload := &kueue.Workload{}
				parentWlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(parentJob.Name, parentJob.UID), Namespace: ns.Name}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, parentWlLookupKey, parentWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("Creating the child job with the parent-workload annotation")
				childJob := testingjob.MakeJob(childJobName, ns.Name).Suspend(false).Obj()
				gomega.Expect(ctrl.SetControllerReference(parentJob, childJob, k8sClient.Scheme())).To(gomega.Succeed())
				behavioral.MustCreate(ctx, k8sClient, childJob)

				ginkgo.By("checking that the child job is not suspended")
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, childLookupKey, childJob)).Should(gomega.Succeed())
					g.Expect(childJob.Spec.Suspend).Should(gomega.Equal(new(false)))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should not create child workload for a job with a kueue managed parent", func() {
			ginkgo.By("creating the parent job")
			parentJob := testingjob.MakeJob(parentJobName, ns.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, parentJob)

			ginkgo.By("waiting for the parent workload to be created")
			parentWorkload := &kueue.Workload{}
			parentWlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(parentJob.Name, parentJob.UID), Namespace: ns.Name}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, parentWlLookupKey, parentWorkload)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Creating the child job which uses the parent workload annotation")
			childJob := testingjob.MakeJob(childJobName, ns.Name).Obj()
			gomega.Expect(ctrl.SetControllerReference(parentJob, childJob, k8sClient.Scheme())).To(gomega.Succeed())
			behavioral.MustCreate(ctx, k8sClient, childJob)

			ginkgo.By("Checking that the child workload is not created")
			childWorkload := &kueue.Workload{}
			childWlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(childJob.Name, childJob.UID), Namespace: ns.Name}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, childWlLookupKey, childWorkload)).Should(utiltesting.BeNotFoundError())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.It("Should not update the queue name of the workload with an empty value that the child job has", func() {
			var jobQueueName kueue.LocalQueueName = "test-queue"

			ginkgo.By("creating the parent job with queue name")
			parentJob := testingjob.MakeJob(parentJobName, ns.Name).Queue(jobQueueName).Obj()
			behavioral.MustCreate(ctx, k8sClient, parentJob)

			ginkgo.By("waiting for the parent workload to be created")
			parentWorkload := &kueue.Workload{}
			parentWlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(parentJob.Name, parentJob.UID), Namespace: ns.Name}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, parentWlLookupKey, parentWorkload)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Creating the child job which uses the parent workload annotation")
			childJob := testingjob.MakeJob(childJobName, ns.Name).Obj()
			gomega.Expect(ctrl.SetControllerReference(parentJob, childJob, k8sClient.Scheme())).To(gomega.Succeed())
			behavioral.MustCreate(ctx, k8sClient, childJob)

			ginkgo.By("Checking that the queue name of the parent workload isn't updated with an empty value")
			parentWorkload = &kueue.Workload{}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, parentWlLookupKey, parentWorkload)).Should(gomega.Succeed())
				g.Expect(parentWorkload.Spec.QueueName).Should(gomega.Equal(jobQueueName))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("The referenced WorkloadPriorityClass does not exist", func() {
		ginkgo.It("Should report a warning and create no Workload when the label names a class that does not exist", func() {
			job := testingjob.MakeJob(jobName, ns.Name).
				Queue("main").
				WorkloadPriorityClass("missing-wpc").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			ginkgo.By("checking the warning is on this Job and names the missing class", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					ok, err := utiltesting.HasMatchingEventAppeared(ctx, k8sClient, func(e *eventsv1.Event) bool {
						return e.Regarding.Namespace == ns.Name && e.Regarding.Name == job.Name &&
							e.Regarding.Kind == "Job" && e.Regarding.UID == job.UID &&
							e.Type == corev1.EventTypeWarning &&
							e.Reason == jobframework.ReasonWorkloadPriorityClassNotFound &&
							e.Note == `WorkloadPriorityClass "missing-wpc" not found`
					})
					g.Expect(err).NotTo(gomega.HaveOccurred())
					g.Expect(ok).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}

			ginkgo.By("checking the workload is not created", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, &kueue.Workload{})).Should(utiltesting.BeNotFoundError())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			// The error stays retryable on purpose: the class may not have been created yet.
			ginkgo.By("checking the workload appears once the class is created", func() {
				wpc := utiltestingapi.MakeWorkloadPriorityClass("missing-wpc").PriorityValue(1000).Obj()
				behavioral.MustCreate(ctx, k8sClient, wpc)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wpc, true)
				})
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, wpc.Name, wpc.Value, wlLookupKey)
			})
		})

		ginkgo.It("Should create the Workload once the class is created, after the retries back off", framework.SlowSpec, ginkgo.Label("feature:jobswatchworkloadpriorityclasses"), func() {
			job := testingjob.MakeJob(jobName, ns.Name).
				Queue("main").
				WorkloadPriorityClass("missing-wpc").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			ginkgo.By("waiting until the next retry is further away than the timeout", func() {
				behavioral.ExpectNextRetryAfterTimeout(fwk.ObservedLogs, ns.Name, job.Name, "missing-wpc")
			})

			ginkgo.By("checking the workload appears once the class is created", func() {
				wpc := utiltestingapi.MakeWorkloadPriorityClass("missing-wpc").PriorityValue(1000).Obj()
				behavioral.MustCreate(ctx, k8sClient, wpc)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wpc, true)
				})
				wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, wpc.Name, wpc.Value, wlLookupKey)
			})
		})

		ginkgo.It("Should report a warning when the label is changed to a class that does not exist", func() {
			wpc := utiltestingapi.MakeWorkloadPriorityClass("present-wpc").PriorityValue(1000).Obj()
			behavioral.MustCreate(ctx, k8sClient, wpc)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wpc, true)
			})

			job := testingjob.MakeJob(jobName, ns.Name).
				Queue("main").
				WorkloadPriorityClass(wpc.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}

			ginkgo.By("checking the workload carries that priority and nothing is reported", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, wpc.Name, wpc.Value, wlLookupKey)
				// Check the List error separately, so a failed Event list is a test
				// failure instead of looking like absence.
				gomega.Consistently(func(g gomega.Gomega) {
					appeared, err := utiltesting.HasMatchingEventAppeared(ctx, k8sClient, func(e *eventsv1.Event) bool {
						return e.Regarding.Namespace == ns.Name && e.Regarding.Name == job.Name &&
							e.Reason == jobframework.ReasonWorkloadPriorityClassNotFound
					})
					g.Expect(err).NotTo(gomega.HaveOccurred())
					g.Expect(appeared).To(gomega.BeFalse())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			// The class name may change on a Workload that already has one, so this
			// reaches the lookup through the update path rather than through creation.
			ginkgo.By("pointing the label at a class that does not exist", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
					job.Labels[constants.WorkloadPriorityClassLabel] = "missing-wpc"
					g.Expect(k8sClient.Update(ctx, job)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking the warning names the class the label was changed to", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					ok, err := utiltesting.HasMatchingEventAppeared(ctx, k8sClient, func(e *eventsv1.Event) bool {
						return e.Regarding.Namespace == ns.Name && e.Regarding.Name == job.Name &&
							e.Regarding.Kind == "Job" && e.Regarding.UID == job.UID &&
							e.Type == corev1.EventTypeWarning &&
							e.Reason == jobframework.ReasonWorkloadPriorityClassNotFound &&
							e.Note == `WorkloadPriorityClass "missing-wpc" not found`
					})
					g.Expect(err).NotTo(gomega.HaveOccurred())
					g.Expect(ok).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking the workload keeps the priority it already had", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, wpc.Name, wpc.Value, wlLookupKey)
			})
		})
	})

	ginkgo.When("The referenced PriorityClass does not exist", func() {
		ginkgo.It("Should report a warning and create no Workload when the pod template names a class that does not exist", func() {
			// The API server accepts the Job itself: only Pod creation resolves
			// priorityClassName, and a suspended Job creates no Pod. Kueue is the
			// only thing that resolves the name here, so it has to be the one to
			// report that it does not resolve.
			job := testingjob.MakeJob(jobName, ns.Name).
				Queue("main").
				PriorityClass("missing-pc").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			ginkgo.By("checking the warning is on this Job and names the missing class", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					ok, err := utiltesting.HasMatchingEventAppeared(ctx, k8sClient, func(e *eventsv1.Event) bool {
						return e.Regarding.Namespace == ns.Name && e.Regarding.Name == job.Name &&
							e.Regarding.Kind == "Job" && e.Regarding.UID == job.UID &&
							e.Type == corev1.EventTypeWarning &&
							e.Reason == jobframework.ReasonPriorityClassNotFound &&
							e.Note == `PriorityClass "missing-pc" not found`
					})
					g.Expect(err).NotTo(gomega.HaveOccurred())
					g.Expect(ok).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}

			ginkgo.By("checking the workload is not created", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, &kueue.Workload{})).Should(utiltesting.BeNotFoundError())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			// The error stays retryable on purpose: the class may simply not have
			// been created yet, and nothing here watches PriorityClass.
			ginkgo.By("checking the workload appears once the class is created", func() {
				pc := utiltesting.MakePriorityClass("missing-pc").PriorityValue(1000).Obj()
				behavioral.MustCreate(ctx, k8sClient, pc)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pc, true)
				})
				behavioral.ExpectWorkloadsWithPodPriority(ctx, k8sClient, pc.Name, pc.Value, wlLookupKey)
			})
		})

		ginkgo.It("Should report nothing when the pod template names a class that exists", func() {
			pc := utiltesting.MakePriorityClass("present-pc").PriorityValue(1000).Obj()
			behavioral.MustCreate(ctx, k8sClient, pc)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pc, true)
			})

			job := testingjob.MakeJob(jobName, ns.Name).
				Queue("main").
				PriorityClass(pc.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}

			ginkgo.By("checking the workload carries that priority and nothing is reported", func() {
				behavioral.ExpectWorkloadsWithPodPriority(ctx, k8sClient, pc.Name, pc.Value, wlLookupKey)
				// Check the List error separately, so a failed Event list is a test
				// failure instead of looking like absence.
				gomega.Consistently(func(g gomega.Gomega) {
					appeared, err := utiltesting.HasMatchingEventAppeared(ctx, k8sClient, func(e *eventsv1.Event) bool {
						return e.Regarding.Namespace == ns.Name && e.Regarding.Name == job.Name &&
							e.Reason == jobframework.ReasonPriorityClassNotFound
					})
					g.Expect(err).NotTo(gomega.HaveOccurred())
					g.Expect(appeared).To(gomega.BeFalse())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("A prebuilt workload is used", func() {
		ginkgo.It("Should get suspended if the workload is not found", func() {
			job := testingjob.MakeJob("job", ns.Name).
				Queue("main").
				PrebuiltWorkloadLabel("missing-workload").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)
			gomega.Eventually(func(g gomega.Gomega) {
				createdJob := batchv1.Job{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &createdJob)).To(gomega.Succeed())
				g.Expect(ptr.Deref(createdJob.Spec.Suspend, false)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should not adopt a prebuilt workload which is already finished", func() {
			// The workload was left finished by a deleted predecessor: it keeps the
			// in-use finalizer but has no controller, so the job must not adopt it.
			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			// Status is a subresource, so set the Finished condition via a status update.
			ginkgo.By("Marking the prebuilt workload finished", func() {
				integration.FinishWorkloads(ctx, k8sClient, wl)
			})

			job := testingjob.MakeJob("job", ns.Name).
				Queue("main").
				PrebuiltWorkloadLabel("wl").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			ginkgo.By("Checking the job stays suspended and the finished workload is not adopted", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					createdJob := batchv1.Job{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &createdJob)).To(gomega.Succeed())
					g.Expect(ptr.Deref(createdJob.Spec.Suspend, false)).To(gomega.BeTrue())
					createdWl := kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &createdWl)).To(gomega.Succeed())
					g.Expect(createdWl.OwnerReferences).To(gomega.BeEmpty())
					g.Expect(createdWl.Finalizers).To(gomega.ContainElement(kueue.ResourceInUseFinalizerName))
					g.Expect(createdWl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should reconcile job when the workload is created later", func() {
			container := corev1.Container{
				Name:  "c",
				Image: "pause",
			}
			testingjob.SetContainerDefaults(&container)

			job := testingjob.MakeJob("job", ns.Name).
				Queue("main").
				PrebuiltWorkloadLabel("wl").
				Containers(*container.DeepCopy()).
				Obj()

			behavioral.MustCreate(ctx, k8sClient, job)
			ginkgo.By("Checking the job gets suspended", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdJob := batchv1.Job{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &createdJob)).To(gomega.Succeed())
					g.Expect(ptr.Deref(createdJob.Spec.Suspend, false)).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Containers(*container.DeepCopy()).
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Check the job gets the ownership of the workload", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdWl := kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &createdWl)).To(gomega.Succeed())
					behavioral.MustHaveOwnerReference(g, createdWl.OwnerReferences, job, k8sClient.Scheme())
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should take the ownership of the workload and continue the usual execution", func() {
			container := corev1.Container{
				Name:  "c",
				Image: "pause",
			}
			testingjob.SetContainerDefaults(&container)
			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Containers(*container.DeepCopy()).
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			gomega.Eventually(func(g gomega.Gomega) {
				createdWl := kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &createdWl)).To(gomega.Succeed())
				g.Expect(createdWl.OwnerReferences).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			job := testingjob.MakeJob("job", ns.Name).
				Queue("main").
				PrebuiltWorkloadLabel("wl").
				Containers(*container.DeepCopy()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)
			ginkgo.By("Checking the job gets suspended", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdJob := batchv1.Job{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &createdJob)).To(gomega.Succeed())
					g.Expect(ptr.Deref(createdJob.Spec.Suspend, false)).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Check the job gets the ownership of the workload", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdWl := kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &createdWl)).To(gomega.Succeed())
					behavioral.MustHaveOwnerReference(g, createdWl.OwnerReferences, job, k8sClient.Scheme())
					// The workload is not marked as finished.
					g.Expect(createdWl.Status.Conditions).ShouldNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Admitting the workload, the job should unsuspend", func() {
				admission := utiltestingapi.MakeAdmission("cq").Obj()
				integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wl), admission)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)

				ginkgo.By("Checking the job gets suspended", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						createdJob := batchv1.Job{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &createdJob)).To(gomega.Succeed())
						g.Expect(ptr.Deref(createdJob.Spec.Suspend, true)).To(gomega.BeFalse())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.By("Finishing the job, the workload should be finish", func() {
				createdJob := batchv1.Job{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &createdJob)).To(gomega.Succeed())
					now := metav1.Now()
					createdJob.Status.Succeeded = 1
					createdJob.Status.StartTime = new(now)
					createdJob.Status.CompletionTime = new(now)
					createdJob.Status.Conditions = []batchv1.JobCondition{
						{
							Type:               batchv1.JobComplete,
							Status:             corev1.ConditionTrue,
							LastProbeTime:      now,
							LastTransitionTime: now,
							Reason:             "ByTest",
							Message:            "Job finished successfully",
						},
						{
							Type:               batchv1.JobSuccessCriteriaMet,
							Status:             corev1.ConditionTrue,
							LastProbeTime:      now,
							LastTransitionTime: now,
							Reason:             "Reached expected number of succeeded pods",
						},
					}
					g.Expect(k8sClient.Status().Update(ctx, &createdJob)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("Checking the workload is finished", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						createdWl := kueue.Workload{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &createdWl)).To(gomega.Succeed())

						g.Expect(createdWl.Status.Conditions).To(gomega.ContainElement(
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadFinished,
								Status:  metav1.ConditionTrue,
								Reason:  kueue.WorkloadFinishedReasonSucceeded,
								Message: "Job finished successfully",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})
		})

		ginkgo.It("should adopt a prebuilt Workload with topology spreading and omitted selectors", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASTopologySpreading, true)

			const (
				spreadingJSON = `{"rules":[{"topologyKey":"cloud.com/block","maxShareAllowingPlacement":"0.45"}]}`
				topologyLevel = "cloud.com/block"
			)
			container := corev1.Container{
				Name:  "c",
				Image: "pause",
			}
			testingjob.SetContainerDefaults(&container)

			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Containers(*container.DeepCopy()).
					RequiredTopologyRequest(topologyLevel).
					PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
					Annotations(map[string]string{
						kueue.PodSetTopologySpreadingAnnotation: spreadingJSON,
					}).
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			var originalUID types.UID
			ginkgo.By("verifying the prebuilt Workload exists without a controller or job-uid label", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdWl := kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &createdWl)).To(gomega.Succeed())
					g.Expect(createdWl.OwnerReferences).To(gomega.BeEmpty())
					g.Expect(createdWl.Labels).NotTo(gomega.HaveKey(constants.JobUIDLabel))
					originalUID = createdWl.UID
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			job := testingjob.MakeJob("job", ns.Name).
				Queue("main").
				PrebuiltWorkloadLabel("wl").
				Containers(*container.DeepCopy()).
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, topologyLevel).
				PodAnnotation(kueue.PodSetTopologySpreadingAnnotation, spreadingJSON).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			ginkgo.By("checking the Job adopts the original Workload", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdJob := batchv1.Job{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &createdJob)).To(gomega.Succeed())
					createdWl := kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &createdWl)).To(gomega.Succeed())
					g.Expect(createdWl.UID).To(gomega.Equal(originalUID))
					g.Expect(metav1.IsControlledBy(&createdWl, &createdJob)).To(gomega.BeTrue())
					g.Expect(createdWl.Labels).To(gomega.HaveKeyWithValue(constants.JobUIDLabel, string(createdJob.UID)))
					g.Expect(createdWl.Spec.PodSets[0].Template.Annotations).To(gomega.HaveKeyWithValue(
						kueue.PodSetTopologySpreadingAnnotation, spreadingJSON))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Consistently(func(g gomega.Gomega) {
					createdWl := kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &createdWl)).To(gomega.Succeed())
					g.Expect(createdWl.Status.Admission).To(gomega.BeNil())
					g.Expect(createdWl.Status.Conditions).ShouldNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("WorkloadIdentifierAnnotations feature gate is enabled", func() {
		ginkgo.It("should adopt prebuilt workload via PrebuiltWorkloadLabel fallback", func() {
			job := testingjob.MakeJob(jobName, ns.Name).
				Queue("main").
				PrebuiltWorkloadLabel("wl").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Containers(job.Spec.Template.Spec.Containers[0]).
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("admitting the workload, the job should unsuspend", func() {
				admission := utiltestingapi.MakeAdmission("cq").Obj()
				integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wl), admission)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)

				gomega.Eventually(func(g gomega.Gomega) {
					createdJob := batchv1.Job{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &createdJob)).To(gomega.Succeed())
					g.Expect(ptr.Deref(createdJob.Spec.Suspend, true)).To(gomega.BeFalse())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should adopt prebuilt workload via PrebuiltWorkloadAnnotation", framework.SlowSpec, func() {
			job := testingjob.MakeJob(jobName, ns.Name).
				Queue("main").
				PrebuiltWorkloadAnnotation("wl").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Containers(job.Spec.Template.Spec.Containers[0]).
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("checking no second workload was created", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					wlList := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, wlList, client.InNamespace(ns.Name))).To(gomega.Succeed())
					g.Expect(wlList.Items).To(gomega.HaveLen(1))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			ginkgo.By("admitting the workload, the job should unsuspend", func() {
				admission := utiltestingapi.MakeAdmission("cq").Obj()
				integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wl), admission)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)

				gomega.Eventually(func(g gomega.Gomega) {
					createdJob := batchv1.Job{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &createdJob)).To(gomega.Succeed())
					g.Expect(ptr.Deref(createdJob.Spec.Suspend, true)).To(gomega.BeFalse())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.It("should not get stuck when a workload with a non-controller owner reference exists", func() {
		job := testingjob.MakeJob(jobName, ns.Name).
			Queue("main").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		// A workload whose only owner reference points to the job, but is NOT
		// a controller reference (e.g. a hand-made manifest or a GitOps
		// round-trip that dropped the controller flag).
		foreignPlain := utiltestingapi.MakeWorkload("foreign-plain", ns.Name).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
				Containers(job.Spec.Template.Spec.Containers[0]).
				Obj()).
			OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), job.Name, string(job.UID)).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, foreignPlain)

		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
		ginkgo.By("checking kueue creates its own workload for the job", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				g.Expect(metav1.IsControlledBy(createdWorkload, job)).To(gomega.BeTrue(), "The new Workload should be owned by the Job")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("admitting the workload, the job should unsuspend", func() {
			admission := utiltestingapi.MakeAdmission("cq").Obj()
			integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

			gomega.Eventually(func(g gomega.Gomega) {
				createdJob := batchv1.Job{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &createdJob)).To(gomega.Succeed())
				g.Expect(ptr.Deref(createdJob.Spec.Suspend, true)).To(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("checking the foreign workload is neither matched, adopted nor deleted", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				createdWl := kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreignPlain), &createdWl)).To(gomega.Succeed())
				g.Expect(createdWl.DeletionTimestamp).To(gomega.BeNil(), "foreign Workload should not be deleted")
				g.Expect(createdWl.OwnerReferences).To(gomega.Equal(foreignPlain.OwnerReferences), "foreign Workload owner references should be untouched")
			}, behavioral.ConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("should neither hijack nor delete workloads controlled by another object", func() {
		job := testingjob.MakeJob(jobName, ns.Name).
			Queue("main").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		ginkgo.By("waiting for the job to be suspended", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdJob := batchv1.Job{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &createdJob)).To(gomega.Succeed())
				g.Expect(ptr.Deref(createdJob.Spec.Suspend, false)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		// Workloads with a plain owner reference to the served job plus a
		// controller reference to another object (a third-party controller
		// pattern). Distinct pod set counts make a spec hijack observable.
		foreignControlledWl := utiltestingapi.MakeWorkload("foreign", ns.Name).
			OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), job.Name, string(job.UID)).
			ControllerReference(corev1.SchemeGroupVersion.WithKind("ConfigMap"), "some-config", "some-config-uid")
		foreignA := foreignControlledWl.Clone().Name("foreign-a").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
				Containers(job.Spec.Template.Spec.Containers[0]).
				Obj()).
			Obj()
		foreignB := foreignControlledWl.Clone().Name("foreign-b").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
				Containers(job.Spec.Template.Spec.Containers[0]).
				Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, foreignA)
		behavioral.MustCreate(ctx, k8sClient, foreignB)

		// The job controller owns only controller-owned workloads, so creating
		// the foreign workloads does not enqueue a reconcile by itself; nudge
		// the job to force one.
		ginkgo.By("triggering a job reconcile", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdJob := batchv1.Job{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &createdJob)).To(gomega.Succeed())
				if createdJob.Annotations == nil {
					createdJob.Annotations = map[string]string{}
				}
				createdJob.Annotations["test.kueue.x-k8s.io/nudge"] = "1"
				g.Expect(k8sClient.Update(ctx, &createdJob)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("checking the foreign workloads are neither hijacked nor deleted", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				for _, foreign := range []*kueue.Workload{foreignA, foreignB} {
					createdWl := kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), &createdWl)).To(gomega.Succeed())
					g.Expect(createdWl.DeletionTimestamp).To(gomega.BeNil(), "foreign Workload should not be deleted")
					g.Expect(createdWl.OwnerReferences).To(gomega.Equal(foreign.OwnerReferences), "foreign Workload owner references should be untouched")
					g.Expect(createdWl.Spec.PodSets).To(gomega.Equal(foreign.Spec.PodSets), "foreign Workload spec should be untouched")
					g.Expect(createdWl.Spec.QueueName).To(gomega.BeEmpty(), "foreign Workload should not be adopted into a queue")
				}
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("WorkloadIdentifierAnnotations feature gate is disabled", func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadIdentifierAnnotations, false)
		})

		ginkgo.It("should ignore PrebuiltWorkloadAnnotation and create a new workload", func() {
			wl := utiltestingapi.MakeWorkload("wl", ns.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			job := testingjob.MakeJob(jobName, ns.Name).
				Queue("main").
				PrebuiltWorkloadAnnotation(wl.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			ginkgo.By("checking a new workload is created for the job", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					wlList := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, wlList, client.InNamespace(ns.Name))).To(gomega.Succeed())
					g.Expect(wlList.Items).To(gomega.HaveLen(2))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking the prebuilt workload has no owner", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					createdWl := kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &createdWl)).To(gomega.Succeed())
					g.Expect(createdWl.OwnerReferences).To(gomega.BeEmpty())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.It("Should finish the preemption when the job becomes inactive", framework.SlowSpec, func() {
		job := testingjob.MakeJob(jobName, ns.Name).Queue("q").Obj()
		wl := &kueue.Workload{}
		var wlLookupKey types.NamespacedName
		ginkgo.By("create the job and admit the workload", func() {
			behavioral.MustCreate(ctx, k8sClient, job)
			wlLookupKey = types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			admission := utiltestingapi.MakeAdmission("q").Obj()
			integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
		})

		ginkgo.By("wait for the job to be unsuspended", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
				g.Expect(job.Spec.Suspend).Should(gomega.Equal(new(false)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("mark the job as active", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
				job.Status.Active = 1
				g.Expect(k8sClient.Status().Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("preempt the workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).To(gomega.Succeed())
				g.Expect(workload.SetConditionAndUpdate(
					ctx,
					k8sClient,
					wl,
					kueue.WorkloadEvicted,
					metav1.ConditionTrue,
					kueue.WorkloadEvictedByPreemption, "By test", "evict",
					behavioral.RealClock,
				)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("wait for the job to be suspended", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
				g.Expect(job.Spec.Suspend).Should(gomega.Equal(new(true)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("the workload should stay admitted", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).To(gomega.Succeed())
				g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadQuotaReserved))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("mark the job as inactive", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
				job.Status.Active = 0
				g.Expect(k8sClient.Status().Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("the workload should get unadmitted", func() {
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
		})
	})

	ginkgo.When("the queue has admission checks", func() {
		var (
			clusterQueueAc *kueue.ClusterQueue
			localQueue     *kueue.LocalQueue
			testFlavor     *kueue.ResourceFlavor
			jobLookupKey   *types.NamespacedName
			admissionCheck *kueue.AdmissionCheck
		)

		ginkgo.BeforeEach(func() {
			admissionCheck = utiltestingapi.MakeAdmissionCheck("check").ControllerName("ac-controller").Obj()
			behavioral.MustCreate(ctx, k8sClient, admissionCheck)
			behavioral.SetAdmissionCheckActive(ctx, k8sClient, admissionCheck, metav1.ConditionTrue)
			clusterQueueAc = utiltestingapi.MakeClusterQueue("prod-cq-with-checks").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("test-flavor").Resource(corev1.ResourceCPU, "5").Obj(),
				).AdmissionChecks("check").Obj()
			behavioral.MustCreate(ctx, k8sClient, clusterQueueAc)
			localQueue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(clusterQueueAc.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, localQueue)
			testFlavor = utiltestingapi.MakeResourceFlavor("test-flavor").NodeLabel(instanceKey, "test-flavor").Obj()
			behavioral.MustCreate(ctx, k8sClient, testFlavor)

			jobLookupKey = &types.NamespacedName{Name: jobName, Namespace: ns.Name}
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, admissionCheck)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, testFlavor, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueueAc, true)
		})

		ginkgo.It("labels and annotations should be propagated from admission check to job", func() {
			createdJob := &batchv1.Job{}
			createdWorkload := &kueue.Workload{}
			job := testingjob.MakeJob(jobName, ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Request(corev1.ResourceCPU, "5").
				PodAnnotation("old-ann-key", "old-ann-value").
				Toleration(corev1.Toleration{
					Key:      "selector0",
					Value:    "selector-value1",
					Operator: corev1.TolerationOpEqual,
					Effect:   corev1.TaintEffectNoSchedule,
				}).
				PodLabel("old-label-key", "old-label-value").
				Obj()

			ginkgo.By("creating the job with pod labels & annotations", func() {
				behavioral.MustCreate(ctx, k8sClient, job)
			})

			ginkgo.By("fetch the job and verify it is suspended as the checks are not ready", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *jobLookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			wlLookupKey := &types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
			ginkgo.By("fetch the created workload", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("add labels & annotations to the workload admission check in PodSetUpdates", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					var newWL kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdWorkload), &newWL)).To(gomega.Succeed())
					workloadpatching.SetAdmissionCheckState(&newWL.Status.AdmissionChecks, kueue.AdmissionCheckState{
						Name:  "check",
						State: kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: kueue.DefaultPodSetName,
								Labels: map[string]string{
									"label1": "label-value1",
								},
								Annotations: map[string]string{
									"ann1": "ann-value1",
								},
								NodeSelector: map[string]string{
									"selector1": "selector-value1",
								},
								Tolerations: []corev1.Toleration{
									{
										Key:      "selector0",
										Value:    "selector-value1",
										Operator: corev1.TolerationOpEqual,
										Effect:   corev1.TaintEffectNoSchedule,
									},
									{
										Key:      "selector1",
										Value:    "selector-value1",
										Operator: corev1.TolerationOpEqual,
										Effect:   corev1.TaintEffectNoSchedule,
									},
								},
							},
						},
					}, behavioral.RealClock)
					g.Expect(k8sClient.Status().Update(ctx, &newWL)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("admit the workload", func() {
				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueueAc.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "test-flavor", "1").
						Count(createdWorkload.Spec.PodSets[0].Count).
						Obj()).
					Obj()
				integration.SetQuotaReservation(ctx, k8sClient, *wlLookupKey, admission)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
			})

			ginkgo.By("await for the job to be admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *jobLookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verify the PodSetUpdates are propagated to the running job", func() {
				gomega.Expect(createdJob.Spec.Template.Annotations).Should(gomega.HaveKeyWithValue("ann1", "ann-value1"))
				gomega.Expect(createdJob.Spec.Template.Annotations).Should(gomega.HaveKeyWithValue("old-ann-key", "old-ann-value"))
				gomega.Expect(createdJob.Spec.Template.Labels).Should(gomega.HaveKeyWithValue("label1", "label-value1"))
				gomega.Expect(createdJob.Spec.Template.Labels).Should(gomega.HaveKeyWithValue("old-label-key", "old-label-value"))
				gomega.Expect(createdJob.Spec.Template.Spec.NodeSelector).Should(gomega.HaveKeyWithValue(instanceKey, "test-flavor"))
				gomega.Expect(createdJob.Spec.Template.Spec.NodeSelector).Should(gomega.HaveKeyWithValue("selector1", "selector-value1"))
				gomega.Expect(createdJob.Spec.Template.Spec.Tolerations).Should(gomega.BeComparableTo(
					[]corev1.Toleration{
						{
							Key:      "selector0",
							Value:    "selector-value1",
							Operator: corev1.TolerationOpEqual,
							Effect:   corev1.TaintEffectNoSchedule,
						},
						{
							Key:      "selector1",
							Value:    "selector-value1",
							Operator: corev1.TolerationOpEqual,
							Effect:   corev1.TaintEffectNoSchedule,
						},
					},
				))
			})

			ginkgo.By("delete the localQueue to prevent readmission", func() {
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
			})

			ginkgo.By("clear the workload's admission to stop the job", func() {
				integration.SetQuotaReservation(ctx, k8sClient, *wlLookupKey, nil)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
			})

			ginkgo.By("await for the job to be suspended", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *jobLookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verify the PodSetUpdates are restored", func() {
				// In case of batch/Job the stop is done with multiple API calls, suspended=true being
				// done before the info restoration. We should retry the read if the Info is not restored.
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *jobLookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Template.Annotations).ShouldNot(gomega.HaveKey("ann1"))
					g.Expect(createdJob.Spec.Template.Annotations).Should(gomega.HaveKeyWithValue("old-ann-key", "old-ann-value"))
					g.Expect(createdJob.Spec.Template.Labels).ShouldNot(gomega.HaveKey("label1"))
					g.Expect(createdJob.Spec.Template.Labels).Should(gomega.HaveKeyWithValue("old-label-key", "old-label-value"))
					g.Expect(createdJob.Spec.Template.Spec.NodeSelector).ShouldNot(gomega.HaveKey(instanceKey))
					g.Expect(createdJob.Spec.Template.Spec.NodeSelector).ShouldNot(gomega.HaveKey("selector1"))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should not admit workload if there is a conflict in labels", framework.SlowSpec, func() {
			createdJob := &batchv1.Job{}
			createdWorkload := &kueue.Workload{}
			job := testingjob.MakeJob(jobName, ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Request(corev1.ResourceCPU, "5").
				PodLabel("label-key", "old-label-value").
				Obj()

			ginkgo.By("creating the job with default priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job)
			})

			wlLookupKey := &types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
			ginkgo.By("fetch the created job & workload", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *jobLookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("add a conflicting label to the admission check in PodSetUpdates", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					var newWL kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdWorkload), &newWL)).To(gomega.Succeed())
					workloadpatching.SetAdmissionCheckState(&newWL.Status.AdmissionChecks, kueue.AdmissionCheckState{
						Name:  "check",
						State: kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: kueue.DefaultPodSetName,
								Labels: map[string]string{
									"label-key": "new-label-value",
								},
							},
						},
					}, behavioral.RealClock)
					g.Expect(k8sClient.Status().Update(ctx, &newWL)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("attempt to admit the workload", func() {
				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueueAc.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "test-flavor", "1").
						Count(createdWorkload.Spec.PodSets[0].Count).
						Obj()).
					Obj()
				integration.SetQuotaReservation(ctx, k8sClient, *wlLookupKey, admission)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
			})

			ginkgo.By("verify the job is not started", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *jobLookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			ginkgo.By("verify the job has the old label value", func() {
				gomega.Expect(createdJob.Spec.Template.Labels).Should(gomega.HaveKeyWithValue("label-key", "old-label-value"))
			})
		})

		ginkgo.It("should not admit workload if there is a conflict in annotations", framework.SlowSpec, func() {
			// Negative counterpart of the stale workload-slice annotation scenario:
			// only Kueue-managed annotations are overwritten on job start; a conflict
			// on a user-provided annotation remains a permanent failure.
			createdJob := &batchv1.Job{}
			createdWorkload := &kueue.Workload{}
			job := testingjob.MakeJob(jobName, ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Request(corev1.ResourceCPU, "5").
				PodAnnotation("ann-key", "old-ann-value").
				Obj()

			ginkgo.By("creating the job with a pod annotation", func() {
				behavioral.MustCreate(ctx, k8sClient, job)
			})

			wlLookupKey := &types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
			ginkgo.By("fetch the created job & workload", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *jobLookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("add a conflicting annotation to the admission check in PodSetUpdates", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					var newWL kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdWorkload), &newWL)).To(gomega.Succeed())
					workloadpatching.SetAdmissionCheckState(&newWL.Status.AdmissionChecks, kueue.AdmissionCheckState{
						Name:  "check",
						State: kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: kueue.DefaultPodSetName,
								Annotations: map[string]string{
									"ann-key": "new-ann-value",
								},
							},
						},
					}, behavioral.RealClock)
					g.Expect(k8sClient.Status().Update(ctx, &newWL)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("attempt to admit the workload", func() {
				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueueAc.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "test-flavor", "1").
						Count(createdWorkload.Spec.PodSets[0].Count).
						Obj()).
					Obj()
				integration.SetQuotaReservation(ctx, k8sClient, *wlLookupKey, admission)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
			})

			ginkgo.By("verify the workload is finished with FailedToStart", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *wlLookupKey, createdWorkload)).Should(gomega.Succeed())
					g.Expect(createdWorkload.Status.Conditions).Should(
						utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadFinished, jobframework.FailedToStartFinishedReason))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verify the job stays suspended with the old annotation value", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *jobLookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
					g.Expect(createdJob.Spec.Template.Annotations).Should(gomega.HaveKeyWithValue("ann-key", "old-ann-value"))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})
	})
})

var _ = ginkgo.Describe("Job controller with JobsWatchWorkloadPriorityClasses disabled", ginkgo.Label("job:batch", "area:jobs", "feature:jobswatchworkloadpriorityclasses"), func() {
	var ns *corev1.Namespace

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.JobsWatchWorkloadPriorityClasses, false)
		fwk.StartManagerForSpec(ctx, cfg, managerSetup())
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.It("Should leave the Job to the retry when the class is created", framework.SlowSpec, func() {
		job := testingjob.MakeJob(jobName, ns.Name).
			Queue("main").
			WorkloadPriorityClass("missing-wpc").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}

		ginkgo.By("waiting until the next retry is further away than the check below", func() {
			behavioral.ExpectNextRetryAfterTimeout(fwk.ObservedLogs, ns.Name, job.Name, "missing-wpc")
		})

		ginkgo.By("checking that creating the class does not reconcile the Job", func() {
			wpc := utiltestingapi.MakeWorkloadPriorityClass("missing-wpc").PriorityValue(1000).Obj()
			behavioral.MustCreate(ctx, k8sClient, wpc)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wpc, true)
			})
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("checking that the retry creates the Workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, &kueue.Workload{})).To(gomega.Succeed())
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("When waitForPodsReady enabled", func() {
	type podsReadyTestSpec struct {
		featureGates    map[featuregate.Feature]bool
		podsScheduled   *metav1.Condition
		beforeJobStatus *batchv1.JobStatus
		beforeCondition *metav1.Condition
		jobStatus       batchv1.JobStatus
		suspended       bool
		wantCondition   *metav1.Condition
	}

	var (
		ns            *corev1.Namespace
		defaultFlavor *kueue.ResourceFlavor
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(
			ctx,
			cfg,
			managerSetup(
				jobframework.WithWaitForPodsReady(&configapi.WaitForPodsReady{UnscheduledTimeout: &metav1.Duration{Duration: time.Minute}}),
				jobframework.WithCache(schdcache.New(k8sClient)),
			),
		)
		ginkgo.By("Create a resource flavor")
		defaultFlavor = utiltestingapi.MakeResourceFlavor("default").NodeLabel(instanceKey, "default").Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
	})

	ginkgo.DescribeTable("Single job at different stages of progress towards completion",
		func(podsReadyTestSpec podsReadyTestSpec) {
			features.SetFeatureGatesDuringTest(ginkgo.GinkgoTB(), podsReadyTestSpec.featureGates)
			ginkgo.By("Create a job")
			job := testingjob.MakeJob(jobName, ns.Name).Parallelism(2).Obj()
			jobQueueName := "test-queue"
			job.Labels = map[string]string{constants.QueueLabel: jobQueueName}
			behavioral.MustCreate(ctx, k8sClient, job)
			lookupKey := types.NamespacedName{Name: jobName, Namespace: ns.Name}
			createdJob := &batchv1.Job{}
			gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

			ginkgo.By("Fetch the workload created for the job")
			createdWorkload := &kueue.Workload{}
			wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Admit the workload created for the job")
			admission := utiltestingapi.MakeAdmission("foo").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "1m").
					Count(createdWorkload.Spec.PodSets[0].Count).
					Obj()).
				Obj()
			integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
			gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())

			ginkgo.By("Await for the job to be unsuspended")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			if podsReadyTestSpec.podsScheduled != nil {
				integration.SetPodsScheduledCondition(ctx, k8sClient, wlLookupKey, *podsReadyTestSpec.podsScheduled)
			}

			if podsReadyTestSpec.beforeJobStatus != nil {
				ginkgo.By("Update the job status to simulate its initial progress towards completion")
				createdJob.Status = *podsReadyTestSpec.beforeJobStatus
				gomega.Expect(k8sClient.Status().Update(ctx, createdJob)).Should(gomega.Succeed())
				gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			}

			if podsReadyTestSpec.beforeCondition != nil {
				ginkgo.By("Update the workload status")
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
					g.Expect(apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadPodsReady)).
						Should(gomega.BeComparableTo(podsReadyTestSpec.beforeCondition, behavioral.IgnoreConditionTimestampsAndObservedGeneration))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			ginkgo.By("Update the job status to simulate its progress towards completion")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
				createdJob.Status = podsReadyTestSpec.jobStatus
				g.Expect(k8sClient.Status().Update(ctx, createdJob)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

			if podsReadyTestSpec.suspended {
				ginkgo.By("Unset admission of the workload to suspend the job")
				integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, nil)
				gomega.Eventually(func(g gomega.Gomega) {
					// the update may need to be retried due to a conflict as the workload gets
					// also updated due to setting of the job status.
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
					g.Expect(createdWorkload.Status.Conditions).To(gomega.ContainElements(
						gomega.BeComparableTo(metav1.Condition{
							Type:    kueue.WorkloadAdmitted,
							Status:  metav1.ConditionFalse,
							Reason:  "NoReservation",
							Message: "The workload has no reservation",
						}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			ginkgo.By("Verify the PodsReady condition is added")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				cond := apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadPodsReady)
				g.Expect(cond).Should(gomega.BeComparableTo(podsReadyTestSpec.wantCondition, behavioral.IgnoreConditionTimestampsAndObservedGeneration))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		},
		ginkgo.Entry("Unscheduled Pods", podsReadyTestSpec{
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			podsScheduled: &metav1.Condition{
				Status: metav1.ConditionFalse,
				Reason: kueue.WorkloadWaitForScheduling,
			},
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForScheduling,
				Message: "Not all pods are ready or succeeded",
			},
		}),
		ginkgo.Entry("Scheduling observation ignored with feature disabled", podsReadyTestSpec{
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: false,
			},
			podsScheduled: &metav1.Condition{
				Status: metav1.ConditionFalse,
				Reason: kueue.WorkloadWaitForScheduling,
			},
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: "Not all pods are ready or succeeded",
			},
		}),
		ginkgo.Entry("No progress", podsReadyTestSpec{
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: "Not all pods are ready or succeeded",
			},
		}),
		ginkgo.Entry("Single pod ready", podsReadyTestSpec{
			jobStatus: batchv1.JobStatus{
				Active: 1,
				Ready:  new(int32(1)),
			},
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: "Not all pods are ready or succeeded",
			},
		}),
		ginkgo.Entry("Single pod succeeded", podsReadyTestSpec{
			jobStatus: batchv1.JobStatus{
				Succeeded: 1,
			},
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: "Not all pods are ready or succeeded",
			},
		}),
		ginkgo.Entry("All pods are ready", podsReadyTestSpec{
			jobStatus: batchv1.JobStatus{
				Active: 2,
				Ready:  new(int32(2)),
			},
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			},
		}),
		ginkgo.Entry("One pod ready, one terminating succeeded", podsReadyTestSpec{
			jobStatus: batchv1.JobStatus{
				Active: 1,
				Ready:  new(int32(1)),
				UncountedTerminatedPods: &batchv1.UncountedTerminatedPods{
					Succeeded: []types.UID{"foo"},
				},
			},
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			},
		}),
		ginkgo.Entry("One pod ready, one succeeded", podsReadyTestSpec{
			jobStatus: batchv1.JobStatus{
				Active:    1,
				Ready:     new(int32(1)),
				Succeeded: 1,
			},
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			},
		}),
		ginkgo.Entry("One pod succeeded, one terminating succeeded", podsReadyTestSpec{
			jobStatus: batchv1.JobStatus{
				Succeeded: 1,
				UncountedTerminatedPods: &batchv1.UncountedTerminatedPods{
					Succeeded: []types.UID{"foo"},
				},
			},
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			},
		}),
		ginkgo.Entry("All pods terminating succeeded", podsReadyTestSpec{
			jobStatus: batchv1.JobStatus{
				UncountedTerminatedPods: &batchv1.UncountedTerminatedPods{
					Succeeded: []types.UID{"foo", "bar"},
				},
			},
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			},
		}),
		ginkgo.Entry("All pods are succeeded", podsReadyTestSpec{
			jobStatus: batchv1.JobStatus{
				Ready:     new(int32(0)),
				Succeeded: 2,
			},
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			},
		}),
		ginkgo.Entry("All pods are succeeded; PodsReady=False before", podsReadyTestSpec{
			beforeCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: "Not all pods are ready or succeeded",
			},
			jobStatus: batchv1.JobStatus{
				Ready:     new(int32(0)),
				Succeeded: 2,
			},
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			},
		}),
		ginkgo.Entry("One ready pod, one failed; PodsReady=True before", podsReadyTestSpec{
			beforeJobStatus: &batchv1.JobStatus{
				Active: 2,
				Ready:  new(int32(2)),
			},
			beforeCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			},
			jobStatus: batchv1.JobStatus{
				Active: 1,
				Ready:  new(int32(1)),
				Failed: 1,
			},
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForRecovery,
				Message: "At least one pod has failed, waiting for recovery",
			},
		}),
		ginkgo.Entry("Job suspended without ready pods; but PodsReady=True before", podsReadyTestSpec{
			beforeJobStatus: &batchv1.JobStatus{
				Active: 2,
				Ready:  new(int32(2)),
			},
			beforeCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			},
			jobStatus: batchv1.JobStatus{
				Failed: 2,
			},
			suspended: true,
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: "Not all pods are ready or succeeded",
			},
		}),
		ginkgo.Entry("Job suspended with all pods ready; PodsReady=True before", podsReadyTestSpec{
			beforeJobStatus: &batchv1.JobStatus{
				Active: 2,
				Ready:  new(int32(2)),
			},
			beforeCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			},
			jobStatus: batchv1.JobStatus{
				Active: 2,
				Ready:  new(int32(2)),
			},
			suspended: true,
			wantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: "Not all pods are ready or succeeded",
			},
		}),
	)
})

var _ = ginkgo.Describe("Interacting with scheduler", func() {
	var (
		ns                  *corev1.Namespace
		onDemandFlavor      *kueue.ResourceFlavor
		spotTaintedFlavor   *kueue.ResourceFlavor
		spotUntaintedFlavor *kueue.ResourceFlavor
		prodClusterQ        *kueue.ClusterQueue
		devClusterQ         *kueue.ClusterQueue
		podsCountClusterQ   *kueue.ClusterQueue
		prodLocalQ          *kueue.LocalQueue
		devLocalQ           *kueue.LocalQueue
		podsLocalQ          *kueue.LocalQueue
	)

	startManager := func() {
		ginkgo.GinkgoHelper()
		fwk.StartManager(ctx, cfg, managerAndControllersSetup(false, true, nil))
	}

	stopManager := func() {
		ginkgo.GinkgoHelper()
		fwk.StopManager(ctx)
	}

	restartManager := func() {
		ginkgo.GinkgoHelper()
		stopManager()
		startManager()
	}

	ginkgo.BeforeEach(func() {
		ginkgo.DeferCleanup(stopManager)
		startManager()

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")

		onDemandFlavor = utiltestingapi.MakeResourceFlavor("on-demand").NodeLabel(instanceKey, "on-demand").Obj()
		behavioral.MustCreate(ctx, k8sClient, onDemandFlavor)

		spotTaintedFlavor = utiltestingapi.MakeResourceFlavor("spot-tainted").
			NodeLabel(instanceKey, "spot-tainted").
			Taint(corev1.Taint{
				Key:    instanceKey,
				Value:  "spot-tainted",
				Effect: corev1.TaintEffectNoSchedule,
			}).Obj()
		behavioral.MustCreate(ctx, k8sClient, spotTaintedFlavor)

		spotUntaintedFlavor = utiltestingapi.MakeResourceFlavor("spot-untainted").NodeLabel(instanceKey, "spot-untainted").Obj()
		behavioral.MustCreate(ctx, k8sClient, spotUntaintedFlavor)

		prodClusterQ = utiltestingapi.MakeClusterQueue("prod-cq").
			Cohort("prod").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("spot-tainted").Resource(corev1.ResourceCPU, "5", "0").Obj(),
				*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
			).Obj()
		behavioral.MustCreate(ctx, k8sClient, prodClusterQ)

		devClusterQ = utiltestingapi.MakeClusterQueue("dev-clusterqueue").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("spot-untainted").Resource(corev1.ResourceCPU, "5").Obj(),
				*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
			).
			FlavorFungibility(kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.MayStopSearch,
				WhenCanPreempt: kueue.TryNextFlavor,
			}).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
			}).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, devClusterQ)

		podsCountClusterQ = utiltestingapi.MakeClusterQueue("pods-clusterqueue").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourcePods, "5").Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, podsCountClusterQ)

		prodLocalQ = utiltestingapi.MakeLocalQueue("prod-queue", ns.Name).ClusterQueue(prodClusterQ.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, prodLocalQ)

		devLocalQ = utiltestingapi.MakeLocalQueue("dev-queue", ns.Name).ClusterQueue(devClusterQ.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, devLocalQ)

		podsLocalQ = utiltestingapi.MakeLocalQueue("pods-queue", ns.Name).ClusterQueue(podsCountClusterQ.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, podsLocalQ)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prodClusterQ, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, devClusterQ, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, podsCountClusterQ, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, onDemandFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, spotTaintedFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, spotUntaintedFlavor, true)
	})

	ginkgo.When("Substitute WorkloadPriorityClass", func() {
		var (
			lowWorkloadPriorityClass  *kueue.WorkloadPriorityClass
			highWorkloadPriorityClass *kueue.WorkloadPriorityClass
		)

		ginkgo.BeforeEach(func() {
			lowWorkloadPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("low").PriorityValue(100).Obj()
			behavioral.MustCreate(ctx, k8sClient, lowWorkloadPriorityClass)

			highWorkloadPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("high").PriorityValue(1000).Obj()
			behavioral.MustCreate(ctx, k8sClient, highWorkloadPriorityClass)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(k8sClient.Delete(ctx, lowWorkloadPriorityClass)).To(gomega.Succeed())
			gomega.Expect(k8sClient.Delete(ctx, highWorkloadPriorityClass)).To(gomega.Succeed())
		})

		ginkgo.It("running workload priority is decreased causing a pending workload to be scheduled and preempt the running one", framework.SlowSpec, func() {
			job1 := testingjob.MakeJob(jobName+"1", ns.Name).
				WorkloadPriorityClass(highWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the first Job with high priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job1)
			})

			createdWorkload1 := &kueue.Workload{}
			wlLookupKey1 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job1.Name, job1.UID), Namespace: ns.Name}

			ginkgo.By("verify the first workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, highWorkloadPriorityClass.Name, highWorkloadPriorityClass.Value, wlLookupKey1)
			})

			ginkgo.By("checking that the first workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey1, createdWorkload1)).Should(gomega.Succeed())
					g.Expect(createdWorkload1.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			job2 := testingjob.MakeJob(jobName+"2", ns.Name).
				WorkloadPriorityClass(highWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the second Job with high priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job2)
			})

			createdWorkload2 := &kueue.Workload{}
			wlLookupKey2 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job2.Name, job2.UID), Namespace: ns.Name}

			ginkgo.By("verify the second workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, highWorkloadPriorityClass.Name, highWorkloadPriorityClass.Value, wlLookupKey2)
			})

			ginkgo.By("checking that the second workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey2, createdWorkload2)).Should(gomega.Succeed())
					g.Expect(createdWorkload2.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			job3 := testingjob.MakeJob(jobName+"3", ns.Name).
				WorkloadPriorityClass(highWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the third Job with high priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job3)
			})

			createdWorkload3 := &kueue.Workload{}
			wlLookupKey3 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job3.Name, job3.UID), Namespace: ns.Name}

			ginkgo.By("verify the third workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, highWorkloadPriorityClass.Name, highWorkloadPriorityClass.Value, wlLookupKey3)
			})

			ginkgo.By("checking that the third workload is not admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey3, createdWorkload3)).Should(gomega.Succeed())
					g.Expect(createdWorkload3.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(kueue.WorkloadQuotaReserved, kueue.WorkloadQuotaReservedReasonWaitingForQuota))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("updating the second workload’s WorkloadPriorityClass to low", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdJob := &batchv1.Job{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job2), createdJob)).Should(gomega.Succeed())
					createdJob.Labels[constants.WorkloadPriorityClassLabel] = lowWorkloadPriorityClass.Name
					g.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking that the second workload’s WorkloadPriorityClass is updated when the job’s priority label changes", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, lowWorkloadPriorityClass.Name, lowWorkloadPriorityClass.Value, wlLookupKey2)
			})

			ginkgo.By("checking that the third workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey3, createdWorkload3)).Should(gomega.Succeed())
					g.Expect(createdWorkload3.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking that the second workload is evicted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey2, createdWorkload2)).Should(gomega.Succeed())
					g.Expect(createdWorkload2.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadEvicted))
					g.Expect(createdWorkload2.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadPreempted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("running workload priority is decreased, but still above the pending workload, and so the workload continues running undisturbed", framework.SlowSpec, func() {
			job1 := testingjob.MakeJob(jobName+"1", ns.Name).
				WorkloadPriorityClass(highWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the first Job with high priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job1)
			})

			createdWorkload1 := &kueue.Workload{}
			wlLookupKey1 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job1.Name, job1.UID), Namespace: ns.Name}

			ginkgo.By("verify the first workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, highWorkloadPriorityClass.Name, highWorkloadPriorityClass.Value, wlLookupKey1)
			})

			ginkgo.By("checking that the first workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey1, createdWorkload1)).Should(gomega.Succeed())
					g.Expect(createdWorkload1.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			job2 := testingjob.MakeJob(jobName+"2", ns.Name).
				WorkloadPriorityClass(highWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the second Job with high priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job2)
			})

			createdWorkload2 := &kueue.Workload{}
			wlLookupKey2 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job2.Name, job2.UID), Namespace: ns.Name}

			ginkgo.By("verify the second workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, highWorkloadPriorityClass.Name, highWorkloadPriorityClass.Value, wlLookupKey2)
			})

			ginkgo.By("checking that the second workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey2, createdWorkload2)).Should(gomega.Succeed())
					g.Expect(createdWorkload2.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			job3 := testingjob.MakeJob(jobName+"3", ns.Name).
				WorkloadPriorityClass(lowWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the third Job with low priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job3)
			})

			createdWorkload3 := &kueue.Workload{}
			wlLookupKey3 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job3.Name, job3.UID), Namespace: ns.Name}

			ginkgo.By("verify the third workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, lowWorkloadPriorityClass.Name, lowWorkloadPriorityClass.Value, wlLookupKey3)
			})

			ginkgo.By("checking that the third workload is not admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey3, createdWorkload3)).Should(gomega.Succeed())
					g.Expect(createdWorkload3.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(kueue.WorkloadQuotaReserved, kueue.WorkloadQuotaReservedReasonWaitingForQuota))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("updating the second workload’s WorkloadPriorityClass to low", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdJob := &batchv1.Job{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job2), createdJob)).Should(gomega.Succeed())
					createdJob.Labels[constants.WorkloadPriorityClassLabel] = lowWorkloadPriorityClass.Name
					g.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking that the second workload’s WorkloadPriorityClass is updated when the job’s priority label changes", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, lowWorkloadPriorityClass.Name, lowWorkloadPriorityClass.Value, wlLookupKey2)
			})

			ginkgo.By("checking that the third workload is not admitted and the second workload is not evicted", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey2, createdWorkload2)).Should(gomega.Succeed())
					g.Expect(createdWorkload2.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
					g.Expect(createdWorkload2.Status.Conditions).ShouldNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadEvicted))
					g.Expect(createdWorkload2.Status.Conditions).ShouldNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadPreempted))
					g.Expect(k8sClient.Get(ctx, wlLookupKey3, createdWorkload3)).Should(gomega.Succeed())
					g.Expect(createdWorkload3.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(kueue.WorkloadQuotaReserved, kueue.WorkloadQuotaReservedReasonWaitingForQuota))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should trigger preemption when WorkloadPriorityClass is added to a pending workload that had no priority class", framework.SlowSpec, func() {
			ginkgo.By("Creating a low-priority job that gets admitted on spot-untainted flavor")
			jobLow := testingjob.MakeJob(jobName+"-low", ns.Name).
				WorkloadPriorityClass(lowWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				NodeSelector(instanceKey, "spot-untainted").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, jobLow)

			lowWlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(jobLow.Name, jobLow.UID), Namespace: ns.Name}

			ginkgo.By("Verifying the low-priority workload is admitted")
			behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, lowWlKey)

			ginkgo.By("Creating a job WITHOUT any WorkloadPriorityClass on the SAME flavor (will be pending)")
			jobNoPriority := testingjob.MakeJob(jobName+"-no-priority", ns.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				NodeSelector(instanceKey, "spot-untainted").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, jobNoPriority)

			noPriorityWlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(jobNoPriority.Name, jobNoPriority.UID), Namespace: ns.Name}

			ginkgo.By("Verifying the no-priority workload is pending (not admitted)")
			behavioral.ExpectWorkloadsToBePendingByKeys(ctx, k8sClient, noPriorityWlKey)

			ginkgo.By("Adding high WorkloadPriorityClass to the pending job via label update")
			gomega.Eventually(func(g gomega.Gomega) {
				createdJob := &batchv1.Job{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(jobNoPriority), createdJob)).To(gomega.Succeed())
				if createdJob.Labels == nil {
					createdJob.Labels = make(map[string]string, 1)
				}
				createdJob.Labels[constants.WorkloadPriorityClassLabel] = highWorkloadPriorityClass.Name
				g.Expect(k8sClient.Update(ctx, createdJob)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying the workload's priority is updated")
			behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, highWorkloadPriorityClass.Name, highWorkloadPriorityClass.Value, noPriorityWlKey)

			ginkgo.By("Verifying the low-priority workload gets preempted")
			behavioral.ExpectWorkloadsToBePreemptedByKeys(ctx, k8sClient, lowWlKey)

			ginkgo.By("Verifying the high-priority workload gets admitted")
			behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, noPriorityWlKey)
		})
	})

	ginkgo.When("Patch a WorkloadPriorityClass", func() {
		var (
			dynamicWorkloadPriorityClass *kueue.WorkloadPriorityClass
			midWorkloadPriorityClass     *kueue.WorkloadPriorityClass
			highWorkloadPriorityClass    *kueue.WorkloadPriorityClass
			lowPrio                      = int32(10)
			midPrio                      = int32(100)
			highPrio                     = int32(1000)
		)

		ginkgo.BeforeEach(func() {
			midWorkloadPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("mid").PriorityValue(midPrio).Obj()
			behavioral.MustCreate(ctx, k8sClient, midWorkloadPriorityClass)

			highWorkloadPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("high").PriorityValue(highPrio).Obj()
			behavioral.MustCreate(ctx, k8sClient, highWorkloadPriorityClass)

			dynamicWorkloadPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("dynamic").PriorityValue(highPrio).Obj()
			behavioral.MustCreate(ctx, k8sClient, dynamicWorkloadPriorityClass)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(k8sClient.Delete(ctx, dynamicWorkloadPriorityClass)).To(gomega.Succeed())
			gomega.Expect(k8sClient.Delete(ctx, midWorkloadPriorityClass)).To(gomega.Succeed())
			gomega.Expect(k8sClient.Delete(ctx, highWorkloadPriorityClass)).To(gomega.Succeed())
		})

		ginkgo.It("running workload priority is decreased causing a pending workload to be scheduled and preempt the running one", framework.SlowSpec, func() {
			job1 := testingjob.MakeJob(jobName+"1", ns.Name).
				WorkloadPriorityClass(highWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the first Job with high priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job1)
			})

			createdWorkload1 := &kueue.Workload{}
			wlLookupKey1 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job1.Name, job1.UID), Namespace: ns.Name}

			ginkgo.By("verify the first workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, highWorkloadPriorityClass.Name, highPrio, wlLookupKey1)
			})

			ginkgo.By("checking that the first workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey1, createdWorkload1)).Should(gomega.Succeed())
					g.Expect(createdWorkload1.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			job2 := testingjob.MakeJob(jobName+"2", ns.Name).
				WorkloadPriorityClass(dynamicWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the second Job with high priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job2)
			})

			createdWorkload2 := &kueue.Workload{}
			wlLookupKey2 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job2.Name, job2.UID), Namespace: ns.Name}

			ginkgo.By("verify the second workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, dynamicWorkloadPriorityClass.Name, highPrio, wlLookupKey2)
			})

			ginkgo.By("checking that the second workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey2, createdWorkload2)).Should(gomega.Succeed())
					g.Expect(createdWorkload2.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			job3 := testingjob.MakeJob(jobName+"3", ns.Name).
				WorkloadPriorityClass(midWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the third Job with mid priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job3)
			})

			createdWorkload3 := &kueue.Workload{}
			wlLookupKey3 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job3.Name, job3.UID), Namespace: ns.Name}

			ginkgo.By("verify the third workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, midWorkloadPriorityClass.Name, midPrio, wlLookupKey3)
			})

			ginkgo.By("checking that the third workload is not admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey3, createdWorkload3)).Should(gomega.Succeed())
					g.Expect(createdWorkload3.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(kueue.WorkloadQuotaReserved, kueue.WorkloadQuotaReservedReasonWaitingForQuota))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("patching the dynamic WorkloadPriorityClass priority high => low", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					wpc := &kueue.WorkloadPriorityClass{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dynamicWorkloadPriorityClass), wpc)).Should(gomega.Succeed())
					wpc.Value = lowPrio
					g.Expect(k8sClient.Update(ctx, wpc)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking that the third workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey3, createdWorkload3)).Should(gomega.Succeed())
					g.Expect(createdWorkload3.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking that the second workload is evicted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey2, createdWorkload2)).Should(gomega.Succeed())
					g.Expect(createdWorkload2.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadEvicted))
					g.Expect(createdWorkload2.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadPreempted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("running workload priority is decreased, but still above the pending workload, and so the workload continues running undisturbed", framework.SlowSpec, func() {
			job1 := testingjob.MakeJob(jobName+"1", ns.Name).
				WorkloadPriorityClass(highWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the first Job with high priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job1)
			})

			createdWorkload1 := &kueue.Workload{}
			wlLookupKey1 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job1.Name, job1.UID), Namespace: ns.Name}

			ginkgo.By("verify the first workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, highWorkloadPriorityClass.Name, highPrio, wlLookupKey1)
			})

			ginkgo.By("checking that the first workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey1, createdWorkload1)).Should(gomega.Succeed())
					g.Expect(createdWorkload1.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			job2 := testingjob.MakeJob(jobName+"2", ns.Name).
				WorkloadPriorityClass(dynamicWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the second Job with high priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job2)
			})

			createdWorkload2 := &kueue.Workload{}
			wlLookupKey2 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job2.Name, job2.UID), Namespace: ns.Name}

			ginkgo.By("verify the second workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, dynamicWorkloadPriorityClass.Name, highPrio, wlLookupKey2)
			})

			ginkgo.By("checking that the second workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey2, createdWorkload2)).Should(gomega.Succeed())
					g.Expect(createdWorkload2.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			job3 := testingjob.MakeJob(jobName+"3", ns.Name).
				WorkloadPriorityClass(midWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the third Job with low priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job3)
			})

			createdWorkload3 := &kueue.Workload{}
			wlLookupKey3 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job3.Name, job3.UID), Namespace: ns.Name}

			ginkgo.By("verify the third workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, midWorkloadPriorityClass.Name, midPrio, wlLookupKey3)
			})

			ginkgo.By("checking that the third workload is not admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey3, createdWorkload3)).Should(gomega.Succeed())
					g.Expect(createdWorkload3.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(kueue.WorkloadQuotaReserved, kueue.WorkloadQuotaReservedReasonWaitingForQuota))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("updating the second workload’s WorkloadPriorityClass to mid", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					wpc := &kueue.WorkloadPriorityClass{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dynamicWorkloadPriorityClass), wpc)).Should(gomega.Succeed())
					wpc.Value = midPrio
					g.Expect(k8sClient.Update(ctx, wpc)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking that the second workload’s WorkloadPriorityClass is updated when the job’s priority label changes", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, dynamicWorkloadPriorityClass.Name, midPrio, wlLookupKey2)
			})

			ginkgo.By("checking that the third workload is not admitted and the second workload is not evicted", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey2, createdWorkload2)).Should(gomega.Succeed())
					g.Expect(createdWorkload2.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
					g.Expect(createdWorkload2.Status.Conditions).ShouldNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadEvicted))
					g.Expect(createdWorkload2.Status.Conditions).ShouldNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadPreempted))
					g.Expect(k8sClient.Get(ctx, wlLookupKey3, createdWorkload3)).Should(gomega.Succeed())
					g.Expect(createdWorkload3.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(kueue.WorkloadQuotaReserved, kueue.WorkloadQuotaReservedReasonWaitingForQuota))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("Re-create a WorkloadPriorityClass", func() {
		var (
			recreatedWorkloadPriorityClass *kueue.WorkloadPriorityClass
			midWorkloadPriorityClass       *kueue.WorkloadPriorityClass
			highWorkloadPriorityClass      *kueue.WorkloadPriorityClass
			lowPrio                        = int32(10)
			midPrio                        = int32(100)
			highPrio                       = int32(1000)
		)

		ginkgo.BeforeEach(func() {
			midWorkloadPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("mid").PriorityValue(midPrio).Obj()
			behavioral.MustCreate(ctx, k8sClient, midWorkloadPriorityClass)

			highWorkloadPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("high").PriorityValue(highPrio).Obj()
			behavioral.MustCreate(ctx, k8sClient, highWorkloadPriorityClass)

			recreatedWorkloadPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("recreated").PriorityValue(highPrio).Obj()
			behavioral.MustCreate(ctx, k8sClient, recreatedWorkloadPriorityClass)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(k8sClient.Delete(ctx, recreatedWorkloadPriorityClass)).To(gomega.Succeed())
			gomega.Expect(k8sClient.Delete(ctx, midWorkloadPriorityClass)).To(gomega.Succeed())
			gomega.Expect(k8sClient.Delete(ctx, highWorkloadPriorityClass)).To(gomega.Succeed())
		})

		ginkgo.It("WorkloadPriorityClass re-created with decreased priority causing a pending workload to be scheduled and preempt the running one", framework.SlowSpec, func() {
			job1 := testingjob.MakeJob(jobName+"1", ns.Name).
				WorkloadPriorityClass(highWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the first Job with high priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job1)
			})

			createdWorkload1 := &kueue.Workload{}
			wlLookupKey1 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job1.Name, job1.UID), Namespace: ns.Name}

			ginkgo.By("verify the first workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, highWorkloadPriorityClass.Name, highPrio, wlLookupKey1)
			})

			ginkgo.By("checking that the first workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey1, createdWorkload1)).Should(gomega.Succeed())
					g.Expect(createdWorkload1.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			job2 := testingjob.MakeJob(jobName+"2", ns.Name).
				WorkloadPriorityClass(recreatedWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the second Job with high priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job2)
			})

			createdWorkload2 := &kueue.Workload{}
			wlLookupKey2 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job2.Name, job2.UID), Namespace: ns.Name}

			ginkgo.By("verify the second workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, recreatedWorkloadPriorityClass.Name, highPrio, wlLookupKey2)
			})

			ginkgo.By("checking that the second workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey2, createdWorkload2)).Should(gomega.Succeed())
					g.Expect(createdWorkload2.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			job3 := testingjob.MakeJob(jobName+"3", ns.Name).
				WorkloadPriorityClass(midWorkloadPriorityClass.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			ginkgo.By("creating the third Job with mid priority", func() {
				behavioral.MustCreate(ctx, k8sClient, job3)
			})

			createdWorkload3 := &kueue.Workload{}
			wlLookupKey3 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job3.Name, job3.UID), Namespace: ns.Name}

			ginkgo.By("verify the third workload is created with workload priority class", func() {
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, midWorkloadPriorityClass.Name, midPrio, wlLookupKey3)
			})

			ginkgo.By("checking that the third workload is not admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey3, createdWorkload3)).Should(gomega.Succeed())
					g.Expect(createdWorkload3.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(kueue.WorkloadQuotaReserved, kueue.WorkloadQuotaReservedReasonWaitingForQuota))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("re-creating a WorkloadPriorityClass priority high => low", func() {
				gomega.Expect(k8sClient.Delete(ctx, recreatedWorkloadPriorityClass)).Should(gomega.Succeed())
				recreatedWorkloadPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("recreated").PriorityValue(lowPrio).Obj()
				behavioral.MustCreate(ctx, k8sClient, recreatedWorkloadPriorityClass)
			})

			ginkgo.By("checking that the third workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey3, createdWorkload3)).Should(gomega.Succeed())
					g.Expect(createdWorkload3.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking that the second workload is evicted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey2, createdWorkload2)).Should(gomega.Succeed())
					g.Expect(createdWorkload2.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadEvicted))
					g.Expect(createdWorkload2.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadPreempted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.It("Should schedule jobs as they fit in their ClusterQueue", framework.SlowSpec, func() {
		ginkgo.By("checking the first prod job starts")
		prodJob1 := testingjob.MakeJob("prod-job1", ns.Name).Queue(kueue.LocalQueueName(prodLocalQ.Name)).Request(corev1.ResourceCPU, "2").Obj()
		behavioral.MustCreate(ctx, k8sClient, prodJob1)
		lookupKey1 := types.NamespacedName{Name: prodJob1.Name, Namespace: prodJob1.Namespace}
		createdProdJob1 := &batchv1.Job{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey1, createdProdJob1)).Should(gomega.Succeed())
			g.Expect(createdProdJob1.Spec.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(createdProdJob1.Spec.Template.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(onDemandFlavor.Name))
		behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 0)
		behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 1)

		ginkgo.By("checking a second no-fit prod job does not start")
		prodJob2 := testingjob.MakeJob("prod-job2", ns.Name).Queue(kueue.LocalQueueName(prodLocalQ.Name)).Request(corev1.ResourceCPU, "5").Obj()
		behavioral.MustCreate(ctx, k8sClient, prodJob2)
		lookupKey2 := types.NamespacedName{Name: prodJob2.Name, Namespace: prodJob2.Namespace}
		createdProdJob2 := &batchv1.Job{}
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey2, createdProdJob2)).Should(gomega.Succeed())
			g.Expect(createdProdJob2.Spec.Suspend).Should(gomega.Equal(new(true)))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 1)
		behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 1)

		ginkgo.By("checking a dev job starts")
		devJob := testingjob.MakeJob("dev-job", ns.Name).Queue(kueue.LocalQueueName(devLocalQ.Name)).Request(corev1.ResourceCPU, "5").Obj()
		behavioral.MustCreate(ctx, k8sClient, devJob)
		createdDevJob := &batchv1.Job{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(devJob), createdDevJob)).Should(gomega.Succeed())
			g.Expect(createdDevJob.Spec.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(createdDevJob.Spec.Template.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(spotUntaintedFlavor.Name))
		behavioral.ExpectPendingWorkloadsMetric(devClusterQ, 0, 0)
		behavioral.ExpectAdmittedWorkloadsTotalMetric(devClusterQ, "", 1)

		ginkgo.By("checking the second prod job starts when the first finishes")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey1, createdProdJob1)).Should(gomega.Succeed())
			now := metav1.Now()
			createdProdJob1.Status.StartTime = new(now)
			createdProdJob1.Status.CompletionTime = new(now)
			createdProdJob1.Status.Conditions = append(createdProdJob1.Status.Conditions,
				batchv1.JobCondition{
					Type:               batchv1.JobSuccessCriteriaMet,
					Status:             corev1.ConditionTrue,
					LastProbeTime:      now,
					LastTransitionTime: now,
				},
				batchv1.JobCondition{
					Type:               batchv1.JobComplete,
					Status:             corev1.ConditionTrue,
					LastProbeTime:      now,
					LastTransitionTime: now,
				},
			)
			g.Expect(k8sClient.Status().Update(ctx, createdProdJob1)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey2, createdProdJob2)).Should(gomega.Succeed())
			g.Expect(createdProdJob2.Spec.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(createdProdJob2.Spec.Template.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(onDemandFlavor.Name))
		behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 0)
		behavioral.ExpectReservingActiveWorkloadsMetric(prodClusterQ, 1)
	})

	ginkgo.It("Should unsuspend job iff localQueue is in the same namespace", func() {
		ginkgo.By("create another namespace")
		ns2 := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "job-")
		defer func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns2)).To(gomega.Succeed())
		}()

		ginkgo.By("create a localQueue located in a different namespace as the job")
		ns2LocalQ := utiltestingapi.MakeLocalQueue("local-queue", ns2.Name).Obj()
		ns2LocalQ.Spec.ClusterQueue = kueue.ClusterQueueReference(prodClusterQ.Name)

		ginkgo.By("create a job")
		prodJob := testingjob.MakeJob("prod-job", ns.Name).Queue(kueue.LocalQueueName(ns2LocalQ.Name)).Request(corev1.ResourceCPU, "2").Obj()
		behavioral.MustCreate(ctx, k8sClient, prodJob)

		ginkgo.By("job should be suspend")
		lookupKey := types.NamespacedName{Name: prodJob.Name, Namespace: prodJob.Namespace}
		createdProdJob := &batchv1.Job{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdProdJob)).Should(gomega.Succeed())
			g.Expect(createdProdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("creating another localQueue of the same name and in the same namespace as the job")
		localQ := utiltestingapi.MakeLocalQueue(ns2LocalQ.Name, ns.Name).ClusterQueue(prodClusterQ.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQ)

		ginkgo.By("job should be unsuspended and NodeSelector properly set")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdProdJob)).Should(gomega.Succeed())
			g.Expect(createdProdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		runningSelector := maps.Clone(createdProdJob.Spec.Template.Spec.NodeSelector)

		gomega.Expect(runningSelector).To(gomega.Equal(map[string]string{instanceKey: "on-demand"}))
	})

	ginkgo.When("The workload's admission is removed", func() {
		ginkgo.It("Should restore the original node selectors", func() {
			localQueue := utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(prodClusterQ.Name).Obj()
			job := testingjob.MakeJob(jobName, ns.Name).Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "2").Obj()
			lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
			createdJob := &batchv1.Job{}

			ginkgo.By("create a job", func() {
				behavioral.MustCreate(ctx, k8sClient, job)
			})

			ginkgo.By("job should be suspend", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			// backup the podSet's node selector
			originalNodeSelector := createdJob.Spec.Template.Spec.NodeSelector

			ginkgo.By("create a localQueue", func() {
				behavioral.MustCreate(ctx, k8sClient, localQueue)
			})

			ginkgo.By("job should be unsuspended", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("the node selector should be updated", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Template.Spec.NodeSelector).ShouldNot(gomega.Equal(originalNodeSelector))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("delete the localQueue to prevent readmission", func() {
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
			})

			ginkgo.By("clear the workload's admission to stop the job", func() {
				wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: job.Namespace}
				wl := utiltestingapi.MakeWorkload(wlKey.Name, wlKey.Namespace).Obj()
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, nil)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
			})

			ginkgo.By("the node selector should be restored", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Template.Spec.NodeSelector).Should(gomega.Equal(originalNodeSelector))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("The workload is deleted while admitted", func() {
		ginkgo.It("Should restore the original node selectors", func() {
			localQueue := utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(prodClusterQ.Name).Obj()
			job := testingjob.MakeJob(jobName, ns.Name).Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "2").Suspend(false).Obj()
			lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
			createdJob := &batchv1.Job{}

			ginkgo.By("create a job", func() {
				behavioral.MustCreate(ctx, k8sClient, job)
			})

			ginkgo.By("job should be suspend", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			// backup the podSet's node selector
			originalNodeSelector := createdJob.Spec.Template.Spec.NodeSelector

			ginkgo.By("create a localQueue", func() {
				behavioral.MustCreate(ctx, k8sClient, localQueue)
			})

			ginkgo.By("job should be unsuspended", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("the node selector should be updated", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Template.Spec.NodeSelector).ShouldNot(gomega.Equal(originalNodeSelector))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("delete the localQueue to prevent readmission", func() {
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
			})

			ginkgo.By("deleting the workload", func() {
				wl := &kueue.Workload{}
				wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: job.Namespace}
				gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				gomega.Expect(k8sClient.Delete(ctx, wl)).Should(gomega.Succeed())
			})

			ginkgo.By("the node selector should be restored", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Template.Spec.NodeSelector).Should(gomega.Equal(originalNodeSelector))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("The job is deleted while admitted", func() {
		ginkgo.It("Its workload finalizer should be removed", func() {
			localQueue := utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(prodClusterQ.Name).Obj()
			job := testingjob.MakeJob(jobName, ns.Name).Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "2").Suspend(false).Obj()
			lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
			createdJob := &batchv1.Job{}

			ginkgo.By("create a job", func() {
				behavioral.MustCreate(ctx, k8sClient, job)
			})

			ginkgo.By("job should be suspend", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("create a localQueue", func() {
				behavioral.MustCreate(ctx, k8sClient, localQueue)
			})

			ginkgo.By("job should be unsuspended", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: job.Namespace}
			ginkgo.By("checking the finalizer is set", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					wl := &kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
					g.Expect(wl.Finalizers).Should(gomega.ContainElement(kueue.ResourceInUseFinalizerName))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("deleting the job", func() {
				ginkgo.DeferCleanup(func() {
					gomega.Eventually(func(g gomega.Gomega) {
						gotJob := &batchv1.Job{}
						err := k8sClient.Get(ctx, lookupKey, gotJob)
						if apierrors.IsNotFound(err) {
							return
						}
						g.Expect(err).Should(gomega.Succeed())
						if controllerutil.RemoveFinalizer(gotJob, metav1.FinalizerOrphanDependents) {
							g.Expect(client.IgnoreNotFound(k8sClient.Update(ctx, gotJob))).Should(gomega.Succeed())
						}
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
				gomega.Expect(k8sClient.Delete(ctx, job)).Should(gomega.Succeed())
			})

			ginkgo.By("checking that job has orphan finalizer", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, job)).Should(gomega.Succeed())
					g.Expect(job.Finalizers).Should(gomega.ContainElement(metav1.FinalizerOrphanDependents))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			wl := &kueue.Workload{}

			ginkgo.By("checking that its workloads finalizer still exists", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
					g.Expect(wl.Finalizers).Should(gomega.ContainElement(kueue.ResourceInUseFinalizerName))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed(), behavioral.AssertMsg("", wl))
			})

			ginkgo.By("removing orphan finalizer", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, job)).Should(gomega.Succeed())
					if controllerutil.RemoveFinalizer(job, metav1.FinalizerOrphanDependents) {
						g.Expect(k8sClient.Update(ctx, job)).Should(gomega.Succeed())
					}
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking that its workloads finalizer is removed", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
					g.Expect(wl.Finalizers).ShouldNot(gomega.ContainElement(kueue.ResourceInUseFinalizerName))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.It("Should allow reclaim of resources that are no longer needed", framework.SlowSpec, func() {
		job1 := testingjob.MakeJob("job1", ns.Name).Queue(kueue.LocalQueueName(prodLocalQ.Name)).
			Request(corev1.ResourceCPU, "2").
			Completions(5).
			Parallelism(2).
			Obj()
		lookupKey1 := types.NamespacedName{Name: job1.Name, Namespace: job1.Namespace}

		ginkgo.By("checking the first job starts", func() {
			behavioral.MustCreate(ctx, k8sClient, job1)
			createdJob1 := &batchv1.Job{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey1, createdJob1)).Should(gomega.Succeed())
				g.Expect(createdJob1.Spec.Suspend).Should(gomega.Equal(new(false)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(createdJob1.Spec.Template.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(onDemandFlavor.Name))
			behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 1)
		})

		job2 := testingjob.MakeJob("job2", ns.Name).Queue(kueue.LocalQueueName(prodLocalQ.Name)).Request(corev1.ResourceCPU, "3").Obj()
		lookupKey2 := types.NamespacedName{Name: job2.Name, Namespace: job2.Namespace}

		ginkgo.By("checking a second no-fit job does not start", func() {
			behavioral.MustCreate(ctx, k8sClient, job2)
			createdJob2 := &batchv1.Job{}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey2, createdJob2)).Should(gomega.Succeed())
				g.Expect(createdJob2.Spec.Suspend).Should(gomega.Equal(new(true)))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodClusterQ, 1)
		})

		ginkgo.By("checking the second job starts when the first has less then to completions to go", func() {
			createdJob1 := &batchv1.Job{}
			gomega.Eventually(func(g gomega.Gomega) {
				gomega.Expect(k8sClient.Get(ctx, lookupKey1, createdJob1)).Should(gomega.Succeed())
				createdJob1.Status.Succeeded = 4
				g.Expect(k8sClient.Status().Update(ctx, createdJob1)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			wl := &kueue.Workload{}
			wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job1.Name, job1.UID), Namespace: job1.Namespace}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.ReclaimablePods).Should(gomega.BeComparableTo([]kueue.ReclaimablePod{{
					Name:  kueue.DefaultPodSetName,
					Count: 1,
				}}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			createdJob2 := &batchv1.Job{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey2, createdJob2)).Should(gomega.Succeed())
				g.Expect(createdJob2.Spec.Suspend).Should(gomega.Equal(new(false)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(createdJob2.Spec.Template.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(onDemandFlavor.Name))

			behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodClusterQ, 2)
		})
	})

	ginkgo.It("Should keep quota for running Pods when parallelism exceeds completions", framework.SlowSpec, func() {
		// The PodSet only reserves min(parallelism, completions) Pods, so the
		// reclaimable count must not release the quota of Pods still running.
		job1 := testingjob.MakeJob("job1", ns.Name).Queue(kueue.LocalQueueName(prodLocalQ.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(5).
			Completions(3).
			Obj()
		lookupKey1 := types.NamespacedName{Name: job1.Name, Namespace: job1.Namespace}

		ginkgo.By("checking the first job starts", func() {
			behavioral.MustCreate(ctx, k8sClient, job1)
			createdJob1 := &batchv1.Job{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey1, createdJob1)).Should(gomega.Succeed())
				g.Expect(createdJob1.Spec.Suspend).Should(gomega.Equal(new(false)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectReservingActiveWorkloadsMetric(prodClusterQ, 1)
		})

		job2 := testingjob.MakeJob("job2", ns.Name).Queue(kueue.LocalQueueName(prodLocalQ.Name)).Request(corev1.ResourceCPU, "4").Obj()
		lookupKey2 := types.NamespacedName{Name: job2.Name, Namespace: job2.Namespace}

		ginkgo.By("checking a second no-fit job does not start", func() {
			behavioral.MustCreate(ctx, k8sClient, job2)
			createdJob2 := &batchv1.Job{}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey2, createdJob2)).Should(gomega.Succeed())
				g.Expect(createdJob2.Spec.Suspend).Should(gomega.Equal(new(true)))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 1)
		})

		ginkgo.By("checking the second job still does not start once one pod of the first job succeeds", func() {
			createdJob1 := &batchv1.Job{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey1, createdJob1)).Should(gomega.Succeed())
				createdJob1.Status.Succeeded = 1
				g.Expect(k8sClient.Status().Update(ctx, createdJob1)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			wl := &kueue.Workload{}
			wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job1.Name, job1.UID), Namespace: job1.Namespace}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.ReclaimablePods).Should(gomega.BeComparableTo([]kueue.ReclaimablePod{{
					Name:  kueue.DefaultPodSetName,
					Count: 1,
				}}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			createdJob2 := &batchv1.Job{}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey2, createdJob2)).Should(gomega.Succeed())
				g.Expect(createdJob2.Spec.Suspend).Should(gomega.Equal(new(true)))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodClusterQ, 1)
		})
	})

	ginkgo.It("Should reclaim quota for permanently failed indexes", framework.SlowSpec, func() {
		// Regression for kueue#13482: permanently failed indexes cannot run
		// again, so retaining their quota over-reserves the ClusterQueue.
		testJob := testingjob.MakeJob("failed-indexes", ns.Name).
			Queue(kueue.LocalQueueName(prodLocalQ.Name)).
			Request(corev1.ResourceCPU, "100m").
			Indexed(true).
			Parallelism(3).
			Completions(3).
			BackoffLimitPerIndex(1).
			Obj()
		testJob.Spec.MaxFailedIndexes = new(int32(3))

		ginkgo.By("creating and admitting the job")
		behavioral.MustCreate(ctx, k8sClient, testJob)
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			g.Expect(workload.IsAdmitted(&workloads.Items[0])).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("waiting for the admitted job to reserve its full quota")
		gomega.Eventually(func(g gomega.Gomega) {
			cq := &kueue.ClusterQueue{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(prodClusterQ), cq)).Should(gomega.Succeed())
			g.Expect(cq.Status.FlavorsUsage).Should(gomega.ContainElement(kueue.FlavorUsage{
				Name: kueue.ResourceFlavorReference(onDemandFlavor.Name),
				Resources: []kueue.ResourceUsage{{
					Name:     corev1.ResourceCPU,
					Total:    resource.MustParse("300m"),
					Borrowed: resource.MustParse("0"),
				}},
			}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("recording a failed attempt that can still be retried")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Status.Active = 2
			testJob.Status.Failed = 1
			g.Expect(k8sClient.Status().Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("retaining quota for the retryable index")
		gomega.Consistently(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			g.Expect(workloads.Items[0].Status.ReclaimablePods).Should(gomega.BeEmpty())

			cq := &kueue.ClusterQueue{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(prodClusterQ), cq)).Should(gomega.Succeed())
			g.Expect(cq.Status.FlavorsUsage).Should(gomega.ContainElement(kueue.FlavorUsage{
				Name: kueue.ResourceFlavorReference(onDemandFlavor.Name),
				Resources: []kueue.ResourceUsage{{
					Name:     corev1.ResourceCPU,
					Total:    resource.MustParse("300m"),
					Borrowed: resource.MustParse("0"),
				}},
			}))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("marking one index completed and one permanently failed")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Status.Active = 1
			testJob.Status.Succeeded = 1
			testJob.Status.Failed = 2
			testJob.Status.CompletedIndexes = "0"
			testJob.Status.FailedIndexes = new("1")
			g.Expect(k8sClient.Status().Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("reclaiming both terminal indexes and retaining quota for the active index")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			g.Expect(workloads.Items[0].Status.ReclaimablePods).Should(gomega.BeComparableTo([]kueue.ReclaimablePod{
				{Name: kueue.DefaultPodSetName, Count: 2},
			}))

			cq := &kueue.ClusterQueue{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(prodClusterQ), cq)).Should(gomega.Succeed())
			g.Expect(cq.Status.FlavorsUsage).Should(gomega.ContainElement(kueue.FlavorUsage{
				Name: kueue.ResourceFlavorReference(onDemandFlavor.Name),
				Resources: []kueue.ResourceUsage{{
					Name:     corev1.ResourceCPU,
					Total:    resource.MustParse("100m"),
					Borrowed: resource.MustParse("0"),
				}},
			}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should readmit preempted Job with priorityClass in alternative flavor", func() {
		highPriorityClass := utiltesting.MakePriorityClass("high").PriorityValue(100).Obj()
		behavioral.MustCreate(ctx, k8sClient, highPriorityClass)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(k8sClient.Delete(ctx, highPriorityClass)).To(gomega.Succeed())
		})

		lowJobKey := types.NamespacedName{Name: "low", Namespace: ns.Name}
		ginkgo.By("Low priority job is unsuspended and has nodeSelector", func() {
			job := testingjob.MakeJob("low", ns.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Parallelism(5).
				Request(corev1.ResourceCPU, "1").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			behavioral.ExpectJobUnsuspendedWithNodeSelectors(ctx, k8sClient, lowJobKey, map[string]string{
				instanceKey: "spot-untainted",
			})
		})

		ginkgo.By("High priority job preempts low priority job", func() {
			job := testingjob.MakeJob("high", ns.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				PriorityClass("high").
				Parallelism(5).
				Request(corev1.ResourceCPU, "1").
				NodeSelector(instanceKey, "spot-untainted"). // target the same flavor to cause preemption
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			highJobKey := types.NamespacedName{Name: "high", Namespace: ns.Name}
			behavioral.ExpectJobUnsuspendedWithNodeSelectors(ctx, k8sClient, highJobKey, map[string]string{
				instanceKey: "spot-untainted",
			})
		})

		ginkgo.By("Preempted job should be admitted on second flavor", func() {
			behavioral.ExpectJobUnsuspendedWithNodeSelectors(ctx, k8sClient, lowJobKey, map[string]string{
				instanceKey: "on-demand",
			})
		})
	})

	ginkgo.It("Should readmit preempted Job with workloadPriorityClass in alternative flavor", func() {
		highWorkloadPriorityClass := utiltestingapi.MakeWorkloadPriorityClass("high-workload").PriorityValue(100).Obj()
		behavioral.MustCreate(ctx, k8sClient, highWorkloadPriorityClass)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(k8sClient.Delete(ctx, highWorkloadPriorityClass)).To(gomega.Succeed())
		})

		lowJobKey := types.NamespacedName{Name: "low", Namespace: ns.Name}
		ginkgo.By("Low priority job is unsuspended and has nodeSelector", func() {
			job := testingjob.MakeJob("low", ns.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				Parallelism(5).
				Request(corev1.ResourceCPU, "1").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			behavioral.ExpectJobUnsuspendedWithNodeSelectors(ctx, k8sClient, lowJobKey, map[string]string{
				instanceKey: "spot-untainted",
			})
		})

		ginkgo.By("High priority job preempts low priority job", func() {
			job := testingjob.MakeJob("high", ns.Name).
				Queue(kueue.LocalQueueName(devLocalQ.Name)).
				WorkloadPriorityClass("high-workload").
				Parallelism(5).
				Request(corev1.ResourceCPU, "1").
				NodeSelector(instanceKey, "spot-untainted"). // target the same flavor to cause preemption
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			highJobKey := types.NamespacedName{Name: "high", Namespace: ns.Name}
			behavioral.ExpectJobUnsuspendedWithNodeSelectors(ctx, k8sClient, highJobKey, map[string]string{
				instanceKey: "spot-untainted",
			})
		})

		ginkgo.By("Preempted job should be admitted on second flavor", func() {
			behavioral.ExpectJobUnsuspendedWithNodeSelectors(ctx, k8sClient, lowJobKey, map[string]string{
				instanceKey: "on-demand",
			})
		})
	})

	ginkgo.It("Should schedule jobs with partial admission", framework.SlowSpec, func() {
		job1 := testingjob.MakeJob("job1", ns.Name).
			Queue(kueue.LocalQueueName(prodLocalQ.Name)).
			Parallelism(5).
			Completions(6).
			Request(corev1.ResourceCPU, "2").
			Obj()
		jobKey := types.NamespacedName{Name: job1.Name, Namespace: job1.Namespace}

		ginkgo.By("creating the job")
		behavioral.MustCreate(ctx, k8sClient, job1)
		wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job1.Name, job1.UID), Namespace: job1.Namespace}

		createdJob := &batchv1.Job{}
		ginkgo.By("the job should stay suspended", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, createdJob)).Should(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("enable partial admission", func() {
			gomega.Expect(k8sClient.Get(ctx, jobKey, createdJob)).Should(gomega.Succeed())
			if createdJob.Annotations == nil {
				createdJob.Annotations = map[string]string{
					workloadjob.JobMinParallelismAnnotation: "1",
				}
			} else {
				createdJob.Annotations[workloadjob.JobMinParallelismAnnotation] = "1"
			}

			gomega.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
		})

		wl := &kueue.Workload{}
		ginkgo.By("the job should be unsuspended with a lower parallelism", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, createdJob)).Should(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(*createdJob.Spec.Parallelism).To(gomega.BeEquivalentTo(2))

			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			gomega.Expect(wl.Spec.PodSets[0].MinCount).ToNot(gomega.BeNil())
			gomega.Expect(*wl.Spec.PodSets[0].MinCount).To(gomega.BeEquivalentTo(1))
		})

		ginkgo.By("checking the clusterqueue usage", func() {
			updateCq := &kueue.ClusterQueue{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(prodClusterQ), updateCq)).Should(gomega.Succeed())
				g.Expect(updateCq.Status.FlavorsUsage).To(gomega.ContainElement(kueue.FlavorUsage{
					Name: "on-demand",
					Resources: []kueue.ResourceUsage{
						{
							Name:     corev1.ResourceCPU,
							Total:    resource.MustParse("4"),
							Borrowed: resource.MustParse("0"),
						},
					},
				}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("delete the localQueue to prevent readmission", func() {
			gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, prodLocalQ)).Should(gomega.Succeed())
		})

		ginkgo.By("clear the workloads admission to stop the job", func() {
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, nil)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
		})

		ginkgo.By("job should be suspended and its parallelism restored", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, createdJob)).Should(gomega.Succeed())
				g.Expect(createdJob.Annotations[workloadjob.StoppingAnnotation]).ToNot(gomega.Equal("true"))
				g.Expect(ptr.Deref(createdJob.Spec.Suspend, false)).To(gomega.BeTrue(), "the job should be suspended")
				g.Expect(ptr.Deref(createdJob.Spec.Parallelism, 0)).To(gomega.BeEquivalentTo(5))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should set the flavor's node selectors if the job is admitted by pods count only", func() {
		ginkgo.By("Creating a job with no requests, will set the resource flavors selectors when admitted ", func() {
			job := testingjob.MakeJob("job", ns.Name).
				Queue(kueue.LocalQueueName(podsLocalQ.Name)).
				Parallelism(2).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)
			behavioral.ExpectJobUnsuspendedWithNodeSelectors(ctx, k8sClient, client.ObjectKeyFromObject(job), map[string]string{
				instanceKey: "on-demand",
			})
		})
	})

	ginkgo.It("Should schedule updated job and update the workload", func() {
		job := testingjob.MakeJob(jobName, ns.Name).Queue(kueue.LocalQueueName(prodLocalQ.Name)).Request(corev1.ResourceCPU, "3").Parallelism(2).Suspend(false).Obj()
		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		createdJob := &batchv1.Job{}

		ginkgo.By("creating the job that doesn't fit", func() {
			behavioral.MustCreate(ctx, k8sClient, job)
		})

		ginkgo.By("job should be suspend", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
		createdWorkload := behavioral.AwaitAndVerifyCreatedWorkload(ctx, k8sClient, wlLookupKey, createdJob)
		createdTime := createdWorkload.CreationTimestamp

		ginkgo.By("updating the job", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
				createdJob.Spec.Parallelism = new(int32(1))
				g.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		createdWorkload = behavioral.AwaitAndVerifyCreatedWorkload(ctx, k8sClient, wlLookupKey, createdJob)

		ginkgo.By("updated job should be unsuspended", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("updated workload should have the same created timestamp", func() {
			gomega.Expect(createdWorkload.CreationTimestamp).Should(gomega.Equal(createdTime))
		})
	})

	ginkgo.It("Should keep the priority boost of the workload when the updated job updates the workload", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PriorityBoost, true)

		job := testingjob.MakeJob(jobName, ns.Name).Queue(kueue.LocalQueueName(prodLocalQ.Name)).Request(corev1.ResourceCPU, "3").Parallelism(2).Suspend(false).Obj()
		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		createdJob := &batchv1.Job{}

		ginkgo.By("creating the job that doesn't fit", func() {
			behavioral.MustCreate(ctx, k8sClient, job)
		})

		ginkgo.By("job should be suspend", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
		createdWorkload := behavioral.AwaitAndVerifyCreatedWorkload(ctx, k8sClient, wlLookupKey, createdJob)

		ginkgo.By("setting a priority boost on the workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				createdWorkload.Spec.PriorityBoost = new(int32(100))
				g.Expect(k8sClient.Update(ctx, createdWorkload)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("updating the job", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
				createdJob.Spec.Parallelism = new(int32(1))
				g.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("updated workload should have the new pod count and the same priority boost", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				g.Expect(createdWorkload.Spec.PodSets[0].Count).Should(gomega.Equal(int32(1)))
				g.Expect(createdWorkload.Spec.PriorityBoost).Should(gomega.HaveValue(gomega.Equal(int32(100))))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Suspend a running Job without requeuing through Workload's spec.active field", func() {
		ginkgo.It("Should not readmit a job to the queue after Active is changed to false", func() {
			sampleJob := testingjob.MakeJob("job1", ns.Name).Queue(kueue.LocalQueueName(prodLocalQ.Name)).Request(corev1.ResourceCPU, "2").Obj()
			lookupKey1 := types.NamespacedName{Name: sampleJob.Name, Namespace: sampleJob.Namespace}
			wll := &kueue.Workload{}

			ginkgo.By("checking the job starts")
			behavioral.MustCreate(ctx, k8sClient, sampleJob)

			createdJob := &batchv1.Job{}
			wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(sampleJob.Name, sampleJob.UID), Namespace: sampleJob.Namespace}

			ginkgo.By("checking the job's suspend field is false and the workload is admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey1, sampleJob)).Should(gomega.Succeed())
				g.Expect(sampleJob.Spec.Suspend).To(gomega.Equal(new(false)))
				g.Expect(k8sClient.Get(ctx, wlKey, wll)).Should(gomega.Succeed())
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wll)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Change the Active field to suspend the job and check the job remains suspended and the workload unadmitted")
			// Changing Active to false
			wll.Spec.Active = new(false)
			gomega.Expect(k8sClient.Update(ctx, wll)).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wll)).Should(gomega.Succeed())
				g.Expect(wll.Spec.Active).ShouldNot(gomega.BeNil())
				g.Expect(*wll.Spec.Active).Should(gomega.BeFalse())
				g.Expect(wll.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadDeactivated,
						Message: "The workload is deactivated",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionFalse,
						Reason:  "NoReservation",
						Message: "The workload has no reservation",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadDeactivated,
						Message: "The workload is deactivated",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadRequeued,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadDeactivated,
						Message: "The workload is deactivated",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("checking a second job starts after first job is suspended")
			sampleJob2 := testingjob.MakeJob("job2", ns.Name).Queue(kueue.LocalQueueName(prodLocalQ.Name)).Request(corev1.ResourceCPU, "2").Obj()

			lookupKey2 := types.NamespacedName{Name: sampleJob2.Name, Namespace: sampleJob2.Namespace}
			wll2 := &kueue.Workload{}

			behavioral.MustCreate(ctx, k8sClient, sampleJob2)
			wlKey2 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(sampleJob2.Name, sampleJob2.UID), Namespace: sampleJob2.Namespace}

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey2, sampleJob2)).Should(gomega.Succeed())
				g.Expect(sampleJob2.Spec.Suspend).To(gomega.Equal(new(false)))
				g.Expect(k8sClient.Get(ctx, wlKey2, wll2)).Should(gomega.Succeed())
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wll2)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			// Checking job stays suspended
			ginkgo.By("checking job is suspended")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey1, createdJob)).Should(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("checking the first job and workload stay suspended and unadmitted")
			gomega.Consistently(func(g gomega.Gomega) {
				// Job should stay suspended.
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sampleJob.Name, Namespace: sampleJob.Namespace}, createdJob)).
					Should(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).To(gomega.Equal(new(true)))

				// Workload should stay unadmitted.
				g.Expect(k8sClient.Get(ctx, wlKey, wll)).Should(gomega.Succeed())
				g.Expect(wll.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadEvicted, "Deactivated"))
				g.Expect(wll.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(kueue.WorkloadQuotaReserved, kueue.WorkloadDeactivated))
				g.Expect(wll.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(kueue.WorkloadAdmitted, "NoReservation"))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("checking the first job becomes unsuspended after we update the Active field back to true")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wll)).Should(gomega.Succeed())
				wll.Spec.Active = new(true)
				g.Expect(k8sClient.Update(ctx, wll)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wll)).Should(gomega.Succeed())
				g.Expect(wll.Spec.Active).ShouldNot(gomega.BeNil())
				g.Expect(*wll.Spec.Active).Should(gomega.BeTrue())
				g.Expect(wll.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionTrue,
						Reason:  "QuotaReserved",
						Message: "Quota reserved in ClusterQueue prod-cq",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionTrue,
						Reason:  "Admitted",
						Message: "The workload is admitted",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionFalse,
						Reason:  "QuotaReserved",
						Message: "Previously: The workload is deactivated",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadRequeued,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadReactivated,
						Message: "The workload was reactivated",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sampleJob.Name, Namespace: sampleJob.Namespace}, createdJob)).
					Should(gomega.Succeed())
				g.Expect(sampleJob.Spec.Suspend).To(gomega.Equal(new(false)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Shouldn't admit deactivated Workload after manager restart", framework.SlowSpec, func() {
		job := testingjob.MakeJob("job", ns.Name).
			Queue(kueue.LocalQueueName(prodLocalQ.Name)).
			Request(corev1.ResourceCPU, "2").
			Obj()

		ginkgo.By("Creating a Job", func() {
			behavioral.MustCreate(ctx, k8sClient, job)
		})

		wl := &kueue.Workload{}
		wlKey := types.NamespacedName{
			Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
			Namespace: job.Namespace,
		}

		ginkgo.By("Checking that the Workload is admitted", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(wl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 1)
		})

		ginkgo.By("Deactivate the Workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				wl.Spec.Active = new(false)
				g.Expect(k8sClient.Update(ctx, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the Workload is deactivated and evicted", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.IsActive(wl)).To(gomega.BeFalse())
				g.Expect(workload.IsEvicted(wl)).To(gomega.BeTrue())
				g.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Restarting the manager", func() {
			restartManager()
		})

		ginkgo.By("Checking that the Workload is not admitted after restart the manager", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
				g.Expect(workload.IsEvicted(wl)).To(gomega.BeTrue())
				// Using short intervals to make it likely to fail if the conditions flip
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			// NOTE: controller restart in integration tests does not reset the metrics
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 1)
		})
	})

	ginkgo.When("the cluster queue has admission check and workload priority class", func() {
		var (
			highPriorityClass *kueue.WorkloadPriorityClass
			lowPriorityClass  *kueue.WorkloadPriorityClass
			admissionCheck    *kueue.AdmissionCheck
			resourceFlavor    *kueue.ResourceFlavor
			clusterQueue      *kueue.ClusterQueue
			localQueue        *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			highPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("high").PriorityValue(highPriorityValue).Obj()
			behavioral.MustCreate(ctx, k8sClient, highPriorityClass)

			lowPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("low").PriorityValue(priorityValue).Obj()
			behavioral.MustCreate(ctx, k8sClient, lowPriorityClass)

			admissionCheck = utiltestingapi.MakeAdmissionCheck("ac").ControllerName("ac-controller").Obj()
			behavioral.MustCreate(ctx, k8sClient, admissionCheck)

			behavioral.SetAdmissionCheckActive(ctx, k8sClient, admissionCheck, metav1.ConditionTrue)

			resourceFlavor = utiltestingapi.MakeResourceFlavor("rf").NodeLabel(instanceKey, "on-demand").Obj()
			behavioral.MustCreate(ctx, k8sClient, resourceFlavor)

			clusterQueue = utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj(),
				).
				AdmissionChecks("ac").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
				}).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, localQueue)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, localQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, admissionCheck, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lowPriorityClass, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, highPriorityClass, true)
		})

		ginkgo.It("Should readmit preempted Job with priorityClass in alternative flavor with admission check", func() {
			lowJob := testingjob.MakeJob("low", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				WorkloadPriorityClass(lowPriorityClass.Name).
				Parallelism(5).
				Request(corev1.ResourceCPU, "1").
				Suspend(false).
				Obj()
			ginkgo.By("Creating a low priority job", func() {
				behavioral.MustCreate(ctx, k8sClient, lowJob)
			})

			ginkgo.By("Verifying the low priority job is suspended", func() {
				createdJob := &batchv1.Job{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lowJob), createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			createdLowWorkload := &kueue.Workload{}
			lowWlLookupKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(lowJob.Name, lowJob.UID),
				Namespace: ns.Name,
			}
			ginkgo.By("Verifying the created low priority workload is quota reserved", func() {
				behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, clusterQueue.Name, lowWlLookupKey)
			})

			ginkgo.By("Setting ready for admission checks in low priority workload", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lowWlLookupKey, createdLowWorkload)).To(gomega.Succeed())
					workloadpatching.SetAdmissionCheckState(&createdLowWorkload.Status.AdmissionChecks, kueue.AdmissionCheckState{
						Name:  kueue.AdmissionCheckReference(admissionCheck.Name),
						State: kueue.CheckStateReady,
					}, behavioral.RealClock)
					g.Expect(k8sClient.Status().Update(ctx, createdLowWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			behavioral.ExpectAdmissionChecksWaitTimeMetric(clusterQueue, lowPriorityClass.Name, 1)
			behavioral.ExpectAdmissionChecksWaitTimeMetric(clusterQueue, highPriorityClass.Name, 0)
			behavioral.ExpectLQAdmissionChecksWaitTimeMetric(localQueue, lowPriorityClass.Name, 1)
			behavioral.ExpectLQAdmissionChecksWaitTimeMetric(localQueue, highPriorityClass.Name, 0)

			highJob := testingjob.MakeJob("high", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				WorkloadPriorityClass(highPriorityClass.Name).
				Parallelism(5).
				Request(corev1.ResourceCPU, "1").
				Suspend(false).
				Obj()
			ginkgo.By("Creating a high priority job", func() {
				behavioral.MustCreate(ctx, k8sClient, highJob)
			})

			ginkgo.By("Verifying the high priority job is suspended", func() {
				createdJob := &batchv1.Job{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(highJob), createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			createdHighWorkload := &kueue.Workload{}
			highWlLookupKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(highJob.Name, highJob.UID),
				Namespace: ns.Name,
			}
			ginkgo.By("Verifying the created high priority workload is quota reserved", func() {
				behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, clusterQueue.Name, highWlLookupKey)
			})

			ginkgo.By("Setting ready for admission checks in high priority workload", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, highWlLookupKey, createdHighWorkload)).To(gomega.Succeed())
					workloadpatching.SetAdmissionCheckState(&createdHighWorkload.Status.AdmissionChecks, kueue.AdmissionCheckState{
						Name:  kueue.AdmissionCheckReference(admissionCheck.Name),
						State: kueue.CheckStateReady,
					}, behavioral.RealClock)
					g.Expect(k8sClient.Status().Update(ctx, createdHighWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			behavioral.ExpectAdmissionChecksWaitTimeMetric(clusterQueue, lowPriorityClass.Name, 1)
			behavioral.ExpectAdmissionChecksWaitTimeMetric(clusterQueue, highPriorityClass.Name, 1)
			behavioral.ExpectLQAdmissionChecksWaitTimeMetric(localQueue, lowPriorityClass.Name, 1)
			behavioral.ExpectLQAdmissionChecksWaitTimeMetric(localQueue, highPriorityClass.Name, 1)
		})
	})
})

var _ = ginkgo.Describe("Job controller interacting with Workload controller when waitForPodsReady is enabled", func() {
	var (
		backoffBaseSeconds              int32
		backoffLimitCount               *int32
		waitForPodsReadyTimeout         metav1.Duration
		waitForPodsReadyRecoveryTimeout *metav1.Duration
		startManager                    func()
		ns                              *corev1.Namespace
		fl                              *kueue.ResourceFlavor
		cq                              *kueue.ClusterQueue
		lq                              *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		backoffBaseSeconds = 10
		backoffLimitCount = nil
		// Large enough that the cluster-level timeout never fires within a spec.
		// The per-workload annotation specs rely on this to prove the annotation
		// timeout is what triggers the eviction.
		waitForPodsReadyTimeout = metav1.Duration{Duration: 5 * time.Minute}
		waitForPodsReadyRecoveryTimeout = nil
	})

	ginkgo.JustBeforeEach(func() {
		startManager = func() {
			waitForPodsReady := &configapi.WaitForPodsReady{
				BlockAdmission: new(true),
				Timeout:        waitForPodsReadyTimeout,
				RequeuingStrategy: &configapi.RequeuingStrategy{
					Timestamp:          new(configapi.EvictionTimestamp),
					BackoffBaseSeconds: new(backoffBaseSeconds),
					BackoffLimitCount:  backoffLimitCount,
				},
				RecoveryTimeout: waitForPodsReadyRecoveryTimeout,
			}
			fwk.StartManagerForSpec(ctx, cfg, managerAndControllersSetup(
				false,
				false,
				&configapi.Configuration{WaitForPodsReady: waitForPodsReady},
				jobframework.WithWaitForPodsReady(waitForPodsReady),
			))
		}
		startManager()

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")

		fl = utiltestingapi.MakeResourceFlavor("fl").Obj()
		behavioral.MustCreate(ctx, k8sClient, fl)

		cq = utiltestingapi.MakeClusterQueue("cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("fl").Resource(corev1.ResourceCPU, "10").Obj()).Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)

		lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)
	})

	ginkgo.JustAfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, fl, true)
	})

	ginkgo.When("long backoffBaseSeconds and tiny waitForPodsReady.timeout", func() {
		ginkgo.BeforeEach(func() {
			waitForPodsReadyTimeout = metav1.Duration{Duration: behavioral.TinyTimeout}
		})

		ginkgo.It("should evict workload due waitForPodsReady.timeout", func() {
			ginkgo.By("creating job")
			job := testingjob.MakeJob("job", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Request(corev1.ResourceCPU, "2").Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wl := &kueue.Workload{}
			wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: job.Namespace}

			ginkgo.By("setting quota reservation")
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).Obj())

			ginkgo.By("checking the workload is evicted")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadWaitForStart,
						Message: "Not all pods are ready or succeeded",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
						Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
						Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionFalse,
						Reason:  "NoReservation",
						Message: "The workload has no reservation",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadRequeued,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
						Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("an elastic Job using the default atomic strategy is scaled up while the replacement Workload is pending", func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp, false)
			waitForPodsReadyTimeout = metav1.Duration{Duration: 10 * time.Minute}
		})

		ginkgo.It("should keep PodsReady based on the admitted replica count", func() {
			testJob := testingjob.MakeJob("elastic-job", ns.Name).
				SetAnnotation(pkgconstants.ElasticJobAnnotation, "true").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").
				Parallelism(5).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, testJob)

			jobKey := client.ObjectKeyFromObject(testJob)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, testJob)).Should(gomega.Succeed())
				g.Expect(testJob.UID).ShouldNot(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			var workloads kueue.WorkloadList
			var workloadKey types.NamespacedName
			var admittedWorkload kueue.Workload
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.List(ctx, &workloads, client.InNamespace(ns.Name),
					client.MatchingLabels{constants.JobUIDLabel: string(testJob.UID)})).Should(gomega.Succeed())
				g.Expect(workloads.Items).Should(gomega.HaveLen(1))
				admittedWorkload = workloads.Items[0]
				workloadKey = client.ObjectKeyFromObject(&admittedWorkload)
				g.Expect(admittedWorkload.Spec.PodSets[0].Count).Should(gomega.Equal(int32(5)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "fl", "1").
					Count(5).
					Obj()).
				Obj()
			integration.SetQuotaReservation(ctx, k8sClient, workloadKey, admission)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)

			ginkgo.By("reporting the admitted replicas as ready")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, testJob)).Should(gomega.Succeed())
				testJob.Status.Active = 5
				testJob.Status.Ready = new(int32(5))
				g.Expect(k8sClient.Status().Update(ctx, testJob)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, workloadKey, &admittedWorkload)).Should(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionTrue(admittedWorkload.Status.Conditions, kueue.WorkloadPodsReady)).Should(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("restarting Kueue with a short PodsReady timeout")
			fwk.StopManager(ctx)
			waitForPodsReadyTimeout = metav1.Duration{Duration: 100 * time.Millisecond}
			startManager()

			ginkgo.By("scaling the Job while the replacement waits for admission")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, testJob)).Should(gomega.Succeed())
				testJob.Spec.Parallelism = new(int32(10))
				g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			pendingWorkload := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, &admittedWorkload)
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, testJob)).Should(gomega.Succeed())
				g.Expect(k8sClient.Get(ctx, workloadKey, &admittedWorkload)).Should(gomega.Succeed())
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pendingWorkload), pendingWorkload)).Should(gomega.Succeed())

				g.Expect(testJob.Spec.Suspend).Should(gomega.Equal(new(false)))
				g.Expect(admittedWorkload.Spec.PodSets[0].Count).Should(gomega.Equal(int32(5)))
				g.Expect(workload.IsAdmitted(&admittedWorkload)).Should(gomega.BeTrue())
				g.Expect(apimeta.IsStatusConditionTrue(admittedWorkload.Status.Conditions, kueue.WorkloadPodsReady)).Should(gomega.BeTrue())
				g.Expect(workload.IsEvicted(&admittedWorkload)).Should(gomega.BeFalse())

				g.Expect(pendingWorkload.Spec.PodSets[0].Count).Should(gomega.Equal(int32(10)))
				g.Expect(workload.IsAdmitted(pendingWorkload)).Should(gomega.BeFalse())
				g.Expect(apimeta.FindStatusCondition(pendingWorkload.Status.Conditions, kueue.WorkloadPodsReady)).Should(gomega.BeNil())
			}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Job is running and a pod fails without .recoveryTimeout configured", func() {
		ginkgo.It("shouldn't evict workload due waitForPodsReady.recoveryTimeout", func() {
			ginkgo.By("creating job")
			job := testingjob.MakeJob("job", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Request(corev1.ResourceCPU, "2").Obj()
			behavioral.MustCreate(ctx, k8sClient, job)
			jobKey := client.ObjectKeyFromObject(job)

			wl := &kueue.Workload{}
			wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: job.Namespace}

			ginkgo.By("setting quota reservation")
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).Obj())

			ginkgo.By("waiting for the job to be unsuspended")
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)

			ginkgo.By("setting all job's pods to be ready")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, job)).Should(gomega.Succeed())
				job.Status.Active = 1
				job.Status.Ready = new(int32(1))
				g.Expect(k8sClient.Status().Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("ensuring workload has PodsReady=True condition")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).Should(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadStarted,
						Message: "All pods reached readiness and the workload is running",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("failing one pod")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, job)).Should(gomega.Succeed())
				job.Status.Active = 0
				job.Status.Ready = new(int32(0))
				job.Status.Failed = 1
				g.Expect(k8sClient.Status().Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("checking the workload is still admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("A tiny recoveryTimeout is configured and a pod fails", func() {
		ginkgo.BeforeEach(func() {
			waitForPodsReadyRecoveryTimeout = &metav1.Duration{Duration: behavioral.TinyTimeout}
		})

		ginkgo.It("should evict workload due waitForPodsReady.recoveryTimeout", func() {
			ginkgo.By("creating job")
			job := testingjob.MakeJob("job", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Request(corev1.ResourceCPU, "2").Obj()
			behavioral.MustCreate(ctx, k8sClient, job)
			jobKey := client.ObjectKeyFromObject(job)

			wl := &kueue.Workload{}
			wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: job.Namespace}

			ginkgo.By("setting quota reservation")
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).Obj())

			ginkgo.By("waiting for the job to be unsuspended")
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)

			ginkgo.By("setting all job's pods to be ready")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, job)).Should(gomega.Succeed())
				job.Status.Active = 1
				job.Status.Ready = new(int32(1))
				g.Expect(k8sClient.Status().Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("ensuring workload has PodsReady=True condition")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).Should(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadStarted,
						Message: "All pods reached readiness and the workload is running",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("failing one pod")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, job)).Should(gomega.Succeed())
				job.Status.Active = 0
				job.Status.Ready = new(int32(0))
				job.Status.Failed = 1
				g.Expect(k8sClient.Status().Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("checking the workload is evicted")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadWaitForStart,
						Message: "Not all pods are ready or succeeded",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
						Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionFalse,
						Reason:  "NoReservation",
						Message: "The workload has no reservation",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("A long recoveryTimeout is configured and a pod fails", func() {
		ginkgo.BeforeEach(func() {
			waitForPodsReadyRecoveryTimeout = &metav1.Duration{Duration: behavioral.MediumTimeout}
		})

		ginkgo.It("should wait for .recoveryTimeout for a workload to recover", func() {
			ginkgo.By("creating job")
			job := testingjob.MakeJob("job", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Request(corev1.ResourceCPU, "2").Obj()
			behavioral.MustCreate(ctx, k8sClient, job)
			jobKey := client.ObjectKeyFromObject(job)

			wl := &kueue.Workload{}
			wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: job.Namespace}

			ginkgo.By("setting quota reservation")
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).Obj())

			ginkgo.By("waiting for the job to be unsuspended")
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)

			ginkgo.By("setting all job's pods to be ready")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, job)).Should(gomega.Succeed())
				job.Status.Active = 1
				job.Status.Ready = new(int32(1))
				g.Expect(k8sClient.Status().Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("ensuring workload has PodsReady=True condition")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).Should(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadStarted,
						Message: "All pods reached readiness and the workload is running",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("failing one pod")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, job)).Should(gomega.Succeed())
				job.Status.Active = 0
				job.Status.Ready = new(int32(0))
				job.Status.Failed = 1
				g.Expect(k8sClient.Status().Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("ensuring workload has PodsReady=False condition")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).Should(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadWaitForRecovery,
						Message: "At least one pod has failed, waiting for recovery",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("recovering the pod")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, job)).Should(gomega.Succeed())
				job.Status.Active = 1
				job.Status.Ready = new(int32(1))
				job.Status.Failed = 1
				g.Expect(k8sClient.Status().Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("ensuring workload has PodsReady=True condition")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).Should(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadRecovered,
						Message: "All pods reached readiness and the workload is running",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("checking the workload is still admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("short backoffBaseSeconds and tiny .timeout", func() {
		ginkgo.BeforeEach(func() {
			backoffBaseSeconds = 1
			backoffLimitCount = new(int32(1))
			waitForPodsReadyTimeout = metav1.Duration{Duration: behavioral.TinyTimeout}
		})

		ginkgo.It("should re-queue a workload evicted due to PodsReady timeout after the backoff elapses", func() {
			ginkgo.By("creating job")
			job := testingjob.MakeJob("job", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Request(corev1.ResourceCPU, "2").Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wl := &kueue.Workload{}
			wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: job.Namespace}

			ginkgo.By("admit the workload, it gets evicted due to PodsReadyTimeout and re-queued")
			var admission *kueue.Admission
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				admission = utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "1m").
						Count(wl.Spec.PodSets[0].Count).
						Obj()).
					Obj()
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)

			ginkgo.By("checking the workload is requeued")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.RequeueState).ShouldNot(gomega.BeNil())
				g.Expect(wl.Status.RequeueState.Count).Should(gomega.Equal(new(int32(1))))
				g.Expect(wl.Status.RequeueState.RequeueAt).Should(gomega.BeNil())
				g.Expect(wl.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadWaitForStart,
						Message: "Not all pods are ready or succeeded",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
						Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
						Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionFalse,
						Reason:  "NoReservation",
						Message: "The workload has no reservation",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadRequeued,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadBackoffFinished,
						Message: "The workload backoff was finished",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("re-admit the workload to exceed the backoffLimitCount")
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)

			ginkgo.By("checking the workload is evicted by deactivated due to PodsReadyTimeout")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Spec.Active).ShouldNot(gomega.BeNil())
				g.Expect(*wl.Spec.Active).Should(gomega.BeFalse())
				g.Expect(wl.Status.RequeueState).Should(gomega.BeNil())
				g.Expect(wl.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadWaitForStart,
						Message: "Not all pods are ready or succeeded",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadDeactivated,
						Message: "The workload is deactivated",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  "DeactivatedDueToRequeuingLimitExceeded",
						Message: "The workload is deactivated due to exceeding the maximum number of re-queuing retries",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionFalse,
						Reason:  "NoReservation",
						Message: "The workload has no reservation",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadRequeued,
						Status:  metav1.ConditionFalse,
						Reason:  "DeactivatedDueToRequeuingLimitExceeded",
						Message: "The workload is deactivated due to exceeding the maximum number of re-queuing retries",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
				g.Expect(apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadDeactivationTarget)).Should(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("testing ready wait time metrics with priority classes", func() {
		ginkgo.It("should record ready wait time metrics with workload priority class label", func() {
			ginkgo.By("creating workload priority classes")
			lowPriorityClass := utiltestingapi.MakeWorkloadPriorityClass("low-priority").PriorityValue(priorityValue).Obj()
			behavioral.MustCreate(ctx, k8sClient, lowPriorityClass)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lowPriorityClass, true)
			})

			highPriorityClass := utiltestingapi.MakeWorkloadPriorityClass("high-priority").PriorityValue(highPriorityValue).Obj()
			behavioral.MustCreate(ctx, k8sClient, highPriorityClass)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, highPriorityClass, true)
			})

			ginkgo.By("creating low priority job")
			lowJob := testingjob.MakeJob("low-job", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").
				WorkloadPriorityClass(lowPriorityClass.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lowJob)
			lowJobKey := client.ObjectKeyFromObject(lowJob)
			lowWl := &kueue.Workload{}
			lowWlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(lowJob.Name, lowJob.UID), Namespace: lowJob.Namespace}

			ginkgo.By("creating high priority job")
			highJob := testingjob.MakeJob("high-job", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").
				WorkloadPriorityClass(highPriorityClass.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, highJob)
			highJobKey := client.ObjectKeyFromObject(highJob)
			highWl := &kueue.Workload{}
			highWlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(highJob.Name, highJob.UID), Namespace: highJob.Namespace}

			ginkgo.By("setting quota reservation for both jobs")
			integration.SetQuotaReservation(ctx, k8sClient, lowWlKey, utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).Obj())
			integration.SetQuotaReservation(ctx, k8sClient, highWlKey, utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).Obj())

			ginkgo.By("waiting for both jobs to be unsuspended")
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, lowJobKey)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, highJobKey)

			ginkgo.By("setting low priority job's pods to be ready")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lowJobKey, lowJob)).Should(gomega.Succeed())
				lowJob.Status.Active = 1
				lowJob.Status.Ready = new(int32(1))
				g.Expect(k8sClient.Status().Update(ctx, lowJob)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("ensuring low priority workload has PodsReady=True condition")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lowWlKey, lowWl)).Should(gomega.Succeed())
				g.Expect(lowWl.Status.Conditions).Should(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadStarted,
						Message: "All pods reached readiness and the workload is running",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("setting high priority job's pods to be ready")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, highJobKey, highJob)).Should(gomega.Succeed())
				highJob.Status.Active = 1
				highJob.Status.Ready = new(int32(1))
				g.Expect(k8sClient.Status().Update(ctx, highJob)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("ensuring high priority workload has PodsReady=True condition")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, highWlKey, highWl)).Should(gomega.Succeed())
				g.Expect(highWl.Status.Conditions).Should(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadStarted,
						Message: "All pods reached readiness and the workload is running",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying ready wait time metrics are recorded with workload priority class labels")
			behavioral.ExpectReadyWaitTimeMetricAtLeast(cq, lowPriorityClass.Name, 1)
			behavioral.ExpectReadyWaitTimeMetricAtLeast(cq, highPriorityClass.Name, 1)
			behavioral.ExpectAdmittedUntilReadyWaitTimeMetricAtLeast(cq, lowPriorityClass.Name, 1)
			behavioral.ExpectAdmittedUntilReadyWaitTimeMetricAtLeast(cq, highPriorityClass.Name, 1)

			ginkgo.By("verifying local queue ready wait time metrics are recorded with workload priority class labels")
			behavioral.ExpectLocalQueueReadyWaitTimeMetricAtLeast(lq, lowPriorityClass.Name, 1)
			behavioral.ExpectLocalQueueReadyWaitTimeMetricAtLeast(lq, highPriorityClass.Name, 1)
			behavioral.ExpectLocalQueueAdmittedUntilReadyWaitTimeMetricAtLeast(lq, lowPriorityClass.Name, 1)
			behavioral.ExpectLocalQueueAdmittedUntilReadyWaitTimeMetricAtLeast(lq, highPriorityClass.Name, 1)

			behavioral.ExpectLQAdmittedWorkloadsTotalMetric(lq, lowPriorityClass.Name, 1)
			behavioral.ExpectLQAdmittedWorkloadsTotalMetric(lq, highPriorityClass.Name, 1)
		})
	})

	ginkgo.When("the per-workload timeout annotation is smaller than the cluster-level timeout", ginkgo.Label("feature:workloadlevelwaitforpodsready"), func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadLevelWaitForPodsReady, true)
		})

		ginkgo.It("should evict the workload by the per-workload timeout while its pods never become ready", func() {
			ginkgo.By("creating a job carrying the per-workload wait-for-pods-ready annotation")
			job := testingjob.MakeJob("job", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":1}`).
				Request(corev1.ResourceCPU, "2").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wl := &kueue.Workload{}
			wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: job.Namespace}

			ginkgo.By("ensuring the annotation is propagated to the workload")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Spec.WaitForPodsReady.TimeoutSeconds).Should(gomega.HaveValue(gomega.Equal(int64(1))))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("setting quota reservation")
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).Obj())

			ginkgo.By("checking the workload is evicted by the per-workload PodsReady timeout")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadWaitForStart,
						Message: "Not all pods are ready or succeeded",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
						Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
						Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionFalse,
						Reason:  "NoReservation",
						Message: "The workload has no reservation",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadRequeued,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
						Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("the per-workload recoveryTimeout annotation is smaller than the cluster-level timeout", ginkgo.Label("feature:workloadlevelwaitforpodsready"), func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadLevelWaitForPodsReady, true)
		})

		ginkgo.It("should evict the workload by the per-workload recoveryTimeout after a running pod fails", func() {
			ginkgo.By("creating a job carrying a per-workload timeout and a tiny recoveryTimeout annotation")
			job := testingjob.MakeJob("job", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":300,"recoveryTimeoutSeconds":1}`).
				Request(corev1.ResourceCPU, "2").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)
			jobKey := client.ObjectKeyFromObject(job)

			wl := &kueue.Workload{}
			wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: job.Namespace}

			ginkgo.By("ensuring the annotation is propagated to the workload")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Spec.WaitForPodsReady.TimeoutSeconds).Should(gomega.HaveValue(gomega.Equal(int64(300))))
				g.Expect(wl.Spec.WaitForPodsReady.RecoveryTimeoutSeconds).Should(gomega.HaveValue(gomega.Equal(int64(1))))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("setting quota reservation")
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).Obj())

			ginkgo.By("waiting for the job to be unsuspended")
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)

			ginkgo.By("setting all job's pods to be ready")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, job)).Should(gomega.Succeed())
				job.Status.Active = 1
				job.Status.Ready = new(int32(1))
				g.Expect(k8sClient.Status().Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("ensuring workload has PodsReady=True condition")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).Should(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadStarted,
						Message: "All pods reached readiness and the workload is running",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("failing one pod")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, job)).Should(gomega.Succeed())
				job.Status.Active = 0
				job.Status.Ready = new(int32(0))
				job.Status.Failed = 1
				g.Expect(k8sClient.Status().Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("checking the workload is evicted by the per-workload recoveryTimeout")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadWaitForStart,
						Message: "Not all pods are ready or succeeded",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
						Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionFalse,
						Reason:  "NoReservation",
						Message: "The workload has no reservation",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("Job controller with TopologyAwareScheduling", func() {
	const (
		nodeGroupLabel = "node-group"
		tasBlockLabel  = "cloud.com/topology-block"
	)

	var (
		indexedClient client.Client
		ns            *corev1.Namespace
		nodes         []corev1.Node
		topology      *kueue.Topology
		tasFlavor     *kueue.ResourceFlavor
		checks        []*kueue.AdmissionCheck
		clusterQueue  *kueue.ClusterQueue
		localQueue    *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, func(ctx context.Context, mgr manager.Manager) {
			indexedClient = mgr.GetClient()
			managerAndControllersSetup(true, true, nil)(ctx, mgr)
		})

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-job-")
		checks = nil

		nodes = []corev1.Node{
			*testingnode.MakeNode("b1").
				Label("node-group", "tas").
				Label(tasBlockLabel, "b1").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
				}).
				Ready().
				Obj(),
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

		topology = utiltestingapi.MakeTopology("default").Levels(tasBlockLabel).Obj()
		behavioral.MustCreate(ctx, k8sClient, topology)

		tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
			NodeLabel(nodeGroupLabel, "tas").
			TopologyName("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, tasFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		for _, check := range checks {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, check, true)
		}
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for _, node := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
		}
	})

	ginkgo.It("releases quota and topology before admission check retry backoff expires", func() {
		checks = []*kueue.AdmissionCheck{
			utiltestingapi.MakeAdmissionCheck("retry-backoff").ControllerName("test-controller").Obj(),
			utiltestingapi.MakeAdmissionCheck("late-retry").ControllerName("test-controller").Obj(),
		}
		for _, check := range checks {
			behavioral.MustCreate(ctx, k8sClient, check)
			behavioral.SetAdmissionCheckActive(ctx, k8sClient, check, metav1.ConditionTrue)
		}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
			clusterQueue.Spec.AdmissionChecksStrategy = &kueue.AdmissionChecksStrategy{
				AdmissionChecks: []kueue.AdmissionCheckStrategyRule{
					{Name: kueue.AdmissionCheckReference(checks[0].Name)},
					{Name: kueue.AdmissionCheckReference(checks[1].Name)},
				},
			}
			clusterQueue.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("1")
			g.Expect(k8sClient.Update(ctx, clusterQueue)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
			active := apimeta.FindStatusCondition(clusterQueue.Status.Conditions, kueue.ClusterQueueActive)
			g.Expect(active).NotTo(gomega.BeNil())
			g.Expect(active.ObservedGeneration).To(gomega.Equal(clusterQueue.Generation))
			g.Expect(active.Status).To(gomega.Equal(metav1.ConditionTrue))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		job := testingjob.MakeJob("job", ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Parallelism(1).Completions(1).CompletionMode(batchv1.IndexedCompletion).
			Request(corev1.ResourceCPU, "1").Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		wlKey := client.ObjectKey{Namespace: ns.Name, Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID)}
		wl := behavioral.AwaitAndVerifyCreatedWorkload(ctx, k8sClient, wlKey, job)
		other := utiltestingapi.MakeWorkload("other", ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
				Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).Obj()
		var retryAt metav1.Time

		ginkgo.By("admitting the Job and marking it active", func() {
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl)
			for _, check := range checks {
				behavioral.SetWorkloadsAdmissionCheck(ctx, k8sClient, wl, kueue.AdmissionCheckReference(check.Name), kueue.CheckStateReady, false)
			}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(wl)).To(gomega.BeTrue())
				g.Expect(slices.Collect(tas.LowestLevelValues(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment))).To(gomega.ConsistOf(nodes[0].Labels[tasBlockLabel]))
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
				g.Expect(job.Spec.Suspend).To(gomega.Equal(new(false)))
				// Envtest has no Kubernetes Job controller to update active Pod counts.
				job.Status.Active = 1
				g.Expect(k8sClient.Status().Update(ctx, job)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.MustCreate(ctx, k8sClient, other)
		})

		ginkgo.By("requesting an admission check retry with a long backoff", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, kueue.AdmissionCheckState{
					Name:                kueue.AdmissionCheckReference(checks[0].Name),
					State:               kueue.CheckStateRetry,
					RequeueAfterSeconds: new(int32(3600)),
				}, behavioral.RealClock)
				g.Expect(k8sClient.Status().Update(ctx, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("evicting and suspending the Job before the backoff expires", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeTrue())
				g.Expect(wl.Status.RequeueState).NotTo(gomega.BeNil())
				g.Expect(wl.Status.RequeueState.RequeueAt).NotTo(gomega.BeNil())
				g.Expect(wl.Status.RequeueState.RequeueAt.Time).To(gomega.BeTemporally(">", time.Now()))
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
				g.Expect(job.Spec.Suspend).To(gomega.Equal(new(true)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("retaining reservations while the suspended Job is still active", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeTrue())
				g.Expect(slices.Collect(tas.LowestLevelValues(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment))).To(gomega.ConsistOf(nodes[0].Labels[tasBlockLabel]))
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), other)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(other)).To(gomega.BeFalse())
			}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("releasing reservations when the Job becomes inactive and backfilling the same topology domain", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
				job.Status.Active = 0
				g.Expect(k8sClient.Status().Update(ctx, job)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, other)
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), other)).To(gomega.Succeed())
			gomega.Expect(slices.Collect(tas.LowestLevelValues(other.Status.Admission.PodSetAssignments[0].TopologyAssignment))).To(gomega.ConsistOf(nodes[0].Labels[tasBlockLabel]))
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			gomega.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeFalse())
			gomega.Expect(wl.Status.Admission).To(gomega.BeNil())
			behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
		})

		ginkgo.By("extending backoff when the second check requests Retry after quota release", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, kueue.AdmissionCheckState{
					Name:                kueue.AdmissionCheckReference(checks[1].Name),
					State:               kueue.CheckStateRetry,
					RequeueAfterSeconds: new(int32(7200)),
				}, behavioral.RealClock)
				g.Expect(k8sClient.Status().Update(ctx, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(wl.Status.RequeueState).NotTo(gomega.BeNil())
				g.Expect(wl.Status.RequeueState.RequeueAt).NotTo(gomega.BeNil())
				check := admissioncheck.FindAdmissionCheck(wl.Status.AdmissionChecks, kueue.AdmissionCheckReference(checks[1].Name))
				g.Expect(check).NotTo(gomega.BeNil())
				g.Expect(wl.Status.RequeueState.RequeueAt.Time).To(gomega.BeTemporally("==", check.LastTransitionTime.Add(2*time.Hour)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			retryAt = *wl.Status.RequeueState.RequeueAt
		})

		ginkgo.By("honoring backoff even after the backfill workload finishes", func() {
			integration.FinishWorkloads(ctx, k8sClient, other)
			behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 0)
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeFalse())
				g.Expect(apimeta.IsStatusConditionFalse(wl.Status.Conditions, kueue.WorkloadRequeued)).To(gomega.BeTrue())
				g.Expect(wl.Status.RequeueState).NotTo(gomega.BeNil())
				g.Expect(wl.Status.RequeueState.RequeueAt).To(gomega.Equal(&retryAt))
				g.Expect(retryAt.Time).To(gomega.BeTemporally(">", time.Now()))
			}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("readmitting the Job after backoff expires", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workloadpatching.PatchAdmissionStatus(ctx, k8sClient, wl, behavioral.RealClock, func(wl *kueue.Workload) (bool, error) {
					// Expire both the late check's delay and the stored backoff deadline.
					for i := range wl.Status.AdmissionChecks {
						if wl.Status.AdmissionChecks[i].State == kueue.CheckStateRetry {
							wl.Status.AdmissionChecks[i].LastTransitionTime = metav1.NewTime(time.Now().Add(-3 * time.Hour))
						}
					}
					wl.Status.RequeueState.RequeueAt = new(metav1.NewTime(time.Now().Add(-time.Second)))
					return true, nil
				})).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl)
			for _, check := range checks {
				behavioral.SetWorkloadsAdmissionCheck(ctx, k8sClient, wl, kueue.AdmissionCheckReference(check.Name), kueue.CheckStateReady, false)
			}
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(job))
		})
	})

	ginkgo.It("should ungate late Pods across elastic TAS replacements without exceeding admission", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithTAS, true)
		// Pods can retain the origin reference after a replacement is admitted.
		// TAS must resolve their chain identity to the current
		// assignment and clear expectations under that same chain identity.
		testJob := testingjob.MakeJob("elastic-tas", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Request(corev1.ResourceCPU, "100m").
			Parallelism(1).
			Completions(4).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, testJob)

		origin := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &origin)
		var survivorUID types.UID
		for count := int32(1); count <= 3; count++ {
			if count > 1 {
				ginkgo.By(fmt.Sprintf("growing the Job to %d Pods", count))
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).To(gomega.Succeed())
					testJob.Spec.Parallelism = new(count)
					g.Expect(k8sClient.Update(ctx, testJob)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			ginkgo.By("waiting for admission before delivering the new Pod event")
			gomega.Eventually(func(g gomega.Gomega) {
				active, err := workloadslicing.FindLatestActiveWorkload(ctx, indexedClient, testJob, batchv1.SchemeGroupVersion.WithKind("Job"))
				g.Expect(err).To(gomega.Succeed())
				g.Expect(active).NotTo(gomega.BeNil())
				g.Expect(active.Status.Admission.PodSetAssignments[0].Count).To(gomega.HaveValue(gomega.Equal(count)))
				if count > 1 {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
					g.Expect(workload.IsFinished(&origin)).To(gomega.BeTrue())
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			// envtest has no Job controller; use its actual admitted Pod template.
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).To(gomega.Succeed())
				g.Expect(ptr.Deref(testJob.Spec.Suspend, true)).To(gomega.BeFalse())
				g.Expect(testJob.Spec.Template.Annotations[kueue.WorkloadSliceNameAnnotation]).To(gomega.Equal(origin.Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			pod := &corev1.Pod{ObjectMeta: *testJob.Spec.Template.ObjectMeta.DeepCopy(), Spec: *testJob.Spec.Template.Spec.DeepCopy()}
			pod.Name, pod.Namespace = fmt.Sprintf("pod-%d", count-1), ns.Name
			metav1.SetMetaDataLabel(&pod.ObjectMeta, batchv1.JobCompletionIndexAnnotation, strconv.Itoa(int(count-1)))
			behavioral.MustCreate(ctx, k8sClient, pod)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
				g.Expect(utilpod.HasGate(pod, kueue.TopologySchedulingGate)).To(gomega.BeFalse())
				g.Expect(pod.Spec.NodeSelector[tasBlockLabel]).To(gomega.Equal("b1"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			if count == 1 {
				survivorUID = pod.UID
			}
		}

		ginkgo.By("creating a surplus Pod beyond the admitted count")
		extra := testingpod.MakePod("surplus", ns.Name).
			Annotation(kueue.WorkloadAnnotation, origin.Name).
			Annotation(kueue.WorkloadSliceNameAnnotation, origin.Name).
			Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).
			Label(batchv1.JobCompletionIndexAnnotation, "3").
			TopologySchedulingGate().
			Obj()
		behavioral.MustCreate(ctx, k8sClient, extra)

		ginkgo.By("keeping the surplus Pod gated and the first Pod unchanged")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(sets.List(ungatedPodNames(g, ns.Name, kueue.TopologySchedulingGate))).To(gomega.ConsistOf("pod-0", "pod-1", "pod-2"))
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(extra), extra)).To(gomega.Succeed())
			g.Expect(utilpod.HasGate(extra, kueue.TopologySchedulingGate)).To(gomega.BeTrue())
			first := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "pod-0"}, first)).To(gomega.Succeed())
			g.Expect(first.UID).To(gomega.Equal(survivorUID))
			g.Expect(first.Spec.NodeSelector[tasBlockLabel]).To(gomega.Equal("b1"))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("should admit workload which fits in a required topology domain", func() {
		job := testingjob.MakeJob("job", ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, tasBlockLabel).
			Request(corev1.ResourceCPU, "1").
			Obj()
		ginkgo.By("creating a job which requires block", func() {
			behavioral.MustCreate(ctx, k8sClient, job)
		})

		wl := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}

		ginkgo.By("verify the workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Spec.PodSets).Should(gomega.BeComparableTo([]kueue.PodSet{{
					Name:  kueue.DefaultPodSetName,
					Count: 1,
					TopologyRequest: &kueue.PodSetTopologyRequest{
						Required:      new(tasBlockLabel),
						PodIndexLabel: new(batchv1.JobCompletionIndexAnnotation),
					},
				}}, cmpopts.IgnoreFields(kueue.PodSet{}, "Template")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify the workload is admitted", func() {
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
		})

		ginkgo.By("verify admission for the workload", func() {
			wl := &kueue.Workload{}
			wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
				g.Expect(wl.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
				g.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
					tas.V1Beta2From(&tas.TopologyAssignment{
						Levels:  []string{tasBlockLabel},
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"b1"}}},
					}),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("should finish a prebuilt workload whose topology request differs from the job as OutOfSync", func() {
		container := corev1.Container{
			Name:  "c",
			Image: "pause",
		}
		testingjob.SetContainerDefaults(&container)
		container.Resources = corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
		}

		job := testingjob.MakeJob("job", ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			PrebuiltWorkloadLabel("prebuilt-wl").
			PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, tasBlockLabel).
			Containers(*container.DeepCopy()).
			Obj()
		ginkgo.By("creating a job which requires block and references a prebuilt workload", func() {
			behavioral.MustCreate(ctx, k8sClient, job)
		})

		wl := utiltestingapi.MakeWorkload("prebuilt-wl", ns.Name).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
				Containers(*container.DeepCopy()).
				PreferredTopologyRequest(tasBlockLabel).
				Obj()).
			Obj()
		ginkgo.By("creating a matching prebuilt workload which only prefers block", func() {
			behavioral.MustCreate(ctx, k8sClient, wl)
		})

		ginkgo.By("verify the workload is finished as OutOfSync", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdWl := kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &createdWl)).To(gomega.Succeed())
				g.Expect(createdWl.Status.Conditions).To(
					utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadFinished, kueue.WorkloadFinishedReasonOutOfSync))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify the job stays suspended", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				createdJob := batchv1.Job{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), &createdJob)).To(gomega.Succeed())
				g.Expect(ptr.Deref(createdJob.Spec.Suspend, false)).To(gomega.BeTrue())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("should admit workload with topology unconstrained annotation which fits", func() {
		job := testingjob.MakeJob("job", ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Request(corev1.ResourceCPU, "1").
			Obj()
		ginkgo.By("creating a job", func() {
			behavioral.MustCreate(ctx, k8sClient, job)
		})

		wl := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}

		ginkgo.By("verify the workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Spec.PodSets).Should(gomega.BeComparableTo([]kueue.PodSet{{
					Name:  kueue.DefaultPodSetName,
					Count: 1,
					TopologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
						PodIndexLabel: new(batchv1.JobCompletionIndexAnnotation),
					},
				}}, cmpopts.IgnoreFields(kueue.PodSet{}, "Template")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify the workload is admitted", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
		})

		ginkgo.By("verify admission for the workload", func() {
			wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
				g.Expect(wl.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
				g.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
					tas.V1Beta2From(&tas.TopologyAssignment{
						Levels:  []string{tasBlockLabel},
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"b1"}}},
					}),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("Job controller when TopologyAwareScheduling is enabled after admission", ginkgo.Label("job:batch", "area:jobs", "feature:tas"), func() {
	const (
		nodeGroupLabel = "node-group"
		tasBlockLabel  = "cloud.com/topology-block"
	)

	var (
		ns             *corev1.Namespace
		nodes          []corev1.Node
		topology       *kueue.Topology
		tasFlavor      *kueue.ResourceFlavor
		clusterQueue   *kueue.ClusterQueue
		localQueue     *kueue.LocalQueue
		managerRunning bool
	)

	// startManager sets up the TAS controllers only when the TopologyAwareScheduling
	// feature gate is enabled, as Kueue does.
	startManager := func() {
		ginkgo.GinkgoHelper()
		if !managerRunning {
			fwk.StartManager(ctx, cfg, managerAndControllersSetup(features.Enabled(features.TopologyAwareScheduling), true, nil))
			managerRunning = true
		}
	}

	stopManager := func() {
		ginkgo.GinkgoHelper()
		if managerRunning {
			fwk.StopManager(ctx)
			managerRunning = false
		}
	}

	restartManagerWithTAS := func(enabled bool) {
		ginkgo.GinkgoHelper()
		stopManager()
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TopologyAwareScheduling, enabled)
		startManager()
	}

	ginkgo.BeforeEach(func() {
		ginkgo.DeferCleanup(stopManager)
		startManager()
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-job-")

		nodes = []corev1.Node{
			*testingnode.MakeNode("b1").
				Label(nodeGroupLabel, "tas").
				Label(tasBlockLabel, "b1").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
				}).
				Ready().
				Obj(),
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

		topology = utiltestingapi.MakeTopology("default").Levels(tasBlockLabel).Obj()
		behavioral.MustCreate(ctx, k8sClient, topology)

		tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
			NodeLabel(nodeGroupLabel, "tas").
			TopologyName("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, tasFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		startManager()
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for _, node := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
		}
	})

	ginkgo.It("should keep running a Job that requests a topology when its Workload was admitted while the gate was disabled", framework.SlowSpec, func() {
		ginkgo.By("restarting the manager with TopologyAwareScheduling disabled", func() {
			restartManagerWithTAS(false)
		})

		testJob := testingjob.MakeJob("job", ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			PodAnnotation(kueue.PodSetPreferredTopologyAnnotation, tasBlockLabel).
			Request(corev1.ResourceCPU, "100m").
			Obj()
		ginkgo.By("creating a Job that requests a topology", func() {
			behavioral.MustCreate(ctx, k8sClient, testJob)
		})

		wl := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{
			Name:      workloadjob.GetWorkloadNameForJob(testJob.Name, testJob.UID),
			Namespace: ns.Name,
		}
		var originalWlUID types.UID
		ginkgo.By("waiting for the Workload to be admitted without TAS and the Job to be unsuspended", func() {
			behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlLookupKey)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).To(gomega.Succeed())
				g.Expect(wl.Spec.PodSets[0].TopologyRequest).To(gomega.BeNil())
				g.Expect(workload.IsAdmittedByTAS(wl)).To(gomega.BeFalse())
				originalWlUID = wl.UID
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).To(gomega.Succeed())
				g.Expect(ptr.Deref(testJob.Spec.Suspend, true)).To(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("restarting the manager with TopologyAwareScheduling enabled and waiting for reconciliation", func() {
			stopManager()
			// Ensure this is the only Job across all namespaces so the controller-wide reconcile counter reflects it.
			var jobs batchv1.JobList
			gomega.Expect(k8sClient.List(ctx, &jobs)).To(gomega.Succeed())
			gomega.Expect(jobs.Items).To(gomega.HaveLen(1))
			before := behavioral.SuccessfulReconciles("job")
			restartManagerWithTAS(true)
			behavioral.ExpectSuccessfulReconcile("job", before)
		})

		ginkgo.By("verifying the Workload is consistently preserved and the Job remains unsuspended", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).To(gomega.Succeed())
				g.Expect(wl.UID).To(gomega.Equal(originalWlUID))
				g.Expect(workload.IsAdmitted(wl)).To(gomega.BeTrue())
				g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).To(gomega.Succeed())
				g.Expect(ptr.Deref(testJob.Spec.Suspend, true)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("Job controller with TAS and ElasticJobsViaWorkloadSlices", func() {
	const (
		nodeGroupLabel = "node-group"
		tasBlockLabel  = "cloud.com/topology-block"
	)

	var (
		indexedClient client.Client
		ns            *corev1.Namespace
		nodes         []corev1.Node
		topology      *kueue.Topology
		tasFlavor     *kueue.ResourceFlavor
		clusterQueue  *kueue.ClusterQueue
		localQueue    *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, func(ctx context.Context, mgr manager.Manager) {
			indexedClient = mgr.GetClient()
			managerAndControllersSetup(true, true, nil)(ctx, mgr)
		})

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-elastic-")

		nodes = []corev1.Node{
			*testingnode.MakeNode("b1").
				Label(nodeGroupLabel, "tas").
				Label(tasBlockLabel, "b1").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
				}).
				Ready().
				Obj(),
			*testingnode.MakeNode("b2").
				Label(nodeGroupLabel, "tas").
				Label(tasBlockLabel, "b2").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
				}).
				Ready().
				Obj(),
		}
		topology = utiltestingapi.MakeTopology("default").Levels(tasBlockLabel).Obj()

		tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
			NodeLabel(nodeGroupLabel, "tas").
			TopologyName(topology.Name).Obj()

		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
					Resource(corev1.ResourceCPU, "5").
					Resource(corev1.ResourceMemory, "5Gi").
					Obj(),
			).Obj()

		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
	})

	ginkgo.JustBeforeEach(func() {
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
		behavioral.MustCreate(ctx, k8sClient, topology)
		behavioral.MustCreate(ctx, k8sClient, tasFlavor)
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)
		behavioral.MustCreate(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for i := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
		}
	})

	ginkgo.When("using hostname topology", func() {
		ginkgo.BeforeEach(func() {
			topology = utiltestingapi.MakeTopology("default").Levels(corev1.LabelHostname).Obj()
			for i := range nodes {
				metav1.SetMetaDataLabel(&nodes[i].ObjectMeta, corev1.LabelHostname, nodes[i].Name)
			}
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithTAS, true)
		})

		ginkgo.It("should keep a shrunken workload admitted when a released node is deleted", func() {
			job := testingjob.MakeJob("shrink-node-delete", ns.Name).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Queue(kueue.LocalQueueName(localQueue.Name)).Parallelism(4).Completions(4).
				PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, job)
			origin := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &origin)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(job))
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())

			pods := make([]*corev1.Pod, 0, 4)
			ginkgo.DeferCleanup(func() {
				for _, pod := range pods {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
				}
			})
			for i := range 4 {
				pod := &corev1.Pod{ObjectMeta: *job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *job.Spec.Template.Spec.DeepCopy()}
				pod.Name, pod.Namespace = fmt.Sprintf("shrink-node-pod-%d", i), ns.Name
				pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
				behavioral.MustCreate(ctx, k8sClient, pod)
				pods = append(pods, pod)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
					g.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty())
					g.Expect(pod.Spec.NodeSelector).To(gomega.HaveKey(corev1.LabelHostname))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				integration.BindPodWithNode(ctx, k8sClient, pod.Spec.NodeSelector[corev1.LabelHostname], pod)
				integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod)
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
			}

			ginkgo.By("shrinking to two Pods and deleting only the released node's Pods")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
				job.Spec.Parallelism = new(int32(2))
				g.Expect(k8sClient.Update(ctx, job)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			survivors := make([]*corev1.Pod, 0, 2)
			for _, pod := range pods {
				if pod.Spec.NodeSelector[corev1.LabelHostname] == "b1" {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
				} else {
					survivors = append(survivors, pod)
				}
			}
			gomega.Expect(survivors).To(gomega.HaveLen(2))
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(indexedClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
				g.Expect(origin.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
				g.Expect(origin.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(origin.Status.Admission.PodSetAssignments[0].TopologyAssignment).NotTo(gomega.BeNil())
				g.Expect(tas.InternalFrom(origin.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains).To(gomega.Equal(
					[]tas.TopologyDomainAssignment{{Values: []string{"b2"}, Count: 2}}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			waiter := testingjob.MakeJob("pinned-b1", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				NodeSelector(corev1.LabelHostname, "b1").
				PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, waiter)
			waiterWL := behavioral.AwaitAndVerifyCreatedWorkload(ctx, k8sClient,
				types.NamespacedName{Namespace: ns.Name, Name: workloadjob.GetWorkloadNameForJob(waiter.Name, waiter.UID)}, waiter)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, waiterWL)
			gomega.Eventually(func(g gomega.Gomega) {
				var workloads kueue.WorkloadList
				g.Expect(indexedClient.List(ctx, &workloads, client.InNamespace(ns.Name), client.MatchingFields{tasindexer.AdmittedWorkloadNodesKey: "b1"})).To(gomega.Succeed())
				g.Expect(workloads.Items).To(gomega.ConsistOf(gomega.HaveField("Name", gomega.Equal(waiterWL.Name))))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("deleting the released node while preserving the admitted survivors")
			b1 := &corev1.Node{}
			gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "b1"}, b1)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, b1, true)
			// The waiter proves that the node deletion was processed.
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(indexedClient.Get(ctx, client.ObjectKeyFromObject(waiterWL), waiterWL)).To(gomega.Succeed())
				g.Expect(waiterWL.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadEvicted, kueue.WorkloadEvictedDueToNodeFailures))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(indexedClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(&origin)).To(gomega.BeTrue())
				g.Expect(workload.UnhealthyNodeNames(&origin)).To(gomega.BeEmpty())
				g.Expect(origin.Status.Conditions).NotTo(utiltesting.HaveConditionStatusTrue(kueue.WorkloadEvicted))
				for _, pod := range survivors {
					var survivor corev1.Pod
					g.Expect(indexedClient.Get(ctx, client.ObjectKeyFromObject(pod), &survivor)).To(gomega.Succeed())
					g.Expect(survivor.UID).To(gomega.Equal(pod.UID))
					g.Expect(survivor.Spec.NodeName).To(gomega.Equal(pod.Spec.NodeName))
					g.Expect(survivor.Spec.NodeSelector).To(gomega.Equal(pod.Spec.NodeSelector))
					g.Expect(survivor.Status.Phase).To(gomega.Equal(corev1.PodRunning))
					g.Expect(survivor.DeletionTimestamp.IsZero()).To(gomega.BeTrue())
				}
			}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("should reuse only the domains released by an elastic shrink", func() {
		// Shrinking an elastic Job reduces its requested count, but the TAS
		// reservation must also release the domain after its Pods terminate.
		survivorNode := "b2"
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithTAS, true)
		for i := range nodes {
			nodes[i].Status.Allocatable["nvidia.com/gpu"] = resource.MustParse("2")
			gomega.Expect(k8sClient.Status().Update(ctx, &nodes[i])).To(gomega.Succeed())
		}
		// Quota deliberately exceeds physical capacity, so both competitors are
		// decided by per-node topology fit rather than aggregate quota.
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
			clusterQueue.Spec.ResourceGroups[0].CoveredResources = append(clusterQueue.Spec.ResourceGroups[0].CoveredResources, "nvidia.com/gpu")
			clusterQueue.Spec.ResourceGroups[0].Flavors[0].Resources = append(clusterQueue.Spec.ResourceGroups[0].Flavors[0].Resources,
				kueue.ResourceQuota{Name: "nvidia.com/gpu", NominalQuota: resource.MustParse("8")})
			g.Expect(k8sClient.Update(ctx, clusterQueue)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		ginkgo.By("admitting workers that fill both topology domains")
		job := testingjob.MakeJob("shrink", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).Parallelism(4).Completions(4).
			PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Request(corev1.ResourceCPU, "500m").Request(corev1.ResourceMemory, "512Mi").RequestAndLimit("nvidia.com/gpu", "1").Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		origin := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &origin)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			g.Expect(ptr.Deref(job.Spec.Suspend, true)).To(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("binding workers to their assigned topology domains")
		// envtest has no Job controller or kubelet. Copy the controller-produced
		// template, let Kueue ungate it, then bind it to its assigned domain.
		pods := make([]*corev1.Pod, 0, 4)
		ginkgo.DeferCleanup(func() {
			for _, p := range pods {
				gomega.Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, p, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))))).To(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, p, true)
			}
		})
		for i := range 4 {
			p := &corev1.Pod{ObjectMeta: *job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *job.Spec.Template.Spec.DeepCopy()}
			p.Name, p.Namespace = fmt.Sprintf("shrink-%d", i), ns.Name
			p.Spec.TerminationGracePeriodSeconds = new(int64(0))
			p.Finalizers = []string{"test.kueue.x-k8s.io/hold-termination"}
			p.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
			behavioral.MustCreate(ctx, k8sClient, p)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), p)).To(gomega.Succeed())
				g.Expect(p.Spec.SchedulingGates).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.BindPodWithNode(ctx, k8sClient, p.Spec.NodeSelector[tasBlockLabel], p)
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, p)
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), p)).To(gomega.Succeed())
			pods = append(pods, p)
		}
		ginkgo.By("queuing competitors for the domain to be freed and the survivors' domain")
		freedNode := "b1"
		waiting := testingjob.MakeJob("waiting", ns.Name).Queue(kueue.LocalQueueName(localQueue.Name)).
			Parallelism(2).Completions(2).NodeSelector(tasBlockLabel, freedNode).
			PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Request(corev1.ResourceCPU, "500m").Request(corev1.ResourceMemory, "512Mi").RequestAndLimit("nvidia.com/gpu", "1").Obj()
		behavioral.MustCreate(ctx, k8sClient, waiting)
		waitingWL := behavioral.AwaitAndVerifyCreatedWorkload(ctx, k8sClient,
			types.NamespacedName{Namespace: ns.Name, Name: workloadjob.GetWorkloadNameForJob(waiting.Name, waiting.UID)}, waiting)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, waitingWL)
		blocked := testingjob.MakeJob("occupied-domain", ns.Name).Queue(kueue.LocalQueueName(localQueue.Name)).
			NodeSelector(tasBlockLabel, survivorNode).PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Request(corev1.ResourceCPU, "500m").Request(corev1.ResourceMemory, "512Mi").RequestAndLimit("nvidia.com/gpu", "1").Obj()
		behavioral.MustCreate(ctx, k8sClient, blocked)
		blockedWL := behavioral.AwaitAndVerifyCreatedWorkload(ctx, k8sClient,
			types.NamespacedName{Namespace: ns.Name, Name: workloadjob.GetWorkloadNameForJob(blocked.Name, blocked.UID)}, blocked)

		ginkgo.By("shrinking and simulating removal of Pods from exactly one domain")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			job.Spec.Parallelism = new(int32(2))
			g.Expect(k8sClient.Update(ctx, job)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		survivors := make([]*corev1.Pod, 0, 2)
		for _, p := range pods {
			if p.Spec.NodeName == survivorNode {
				survivors = append(survivors, p)
			} else {
				gomega.Expect(k8sClient.Delete(ctx, p)).To(gomega.Succeed())
			}
		}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(origin.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		ginkgo.By("keeping the waiter pending while removed Pods are still terminating")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(waitingWL), waitingWL)).To(gomega.Succeed())
			g.Expect(workload.IsAdmitted(waitingWL)).To(gomega.BeFalse(), "terminating Pods still occupy the node")
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		ginkgo.By("allowing termination to complete on the released domain")
		for _, p := range pods {
			if p.Spec.NodeName == freedNode {
				gomega.Expect(k8sClient.Patch(ctx, p, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))).To(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, p, true)
			}
		}
		gomega.Expect(survivors).To(gomega.HaveLen(2))
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			job.Status.Active = 2
			g.Expect(k8sClient.Status().Update(ctx, job)).To(gomega.Succeed())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(origin.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("admitting the waiter on the released node without freeing the survivors' node")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(blockedWL), blockedWL)).To(gomega.Succeed())
			g.Expect(workload.IsAdmitted(blockedWL)).To(gomega.BeFalse(), "survivors still occupy this domain")
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(waitingWL), waitingWL)).To(gomega.Succeed())
			g.Expect(workload.IsAdmitted(waitingWL)).To(gomega.BeTrue(), "the other node is physically empty")
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		ginkgo.By("keeping the survivors and their domain unchanged")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(blockedWL), blockedWL)).To(gomega.Succeed())
			g.Expect(workload.IsAdmitted(blockedWL)).To(gomega.BeFalse())
			for _, old := range survivors {
				current := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(old), current)).To(gomega.Succeed())
				g.Expect(current.UID).To(gomega.Equal(old.UID))
				g.Expect(current.Spec.NodeName).To(gomega.Equal(survivorNode))
				g.Expect(current.Status.Phase).To(gomega.Equal(corev1.PodRunning))
			}
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		ginkgo.By("checking the released domain and its GPU and memory allocation")
		assignment := waitingWL.Status.Admission.PodSetAssignments[0]
		var assigned int32
		for domain := range tas.InternalSeqFrom(assignment.TopologyAssignment) {
			gomega.Expect(domain.Values).To(gomega.Equal([]string{freedNode}))
			assigned += domain.Count
		}
		gomega.Expect(assigned).To(gomega.Equal(int32(2)))
		gomega.Expect(assignment.ResourceUsage["nvidia.com/gpu"]).To(gomega.Equal(resource.MustParse("2")))
		gomega.Expect(assignment.ResourceUsage[corev1.ResourceMemory]).To(gomega.Equal(resource.MustParse("1Gi")))

		ginkgo.By("keeping admission fields owned by the admission status writer")
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
		for _, manager := range origin.ManagedFields {
			if manager.Subresource == "status" && manager.FieldsV1 != nil && strings.Contains(manager.FieldsV1.GetRawString(), `"f:admission"`) {
				gomega.Expect(manager.Manager).To(gomega.Equal(string(pkgconstants.AdmissionName)))
			}
		}

		ginkgo.By("evicting the shrunken workload before releasing its Pods")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(workload.SetConditionAndUpdate(ctx, k8sClient, &origin, kueue.WorkloadEvicted,
				metav1.ConditionTrue, kueue.WorkloadEvictedByPreemption, "By test", "evict", behavioral.RealClock)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			g.Expect(ptr.Deref(job.Spec.Suspend, false)).To(gomega.BeTrue())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			origin.Spec.Active = new(false)
			g.Expect(k8sClient.Update(ctx, &origin)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		for _, p := range survivors {
			gomega.Expect(k8sClient.Patch(ctx, p, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, p, true)
		}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			job.Status.Active = 0
			g.Expect(k8sClient.Status().Update(ctx, job)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(origin.Status.Admission).To(gomega.BeNil())
			g.Expect(workload.HasQuotaReservation(&origin)).To(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, blockedWL)
	})

	ginkgo.It("should preserve topology slices when a completed worker is followed by elastic growth", func() {
		// After one completion, growing from eight to nine needs eight slots.
		// Trimming the old reservation to seven would force fresh placement.
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithTAS, true)
		job := testingjob.MakeJob("slice-regrowth", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(workloadjob.JobCompletionsEqualParallelismAnnotation, "true").
			Queue(kueue.LocalQueueName(localQueue.Name)).Indexed(true).Parallelism(8).Completions(8).
			PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			PodAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, tasBlockLabel).
			PodAnnotation(kueue.PodSetSliceSizeAnnotation, "4").
			Request(corev1.ResourceCPU, "250m").Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		origin := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &origin)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			g.Expect(ptr.Deref(job.Spec.Suspend, true)).To(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
		originalAssignment := origin.Status.Admission.PodSetAssignments[0].TopologyAssignment.DeepCopy()
		gomega.Expect(tas.CountPodsInAssignment(tas.InternalFrom(originalAssignment))).To(gomega.Equal(int32(8)))

		ginkgo.By("running two topology slices of four workers")
		// envtest has no Job controller or kubelet, so bind Pods from the admitted template.
		pods := make([]*corev1.Pod, 0, 8)
		ginkgo.DeferCleanup(func() {
			for _, pod := range pods {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
			}
		})
		for i := range 8 {
			pod := &corev1.Pod{ObjectMeta: *job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *job.Spec.Template.Spec.DeepCopy()}
			pod.Name, pod.Namespace = fmt.Sprintf("worker-%d", i), ns.Name
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
			metav1.SetMetaDataLabel(&pod.ObjectMeta, batchv1.JobCompletionIndexAnnotation, strconv.Itoa(i))
			behavioral.MustCreate(ctx, k8sClient, pod)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
				g.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.BindPodWithNode(ctx, k8sClient, pod.Spec.NodeSelector[tasBlockLabel], pod)
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod)
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
			pods = append(pods, pod)
		}

		ginkgo.By("adding an empty domain that a fresh placement would prefer")
		spare := testingnode.MakeNode("b0").Label(nodeGroupLabel, "tas").Label(tasBlockLabel, "b0").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).Ready().Obj()
		nodes = append(nodes, *spare)
		integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*spare})

		ginkgo.By("completing one worker without changing the surviving Pods' reservation")
		integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pods[7])
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			job.Status.Active = 7
			job.Status.Succeeded = 1
			job.Status.CompletedIndexes = "7"
			g.Expect(k8sClient.Status().Update(ctx, job)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(origin.Status.ReclaimablePods).To(gomega.Equal([]kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 1}}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(origin.Status.Admission.PodSetAssignments[0].TopologyAssignment).To(gomega.Equal(originalAssignment))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		// The replacement must include reclaimable Pods before the scheduler sees it.
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
			clusterQueue.Spec.StopPolicy = new(kueue.Hold)
			g.Expect(k8sClient.Update(ctx, clusterQueue)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
			g.Expect(clusterQueue.Status.Conditions).To(utiltesting.HaveConditionStatusFalse(kueue.ClusterQueueActive))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("growing to nine completions and retaining the occupied domains on readmission")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			job.Spec.Parallelism = new(int32(9))
			job.Spec.Completions = new(int32(9))
			g.Expect(k8sClient.Update(ctx, job)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		replacement := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, &origin)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), replacement)).To(gomega.Succeed())
			g.Expect(replacement.Status.ReclaimablePods).To(gomega.Equal([]kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 1}}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
			clusterQueue.Spec.StopPolicy = new(kueue.None)
			g.Expect(k8sClient.Update(ctx, clusterQueue)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, replacement)
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), replacement)).To(gomega.Succeed())
		gomega.Expect(replacement.Status.Admission.PodSetAssignments[0].TopologyAssignment).To(gomega.Equal(originalAssignment))
		for _, pod := range pods[:7] {
			var survivor corev1.Pod
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &survivor)).To(gomega.Succeed())
			gomega.Expect(survivor.UID).To(gomega.Equal(pod.UID))
			gomega.Expect(survivor.Spec.NodeName).To(gomega.Equal(pod.Spec.NodeName))
			gomega.Expect(survivor.DeletionTimestamp.IsZero()).To(gomega.BeTrue())
		}

		ginkgo.By("ungating the new worker into the completed worker's reserved capacity")
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
		worker := &corev1.Pod{ObjectMeta: *job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *job.Spec.Template.Spec.DeepCopy()}
		worker.Name, worker.Namespace = "worker-8", ns.Name
		worker.Spec.TerminationGracePeriodSeconds = new(int64(0))
		worker.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
		metav1.SetMetaDataLabel(&worker.ObjectMeta, batchv1.JobCompletionIndexAnnotation, "8")
		behavioral.MustCreate(ctx, k8sClient, worker)
		pods = append(pods, worker)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(worker), worker)).To(gomega.Succeed())
			g.Expect(worker.Spec.SchedulingGates).To(gomega.BeEmpty())
			g.Expect(worker.Spec.NodeSelector).To(gomega.HaveKeyWithValue(tasBlockLabel, pods[7].Spec.NodeSelector[tasBlockLabel]))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should admit a pending workload into a trailing topology slice released by an elastic shrink", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithTAS, true)
		job := testingjob.MakeJob("slice-shrink", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(workloadjob.JobCompletionsEqualParallelismAnnotation, "true").
			Queue(kueue.LocalQueueName(localQueue.Name)).Indexed(true).Parallelism(4).Completions(4).
			PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			PodAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, tasBlockLabel).
			PodAnnotation(kueue.PodSetSliceSizeAnnotation, "2").
			Request(corev1.ResourceCPU, "500m").Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		origin := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &origin)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(job))
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
		originUID := origin.UID
		// Each block fits one slice of two workers; ranks fill the slices in assignment order.
		domains := tas.InternalFrom(origin.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains
		gomega.Expect(domains).To(gomega.ConsistOf(
			tas.TopologyDomainAssignment{Values: []string{"b1"}, Count: 2},
			tas.TopologyDomainAssignment{Values: []string{"b2"}, Count: 2},
		))
		keptBlock, freedBlock := domains[0].Values[0], domains[1].Values[0]

		ginkgo.By("running two topology slices of two ranked workers")
		// envtest has no Job controller or kubelet, so bind Pods from the admitted template.
		pods := make([]*corev1.Pod, 0, 4)
		ginkgo.DeferCleanup(func() {
			for _, pod := range pods {
				gomega.Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, pod, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))))).To(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
			}
		})
		for i := range 4 {
			pod := &corev1.Pod{ObjectMeta: *job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *job.Spec.Template.Spec.DeepCopy()}
			pod.Name, pod.Namespace = fmt.Sprintf("slice-shrink-%d", i), ns.Name
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
			metav1.SetMetaDataLabel(&pod.ObjectMeta, batchv1.JobCompletionIndexAnnotation, strconv.Itoa(i))
			if i >= 2 {
				// The trailing slice's Pods stay terminating until the test lets them go.
				pod.Finalizers = []string{"test.kueue.x-k8s.io/hold-termination"}
			}
			behavioral.MustCreate(ctx, k8sClient, pod)
			pods = append(pods, pod)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
				g.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty())
				g.Expect(pod.Spec.NodeSelector).To(gomega.HaveKeyWithValue(tasBlockLabel, domains[i/2].Values[0]))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.BindPodWithNode(ctx, k8sClient, pod.Spec.NodeSelector[tasBlockLabel], pod)
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod)
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
		}

		ginkgo.By("queuing a competitor that fits quota but only the trailing slice's block")
		waiting := testingjob.MakeJob("waiting", ns.Name).Queue(kueue.LocalQueueName(localQueue.Name)).
			Parallelism(2).Completions(2).NodeSelector(tasBlockLabel, freedBlock).
			PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Request(corev1.ResourceCPU, "500m").Obj()
		behavioral.MustCreate(ctx, k8sClient, waiting)
		waitingWL := behavioral.AwaitAndVerifyCreatedWorkload(ctx, k8sClient,
			types.NamespacedName{Namespace: ns.Name, Name: workloadjob.GetWorkloadNameForJob(waiting.Name, waiting.UID)}, waiting)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, waitingWL)

		ginkgo.By("shrinking to one slice and deleting the trailing slice's Pods")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			job.Spec.Parallelism = new(int32(2))
			job.Spec.Completions = new(int32(2))
			g.Expect(k8sClient.Update(ctx, job)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		for _, pod := range pods[2:] {
			gomega.Expect(k8sClient.Delete(ctx, pod)).To(gomega.Succeed())
		}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(origin.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("keeping both blocks reserved while the trailing slice's Pods are terminating")
		// The long duration spans the ungater's batched reconcile after the deletions.
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(waitingWL), waitingWL)).To(gomega.Succeed())
			g.Expect(workload.IsAdmitted(waitingWL)).To(gomega.BeFalse(), "terminating Pods still occupy the trailing block")
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(tas.InternalFrom(origin.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains).To(gomega.ConsistOf(
				tas.TopologyDomainAssignment{Values: []string{keptBlock}, Count: 2},
				tas.TopologyDomainAssignment{Values: []string{freedBlock}, Count: 2},
			))
		}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("finishing the trailing slice's Pods and releasing their block")
		for _, pod := range pods[2:] {
			gomega.Expect(k8sClient.Patch(ctx, pod, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
		}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(origin.Status.Admission).NotTo(gomega.BeNil())
			g.Expect(tas.InternalFrom(origin.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains).To(gomega.Equal(
				[]tas.TopologyDomainAssignment{{Values: []string{keptBlock}, Count: 2}}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("admitting the competitor into the released block")
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, waitingWL)
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(waitingWL), waitingWL)).To(gomega.Succeed())
		gomega.Expect(tas.InternalFrom(waitingWL.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains).To(gomega.Equal(
			[]tas.TopologyDomainAssignment{{Values: []string{freedBlock}, Count: 2}}))
		for _, pod := range pods[:2] {
			var survivor corev1.Pod
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &survivor)).To(gomega.Succeed())
			gomega.Expect(survivor.UID).To(gomega.Equal(pod.UID))
			gomega.Expect(survivor.Spec.NodeName).To(gomega.Equal(keptBlock))
			gomega.Expect(survivor.DeletionTimestamp.IsZero()).To(gomega.BeTrue())
		}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
		gomega.Expect(origin.UID).To(gomega.Equal(originUID))
		gomega.Expect(workload.IsAdmitted(&origin)).To(gomega.BeTrue())
		gomega.Expect(tas.InternalFrom(origin.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains).To(gomega.Equal(
			[]tas.TopologyDomainAssignment{{Values: []string{keptBlock}, Count: 2}}))
	})

	ginkgo.It("should keep the surviving Pods when an elastic Job regrows after releasing a trailing topology slice", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithTAS, true)
		job := testingjob.MakeJob("slice-regrow", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(workloadjob.JobCompletionsEqualParallelismAnnotation, "true").
			Queue(kueue.LocalQueueName(localQueue.Name)).Indexed(true).Parallelism(4).Completions(4).
			PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			PodAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, tasBlockLabel).
			PodAnnotation(kueue.PodSetSliceSizeAnnotation, "2").
			Request(corev1.ResourceCPU, "500m").Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		origin := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &origin)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(job))
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
		domains := tas.InternalFrom(origin.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains
		gomega.Expect(domains).To(gomega.ConsistOf(
			tas.TopologyDomainAssignment{Values: []string{"b1"}, Count: 2},
			tas.TopologyDomainAssignment{Values: []string{"b2"}, Count: 2},
		))
		keptBlock, freedBlock := domains[0].Values[0], domains[1].Values[0]

		ginkgo.By("running two topology slices of two ranked workers")
		// envtest has no Job controller or kubelet, so bind Pods from the admitted template.
		pods := make([]*corev1.Pod, 0, 6)
		ginkgo.DeferCleanup(func() {
			for _, pod := range pods {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
			}
		})
		for i := range 4 {
			pod := &corev1.Pod{ObjectMeta: *job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *job.Spec.Template.Spec.DeepCopy()}
			pod.Name, pod.Namespace = fmt.Sprintf("slice-regrow-%d", i), ns.Name
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
			metav1.SetMetaDataLabel(&pod.ObjectMeta, batchv1.JobCompletionIndexAnnotation, strconv.Itoa(i))
			behavioral.MustCreate(ctx, k8sClient, pod)
			pods = append(pods, pod)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
				g.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty())
				g.Expect(pod.Spec.NodeSelector).To(gomega.HaveKeyWithValue(tasBlockLabel, domains[i/2].Values[0]))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.BindPodWithNode(ctx, k8sClient, pod.Spec.NodeSelector[tasBlockLabel], pod)
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod)
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
		}
		survivors := pods[:2]

		ginkgo.By("shrinking to one slice and releasing the trailing slice")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			job.Spec.Parallelism = new(int32(2))
			job.Spec.Completions = new(int32(2))
			g.Expect(k8sClient.Update(ctx, job)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		for _, pod := range pods[2:] {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
		}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(origin.Status.Admission).NotTo(gomega.BeNil())
			g.Expect(tas.InternalFrom(origin.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains).To(gomega.Equal(
				[]tas.TopologyDomainAssignment{{Values: []string{keptBlock}, Count: 2}}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("growing back to two slices around the surviving slice")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			job.Spec.Parallelism = new(int32(4))
			job.Spec.Completions = new(int32(4))
			g.Expect(k8sClient.Update(ctx, job)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		replacement := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, &origin)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, replacement)
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(&origin))
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), replacement)).To(gomega.Succeed())
		gomega.Expect(tas.InternalFrom(replacement.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains).To(gomega.ConsistOf(
			tas.TopologyDomainAssignment{Values: []string{keptBlock}, Count: 2},
			tas.TopologyDomainAssignment{Values: []string{freedBlock}, Count: 2},
		))
		for _, pod := range survivors {
			var survivor corev1.Pod
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &survivor)).To(gomega.Succeed())
			gomega.Expect(survivor.UID).To(gomega.Equal(pod.UID))
			gomega.Expect(survivor.Spec.NodeName).To(gomega.Equal(keptBlock))
			gomega.Expect(survivor.Status.Phase).To(gomega.Equal(corev1.PodRunning))
			gomega.Expect(survivor.DeletionTimestamp.IsZero()).To(gomega.BeTrue())
		}

		ginkgo.By("ungating the regrown workers into the released block")
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(job))
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
		for i := 2; i < 4; i++ {
			pod := &corev1.Pod{ObjectMeta: *job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *job.Spec.Template.Spec.DeepCopy()}
			pod.Name, pod.Namespace = fmt.Sprintf("slice-regrown-%d", i), ns.Name
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
			metav1.SetMetaDataLabel(&pod.ObjectMeta, batchv1.JobCompletionIndexAnnotation, strconv.Itoa(i))
			behavioral.MustCreate(ctx, k8sClient, pod)
			pods = append(pods, pod)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
				g.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty())
				g.Expect(pod.Spec.NodeSelector).To(gomega.HaveKeyWithValue(tasBlockLabel, freedBlock))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		ginkgo.By("keeping the regrown admission and the surviving Pods after the regrown workers are ungated")
		// The long duration spans the ungater's next batched reconcile after the last ungate.
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), replacement)).To(gomega.Succeed())
			g.Expect(workload.IsAdmitted(replacement)).To(gomega.BeTrue())
			g.Expect(replacement.Status.Conditions).NotTo(utiltesting.HaveConditionStatusTrue(kueue.WorkloadEvicted))
			g.Expect(tas.InternalFrom(replacement.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains).To(gomega.ConsistOf(
				tas.TopologyDomainAssignment{Values: []string{keptBlock}, Count: 2},
				tas.TopologyDomainAssignment{Values: []string{freedBlock}, Count: 2},
			))
			for _, pod := range survivors {
				var survivor corev1.Pod
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &survivor)).To(gomega.Succeed())
				g.Expect(survivor.UID).To(gomega.Equal(pod.UID))
				g.Expect(survivor.Spec.NodeName).To(gomega.Equal(keptBlock))
				g.Expect(survivor.Status.Phase).To(gomega.Equal(corev1.PodRunning))
				g.Expect(survivor.DeletionTimestamp.IsZero()).To(gomega.BeTrue())
			}
		}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("should release topology capacity at zero and readmit an elastic job on regrowth", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithTAS, true)
		job := testingjob.MakeJob("scale-to-zero", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).Parallelism(1).Completions(2).
			NodeSelector(tasBlockLabel, "b1").
			PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Request(corev1.ResourceCPU, "1").Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		origin := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &origin)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			g.Expect(ptr.Deref(job.Spec.Suspend, true)).To(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("running a Pod that fills the requested topology domain")
		// envtest has no Job controller or kubelet, so create and bind its Pod.
		pod := &corev1.Pod{ObjectMeta: *job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *job.Spec.Template.Spec.DeepCopy()}
		pod.Name, pod.Namespace = "before-zero", ns.Name
		pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
		behavioral.MustCreate(ctx, k8sClient, pod)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
		})
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
			g.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		integration.BindPodWithNode(ctx, k8sClient, "b1", pod)
		integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod)

		ginkgo.By("queuing a competitor that fits quota but not the occupied domain")
		waiting := testingjob.MakeJob("waiting", ns.Name).Queue(kueue.LocalQueueName(localQueue.Name)).
			NodeSelector(tasBlockLabel, "b1").PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Request(corev1.ResourceCPU, "1").Obj()
		behavioral.MustCreate(ctx, k8sClient, waiting)
		waitingWL := behavioral.AwaitAndVerifyCreatedWorkload(ctx, k8sClient,
			types.NamespacedName{Namespace: ns.Name, Name: workloadjob.GetWorkloadNameForJob(waiting.Name, waiting.UID)}, waiting)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, waitingWL)

		ginkgo.By("shrinking to zero and removing the last Pod")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			job.Spec.Parallelism = new(int32(0))
			g.Expect(k8sClient.Update(ctx, job)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(origin.Spec.PodSets[0].Count).To(gomega.BeZero())
			g.Expect(origin.Status.Admission).NotTo(gomega.BeNil())
			g.Expect(origin.Status.Admission.PodSetAssignments[0].TopologyAssignment).To(gomega.BeNil())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, waitingWL)

		ginkgo.By("growing again while the competitor holds the released capacity")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			job.Spec.Parallelism = new(int32(1))
			g.Expect(k8sClient.Update(ctx, job)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		replacement := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, &origin)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, replacement)

		ginkgo.By("finishing the competitor and admitting the replacement slice")
		integration.FinishWorkloads(ctx, k8sClient, waitingWL)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, replacement)
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(&origin))
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), replacement)).To(gomega.Succeed())
			assignment := replacement.Status.Admission.PodSetAssignments[0]
			g.Expect(assignment.TopologyAssignment).NotTo(gomega.BeNil())
			g.Expect(tas.InternalFrom(assignment.TopologyAssignment).Domains).To(gomega.Equal([]tas.TopologyDomainAssignment{{Values: []string{"b1"}, Count: 1}}))
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			g.Expect(ptr.Deref(job.Spec.Suspend, true)).To(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("ungating a replacement Pod with its fresh topology assignment")
		recovered := &corev1.Pod{ObjectMeta: *job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *job.Spec.Template.Spec.DeepCopy()}
		recovered.Name, recovered.Namespace = "after-zero", ns.Name
		recovered.Spec.TerminationGracePeriodSeconds = new(int64(0))
		recovered.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
		behavioral.MustCreate(ctx, k8sClient, recovered)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, recovered, true)
		})
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(recovered), recovered)).To(gomega.Succeed())
			g.Expect(recovered.Spec.SchedulingGates).To(gomega.BeEmpty())
			g.Expect(recovered.Spec.NodeSelector).To(gomega.HaveKeyWithValue(tasBlockLabel, "b1"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should readmit an elastic job when regrowth is requested before the last Pod stops", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithTAS, true)
		job := testingjob.MakeJob("regrow-before-stop", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).Parallelism(1).Completions(2).
			NodeSelector(tasBlockLabel, "b1").
			PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Request(corev1.ResourceCPU, "1").Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		origin := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &origin)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(job))
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())

		ginkgo.By("running the first Pod in the assigned topology domain")
		pod := &corev1.Pod{ObjectMeta: *job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *job.Spec.Template.Spec.DeepCopy()}
		pod.Name, pod.Namespace = "before-regrowth", ns.Name
		pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
		behavioral.MustCreate(ctx, k8sClient, pod)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
		})
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
			g.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		integration.BindPodWithNode(ctx, k8sClient, "b1", pod)
		integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod)

		ginkgo.By("shrinking to zero while the first Pod is still running")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			job.Spec.Parallelism = new(int32(0))
			g.Expect(k8sClient.Update(ctx, job)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(origin.Spec.PodSets[0].Count).To(gomega.BeZero())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(origin.Spec.PodSets[0].Count).To(gomega.BeZero())
			g.Expect(origin.Status.Admission).NotTo(gomega.BeNil())
			assignment := origin.Status.Admission.PodSetAssignments[0].TopologyAssignment
			g.Expect(assignment).NotTo(gomega.BeNil())
			g.Expect(tas.InternalFrom(assignment).Domains).To(gomega.Equal([]tas.TopologyDomainAssignment{{Values: []string{"b1"}, Count: 1}}))
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
			g.Expect(pod.Status.Phase).To(gomega.Equal(corev1.PodRunning))
			g.Expect(pod.DeletionTimestamp.IsZero()).To(gomega.BeTrue())
		}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("regrowing before deleting the original Pod")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
			job.Spec.Parallelism = new(int32(1))
			g.Expect(k8sClient.Update(ctx, job)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		replacement := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, &origin)
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
		gomega.Expect(pod.Status.Phase).To(gomega.Equal(corev1.PodRunning))
		gomega.Expect(pod.DeletionTimestamp.IsZero()).To(gomega.BeTrue())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, replacement)
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(&origin))
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), replacement)).To(gomega.Succeed())
			assignment := replacement.Status.Admission.PodSetAssignments[0].TopologyAssignment
			g.Expect(assignment).NotTo(gomega.BeNil())
			g.Expect(tas.InternalFrom(assignment).Domains).To(gomega.Equal([]tas.TopologyDomainAssignment{{Values: []string{"b1"}, Count: 1}}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(job))
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())

		ginkgo.By("ungating the replacement Pod from the Job template")
		recovered := &corev1.Pod{ObjectMeta: *job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *job.Spec.Template.Spec.DeepCopy()}
		recovered.Name, recovered.Namespace = "after-regrowth", ns.Name
		recovered.Spec.TerminationGracePeriodSeconds = new(int64(0))
		recovered.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
		behavioral.MustCreate(ctx, k8sClient, recovered)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, recovered, true)
		})
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(recovered), recovered)).To(gomega.Succeed())
			g.Expect(recovered.Spec.SchedulingGates).To(gomega.BeEmpty())
			g.Expect(recovered.Spec.NodeSelector).To(gomega.HaveKeyWithValue(tasBlockLabel, "b1"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should scale up an elastic job with TAS unconstrained topology", func() {
		job := testingjob.MakeJob("elastic-job", ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Parallelism(1).
			Completions(10).
			Request(corev1.ResourceCPU, "100m").
			Obj()

		ginkgo.By("creating an elastic job with unconstrained topology", func() {
			behavioral.MustCreate(ctx, k8sClient, job)
		})

		var originalWorkload *kueue.Workload
		ginkgo.By("verify the workload is created and admitted with topology assignment", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				workloads := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
				g.Expect(workloads.Items).Should(gomega.HaveLen(1))
				originalWorkload = &workloads.Items[0]
				g.Expect(originalWorkload.Spec.PodSets).Should(gomega.HaveLen(1))
				g.Expect(originalWorkload.Spec.PodSets[0].TopologyRequest).ShouldNot(gomega.BeNil())
				g.Expect(originalWorkload.Spec.PodSets[0].TopologyRequest.Unconstrained).Should(gomega.Equal(new(true)))
				g.Expect(originalWorkload.Status.Admission).ShouldNot(gomega.BeNil())
				g.Expect(originalWorkload.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
				g.Expect(originalWorkload.Status.Admission.PodSetAssignments[0].TopologyAssignment).ShouldNot(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("scale up the job by increasing parallelism", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
				job.Spec.Parallelism = new(int32(2))
				g.Expect(k8sClient.Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify a new workload slice is created and admitted with topology assignment", func() {
			newWorkload := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, originalWorkload)
			gomega.Expect(newWorkload).ShouldNot(gomega.BeNil(), "Expected a new workload slice to be created")

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(newWorkload), newWorkload)).To(gomega.Succeed())
				g.Expect(newWorkload.Status.Admission).ShouldNot(gomega.BeNil(), "New workload should be admitted")
				g.Expect(newWorkload.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
				g.Expect(newWorkload.Status.Admission.PodSetAssignments[0].TopologyAssignment).ShouldNot(gomega.BeNil(),
					"New workload slice should have topology assignment")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("Job controller with ObjectRetentionPolicies", func() {
	var (
		enableWaitForPodsReady  bool
		afterDeactivatedByKueue *metav1.Duration
		afterFinished           *metav1.Duration

		ns *corev1.Namespace
		fl *kueue.ResourceFlavor
		cq *kueue.ClusterQueue
		lq *kueue.LocalQueue
	)

	ginkgo.JustBeforeEach(func() {
		var waitForPodsReady *configapi.WaitForPodsReady
		if enableWaitForPodsReady {
			waitForPodsReady = &configapi.WaitForPodsReady{
				BlockAdmission:  new(true),
				Timeout:         metav1.Duration{Duration: behavioral.TinyTimeout},
				RecoveryTimeout: nil,
				RequeuingStrategy: &configapi.RequeuingStrategy{
					Timestamp:          new(configapi.EvictionTimestamp),
					BackoffBaseSeconds: new(int32(1)),
					BackoffLimitCount:  new(int32(1)),
				},
			}
		}

		configuration := &configapi.Configuration{
			ObjectRetentionPolicies: &configapi.ObjectRetentionPolicies{
				Workloads: &configapi.WorkloadRetentionPolicy{
					AfterDeactivatedByKueue: afterDeactivatedByKueue,
					AfterFinished:           afterFinished,
				},
			},
			WaitForPodsReady: waitForPodsReady,
		}

		fwk.StartManagerForSpec(ctx, cfg, managerAndControllersSetup(false, false, configuration,
			jobframework.WithObjectRetentionPolicies(configuration.ObjectRetentionPolicies),
			jobframework.WithWaitForPodsReady(waitForPodsReady),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")

		fl = utiltestingapi.MakeResourceFlavor("fl").Obj()
		behavioral.MustCreate(ctx, k8sClient, fl)

		cq = utiltestingapi.MakeClusterQueue("cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(fl.Name).Resource(corev1.ResourceCPU, "5").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)

		lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)
	})

	ginkgo.JustAfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, fl, true)

		afterDeactivatedByKueue = nil
		afterFinished = nil
	})

	ginkgo.When("WaitForPodsReady disabled", func() {
		ginkgo.When("tiny deactivation retention period", func() {
			ginkgo.BeforeEach(func() {
				enableWaitForPodsReady = true
				afterDeactivatedByKueue = &metav1.Duration{Duration: behavioral.TinyTimeout}
			})

			ginkgo.It("shouldn't delete job when it is deactivated manually", framework.SlowSpec, func() {
				job := testingjob.MakeJob("job", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Request(corev1.ResourceCPU, "2").
					Obj()
				ginkgo.By("Creating a Job", func() {
					behavioral.MustCreate(ctx, k8sClient, job)
				})

				wlKey := types.NamespacedName{
					Namespace: job.Namespace,
					Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
				}
				wl := &kueue.Workload{}

				ginkgo.By("Waiting for the Workload to be created", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Admitting the Workload", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "1m").
							Count(wl.Spec.PodSets[0].Count).
							Obj()).
						Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
				})

				ginkgo.By("Deactivating the Workload", func() {
					behavioral.DeactivateWorkload(ctx, k8sClient, wlKey)
				})

				ginkgo.By("Checking that the Job is deleted", func() {
					createdJob := &batchv1.Job{}
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)).Should(gomega.Succeed())
						g.Expect(createdJob.GetDeletionTimestamp()).To(gomega.BeNil())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})
		})

		ginkgo.When("tiny finish retention period", func() {
			ginkgo.BeforeEach(func() {
				enableWaitForPodsReady = true
				afterFinished = &metav1.Duration{Duration: behavioral.TinyTimeout}
			})

			ginkgo.It("should delete orphaned Workload after finishing if the Job is deleted with PropagationPolicy=DeletePropagationOrphan", func() {
				job := testingjob.MakeJob("job", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, job)

				wlKey := types.NamespacedName{
					Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
					Namespace: ns.Name,
				}
				wl := &kueue.Workload{}

				ginkgo.By("Waiting for the Workload to be created", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Admitting the Workload", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "1m").
							Count(wl.Spec.PodSets[0].Count).
							Obj()).
						Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
				})

				// In a real scenario, it should be cleared after deletion.
				// But sometimes the Job reconciler runs faster than the Workload reconciler.
				// To reproduce that exact scenario, we should make the Workload orphaned.
				ginkgo.By("Clear ownerReferences", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
						wl.OwnerReferences = nil
						g.Expect(k8sClient.Update(ctx, wl)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Delete the Job with PropagationPolicy=DeletePropagationOrphan", func() {
					gomega.Expect(k8sClient.Delete(ctx, job, &client.DeleteOptions{PropagationPolicy: new(metav1.DeletePropagationOrphan)})).To(gomega.Succeed())
				})

				ginkgo.By("Checking that the Workload is deleted", func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, false)
				})
			})
		})
	})

	ginkgo.When("WaitForPodsReady enabled", func() {
		ginkgo.BeforeEach(func() {
			enableWaitForPodsReady = true
		})

		ginkgo.When("tiny deactivation retention period", func() {
			ginkgo.BeforeEach(func() {
				afterDeactivatedByKueue = &metav1.Duration{Duration: behavioral.TinyTimeout}
			})

			ginkgo.It("should delete job", framework.SlowSpec, func() {
				job := testingjob.MakeJob("job", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Request(corev1.ResourceCPU, "2").
					Obj()
				ginkgo.By("Creating a Job", func() {
					behavioral.MustCreate(ctx, k8sClient, job)
				})

				wlKey := types.NamespacedName{
					Namespace: job.Namespace,
					Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
				}
				wl := &kueue.Workload{}

				ginkgo.By("Waiting for the Workload to be created", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "1m").
						Count(wl.Spec.PodSets[0].Count).
						Obj()).
					Obj()

				ginkgo.By("Admitting the Workload", func() {
					integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
				})

				ginkgo.By("checking the workload is requeued", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
						g.Expect(wl.Status.RequeueState).ShouldNot(gomega.BeNil())
						g.Expect(wl.Status.RequeueState.Count).Should(gomega.Equal(new(int32(1))))
						g.Expect(wl.Status.RequeueState.RequeueAt).Should(gomega.BeNil())
						g.Expect(wl.Status.Conditions).To(gomega.ContainElements(
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadPodsReady,
								Status:  metav1.ConditionFalse,
								Reason:  kueue.WorkloadWaitForStart,
								Message: "Not all pods are ready or succeeded",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadQuotaReserved,
								Status:  metav1.ConditionFalse,
								Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
								Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadEvicted,
								Status:  metav1.ConditionTrue,
								Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
								Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadAdmitted,
								Status:  metav1.ConditionFalse,
								Reason:  "NoReservation",
								Message: "The workload has no reservation",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadRequeued,
								Status:  metav1.ConditionTrue,
								Reason:  kueue.WorkloadBackoffFinished,
								Message: "The workload backoff was finished",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
						))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("re-admit the workload to exceed the backoffLimitCount", func() {
					integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
				})

				ginkgo.By("Checking that the Job is deleted", func() {
					createdJob := &batchv1.Job{}
					gomega.Eventually(func(g gomega.Gomega) {
						err := k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)
						if apierrors.IsNotFound(err) {
							return
						}
						g.Expect(err).NotTo(gomega.HaveOccurred())
						g.Expect(createdJob.GetDeletionTimestamp()).ToNot(gomega.BeNil())
					}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})
		})

		ginkgo.When("long deactivation retention period", func() {
			ginkgo.BeforeEach(func() {
				afterDeactivatedByKueue = &metav1.Duration{Duration: behavioral.MediumTimeout}
			})

			ginkgo.It("shouldn't delete job", framework.SlowSpec, func() {
				job := testingjob.MakeJob("job", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Request(corev1.ResourceCPU, "2").
					Obj()
				ginkgo.By("Create a Job", func() {
					behavioral.MustCreate(ctx, k8sClient, job)
				})

				wlKey := types.NamespacedName{
					Namespace: job.Namespace,
					Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
				}
				wl := &kueue.Workload{}

				ginkgo.By("Waiting for the Workload to be created", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "1m").
						Count(wl.Spec.PodSets[0].Count).
						Obj()).
					Obj()

				ginkgo.By("Admitting the Workload", func() {
					integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
				})

				ginkgo.By("checking the workload is requeued", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
						g.Expect(wl.Status.RequeueState).ShouldNot(gomega.BeNil())
						g.Expect(wl.Status.RequeueState.Count).Should(gomega.Equal(new(int32(1))))
						g.Expect(wl.Status.RequeueState.RequeueAt).Should(gomega.BeNil())
						g.Expect(wl.Status.Conditions).To(gomega.ContainElements(
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadPodsReady,
								Status:  metav1.ConditionFalse,
								Reason:  kueue.WorkloadWaitForStart,
								Message: "Not all pods are ready or succeeded",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadQuotaReserved,
								Status:  metav1.ConditionFalse,
								Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
								Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadEvicted,
								Status:  metav1.ConditionTrue,
								Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
								Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadAdmitted,
								Status:  metav1.ConditionFalse,
								Reason:  "NoReservation",
								Message: "The workload has no reservation",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadRequeued,
								Status:  metav1.ConditionTrue,
								Reason:  kueue.WorkloadBackoffFinished,
								Message: "The workload backoff was finished",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
						))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("re-admit the workload to exceed the backoffLimitCount", func() {
					integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
				})

				ginkgo.By("Checking that the Job is not deleted", func() {
					createdJob := &batchv1.Job{}
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)).Should(gomega.Succeed())
						g.Expect(createdJob.GetDeletionTimestamp()).Should(gomega.BeNil())
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})
			})
		})
	})
})

// watchClusterQueueQuota watches the ClusterQueue cqName and records every status that reserves
// more cpu than quota or has more than one reserving workload. The returned func stops the watch
// and returns the recorded statuses.
func watchClusterQueueQuota(cqName string, quota resource.Quantity) (stop func() []string) {
	ginkgo.GinkgoHelper()
	watchClient, ok := k8sClient.(client.WithWatch)
	gomega.Expect(ok).Should(gomega.BeTrue(), "k8sClient must implement client.WithWatch")
	watcher, err := watchClient.Watch(ctx, &kueue.ClusterQueueList{})
	gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
	var violations []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range watcher.ResultChan() {
			cq, ok := ev.Object.(*kueue.ClusterQueue)
			if !ok || cq.Name != cqName {
				continue
			}
			var cpu resource.Quantity
			for _, f := range cq.Status.FlavorsReservation {
				for _, r := range f.Resources {
					if r.Name == corev1.ResourceCPU {
						cpu.Add(r.Total)
					}
				}
			}
			if cpu.Cmp(quota) > 0 || cq.Status.ReservingWorkloads > 1 {
				violations = append(violations, fmt.Sprintf("reserved cpu %s, reserving workloads %d", cpu.String(), cq.Status.ReservingWorkloads))
			}
		}
	}()
	return func() []string {
		watcher.Stop()
		<-done
		return violations
	}
}

// setJobParallelism updates the parallelism of job.
func setJobParallelism(job *batchv1.Job, parallelism int32) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
		job.Spec.Parallelism = new(parallelism)
		g.Expect(k8sClient.Update(ctx, job)).Should(gomega.Succeed())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}

// expectUnfinishedSliceCounts waits until the unfinished workload slices in nsName that are admitted,
// or pending when admitted is false, have the given first PodSet counts.
func expectUnfinishedSliceCounts(nsName string, admitted bool, counts ...int32) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		workloads := &kueue.WorkloadList{}
		g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(nsName))).Should(gomega.Succeed())
		var got []int32
		for i := range workloads.Items {
			wl := &workloads.Items[i]
			if !workload.IsFinished(wl) && workload.IsAdmitted(wl) == admitted {
				got = append(got, wl.Spec.PodSets[0].Count)
			}
		}
		g.Expect(got).Should(gomega.Equal(counts))
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}

func ungatedPodNames(g gomega.Gomega, nsName, gateName string) sets.Set[string] {
	ginkgo.GinkgoHelper()
	pods := &corev1.PodList{}
	g.Expect(k8sClient.List(ctx, pods, client.InNamespace(nsName))).Should(gomega.Succeed())
	ungated := sets.New[string]()
	for i := range pods.Items {
		if !utilpod.HasGate(&pods.Items[i], gateName) {
			ungated.Insert(pods.Items[i].Name)
		}
	}
	return ungated
}

var _ = ginkgo.DescribeTable("Elastic resize preemption retains occupied capacity",
	func(tasEnabled bool) {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TopologyAwareScheduling, tasEnabled)
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithTAS, tasEnabled)
		fwk.StartManagerForSpec(ctx, cfg, managerAndControllersSetup(tasEnabled, true, nil))

		ns := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "resize-preemption-")
		nodes := []corev1.Node{}
		for _, name := range []string{"resize-node-a", "resize-node-b"} {
			nodes = append(nodes, *testingnode.MakeNode(name).
				Label("node-group", "resize-preemption").Label(corev1.LabelHostname, name).
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("2Gi"),
					corev1.ResourcePods: resource.MustParse("10"), "nvidia.com/gpu": resource.MustParse("2"),
				}).Ready().Obj())
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
		ginkgo.DeferCleanup(func() {
			for i := range nodes {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
			}
		})
		flavor := utiltestingapi.MakeResourceFlavor("resize-preemption").NodeLabel("node-group", "resize-preemption").Obj()
		if tasEnabled {
			topology := utiltestingapi.MakeTopology("resize-preemption").Levels(corev1.LabelHostname).Obj()
			behavioral.MustCreate(ctx, k8sClient, topology)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true) })
			flavor.Spec.TopologyName = new(kueue.TopologyReference(topology.Name))
		}
		behavioral.MustCreate(ctx, k8sClient, flavor)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true) })
		cq := utiltestingapi.MakeClusterQueue("resize-preemption").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).
				Resource(corev1.ResourceCPU, "4").Resource(corev1.ResourceMemory, "4Gi").Resource("nvidia.com/gpu", "4").Obj()).
			Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true) })
		lq := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)
		priority := utiltestingapi.MakeWorkloadPriorityClass("resize-urgent").PriorityValue(100).Obj()
		behavioral.MustCreate(ctx, k8sClient, priority)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, priority, true) })

		ginkgo.DeferCleanup(func() { gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed()) })

		ginkgo.By("admitting the victim at its original size")
		victim := testingjob.MakeJob("victim", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(lq.Name)).Parallelism(3).Completions(5).
			Request(corev1.ResourceCPU, "1").Request(corev1.ResourceMemory, "512Mi").Request("nvidia.com/gpu", "1").Limit("nvidia.com/gpu", "1").Obj()
		if tasEnabled {
			victim.Spec.Template.Annotations = map[string]string{kueue.PodSetUnconstrainedTopologyAnnotation: "true"}
		}
		behavioral.MustCreate(ctx, k8sClient, victim)
		origin := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &origin)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(victim), victim)).To(gomega.Succeed())
			g.Expect(ptr.Deref(victim.Spec.Suspend, true)).To(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		// envtest has no Job controller or kubelet. Materialize the real admitted
		// template, then hold its Pods Running until the controller requests suspension.
		ginkgo.By("holding the original workers running")
		pods := make([]*corev1.Pod, 0, 3)
		ginkgo.DeferCleanup(func() {
			for _, p := range pods {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, p, true)
			}
		})
		for i := range 3 {
			p := &corev1.Pod{ObjectMeta: *victim.Spec.Template.ObjectMeta.DeepCopy(), Spec: *victim.Spec.Template.Spec.DeepCopy()}
			p.Name, p.Namespace = fmt.Sprintf("victim-%d", i), ns.Name
			p.Spec.TerminationGracePeriodSeconds = new(int64(0))
			p.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(victim, batchv1.SchemeGroupVersion.WithKind("Job"))}
			behavioral.MustCreate(ctx, k8sClient, p)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), p)).To(gomega.Succeed())
				g.Expect(p.Spec.SchedulingGates).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			node := nodes[i/2].Name
			if tasEnabled {
				node = p.Spec.NodeSelector[corev1.LabelHostname]
			}
			integration.BindPodWithNode(ctx, k8sClient, node, p)
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, p)
			pods = append(pods, p)
		}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(victim), victim)).To(gomega.Succeed())
			victim.Status.Active = 3
			g.Expect(k8sClient.Status().Update(ctx, victim)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("requesting growth beyond capacity, leaving the original Pods running")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(victim), victim)).To(gomega.Succeed())
			victim.Spec.Parallelism = new(int32(5))
			g.Expect(k8sClient.Update(ctx, victim)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		replacement := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, &origin)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, replacement)

		ginkgo.By("submitting a higher-priority Job that requires preemption")
		urgent := testingjob.MakeJob("urgent", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).
			WorkloadPriorityClass(priority.Name).Parallelism(2).Completions(2).
			Request(corev1.ResourceCPU, "1").Request(corev1.ResourceMemory, "512Mi").Request("nvidia.com/gpu", "1").Limit("nvidia.com/gpu", "1").Obj()
		if tasEnabled {
			urgent.Spec.Template.Annotations = map[string]string{kueue.PodSetUnconstrainedTopologyAnnotation: "true"}
		}
		behavioral.MustCreate(ctx, k8sClient, urgent)
		urgentWL := behavioral.AwaitAndVerifyCreatedWorkload(ctx, k8sClient, types.NamespacedName{Namespace: ns.Name, Name: workloadjob.GetWorkloadNameForJob(urgent.Name, urgent.UID)}, urgent)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(workload.IsEvicted(&origin)).To(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("suspending the victim before releasing capacity still occupied by its Pods")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(victim), victim)).To(gomega.Succeed())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(urgentWL), urgentWL)).To(gomega.Succeed())
			g.Expect(ptr.Deref(victim.Spec.Suspend, false)).To(gomega.BeTrue(),
				"origin finished=%t, urgent admitted=%t, active Pods=%d", workload.IsFinished(&origin), workload.IsAdmitted(urgentWL), victim.Status.Active)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		ginkgo.By("retaining the reservation while the suspended Job still has active Pods")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&origin), &origin)).To(gomega.Succeed())
			g.Expect(workload.IsFinished(&origin)).To(gomega.BeFalse())
			g.Expect(workload.HasQuotaReservation(&origin)).To(gomega.BeTrue())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(urgentWL), urgentWL)).To(gomega.Succeed())
			g.Expect(workload.IsAdmitted(urgentWL)).To(gomega.BeFalse())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("simulating Pod termination after suspension and allowing the urgent job to start")
		for _, p := range pods {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, p, true)
		}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(victim), victim)).To(gomega.Succeed())
			victim.Status.Active = 0
			g.Expect(k8sClient.Status().Update(ctx, victim)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, urgentWL)
	},
	ginkgo.Entry("without TAS", false),
	ginkgo.Entry("with TAS", true),
)

var _ = ginkgo.Describe("Job with elastic jobs via workload-slices support", func() {
	var (
		ns             *corev1.Namespace
		resourceFlavor *kueue.ResourceFlavor
		clusterQueue   *kueue.ClusterQueue
		localQueue     *kueue.LocalQueue
	)
	cpuNominalQuota := 5

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerAndControllersSetup(false, true, nil))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")

		resourceFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, resourceFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("default").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).Resource(corev1.ResourceCPU, strconv.Itoa(cpuNominalQuota)).Obj()).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
			}).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("default", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, localQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
	})

	ginkgo.It("Should stop ungating once the slice holding the reservation is evicted", framework.SlowSpec, func() {
		// Eviction is two writes: the condition is set first and the
		// reservation released after, and the reconciler only releases it once
		// the job is no longer active. In between the slice still reports the
		// capacity it is giving up, and the ungater used to keep letting pods
		// through against it.
		testJob := testingjob.MakeJob("evicting-slice", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(3).
			Completions(3).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, testJob)

		var (
			slice  *kueue.Workload
			podSet kueue.PodSetReference
		)
		ginkgo.By("admitting the slice at three pods", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				workloads := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
				g.Expect(workloads.Items).Should(gomega.HaveLen(1))
				slice = &workloads.Items[0]
				g.Expect(workload.IsAdmitted(slice)).Should(gomega.BeTrue())
				g.Expect(slice.Spec.PodSets[0].Count).Should(gomega.BeEquivalentTo(int32(3)))
				podSet = slice.Spec.PodSets[0].Name
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		mintGatedPod := func(name string) {
			ginkgo.GinkgoHelper()
			pod := testingpod.MakePod(name, ns.Name).
				Annotation(kueue.WorkloadAnnotation, slice.Name).
				Annotation(kueue.WorkloadSliceNameAnnotation, slice.Name).
				Label(pkgconstants.PodSetLabel, string(podSet)).
				Gate(kueue.ElasticJobSchedulingGate).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, pod)
		}

		ginkgo.By("ungating two pods, which leaves room under the granted three", func() {
			mintGatedPod("pod-0")
			mintGatedPod("pod-1")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(sets.List(ungatedPodNames(g, ns.Name, kueue.ElasticJobSchedulingGate))).Should(gomega.HaveLen(2))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		// The reservation is cleared by the job reconciler only once the job is
		// no longer active, so an active job is what holds the window open.
		ginkgo.By("reporting the job as active", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
				testJob.Status.Active = 1
				g.Expect(k8sClient.Status().Update(ctx, testJob)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("evicting the slice while it still holds its reservation", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), slice)).Should(gomega.Succeed())
				apimeta.SetStatusCondition(&slice.Status.Conditions, metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPreemption,
					Message: "preempted",
				})
				g.Expect(k8sClient.Status().Update(ctx, slice)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), slice)).Should(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(slice)).Should(gomega.BeTrue())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("the third pod stays gated, since the capacity it would take is being released", func() {
			mintGatedPod("pod-2")
			// The usual window is shorter than the second or so the ungater
			// takes to reach a newly created pod.
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(sets.List(ungatedPodNames(g, ns.Name, kueue.ElasticJobSchedulingGate))).Should(gomega.HaveLen(2))
			}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
		})

		// The same pod goes through once the slice is live again, which is what
		// separates the assertion above from a reconcile that never happened.
		ginkgo.By("ungating it after the eviction is undone", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), slice)).Should(gomega.Succeed())
				apimeta.RemoveStatusCondition(&slice.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(k8sClient.Status().Update(ctx, slice)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(sets.List(ungatedPodNames(g, ns.Name, kueue.ElasticJobSchedulingGate))).Should(gomega.HaveLen(3))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should ungate a pod carrying a stale provisioning-consume annotation when its active slice has no provisioning admission check", framework.SlowSpec, func() {
		// Regression test: podAdmissionCompatible used to read the active
		// slice PodSetUpdates annotations with a plain map index, so a key
		// the slice never sets (because this ClusterQueue has no
		// ProvisioningRequest admission check) came back as "". A pod still
		// carrying a leftover consume annotation from an earlier admission
		// then compared unequal to "" and was reported as conflicting, which
		// left it permanently gated. The absent keys must be skipped instead of
		// compared as empty.
		testJob := testingjob.MakeJob("no-provisioning-check", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(1).
			Completions(1).
			Obj()

		ginkgo.By("creating and admitting the elastic job's workload slice")
		behavioral.MustCreate(ctx, k8sClient, testJob)
		var slice *kueue.Workload
		var podSet kueue.PodSetReference
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			slice = &workloads.Items[0]
			g.Expect(workload.IsAdmitted(slice)).Should(gomega.BeTrue())
			podSet = slice.Spec.PodSets[0].Name
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the admitted slice has no ProvisioningRequest admission check of its own")
		gomega.Expect(slice.Status.AdmissionChecks).Should(gomega.BeEmpty())

		ginkgo.By("creating a gated pod that already carries a stale provisioning-consume annotation")
		gatedPod := testingpod.MakePod("worker-0", ns.Name).
			Annotation(kueue.WorkloadAnnotation, slice.Name).
			Annotation(kueue.WorkloadSliceNameAnnotation, slice.Name).
			Annotation(autoscaling.ProvisioningRequestPodAnnotationKey, "stale-provisioning-request").
			Annotation(autoscaling.ProvisioningClassPodAnnotationKey, "stale-provisioning-class").
			Label(pkgconstants.PodSetLabel, string(podSet)).
			Gate(kueue.ElasticJobSchedulingGate).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, gatedPod)

		ginkgo.By("the ungater removes the elastic scheduling gate instead of treating the stale annotation as a conflict")
		gomega.Eventually(func(g gomega.Gomega) {
			var got corev1.Pod
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gatedPod), &got)).To(gomega.Succeed())
			g.Expect(got.Spec.SchedulingGates).ShouldNot(gomega.ContainElement(
				corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should support job scale-down and scale-up", framework.SlowSpec, func() {
		testJob := testingjob.MakeJob("job1", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "100m").
			Parallelism(3).
			Completions(3).
			Obj()

		var testJobWorkload *kueue.Workload

		ginkgo.By("creating a job")
		behavioral.MustCreate(ctx, k8sClient, testJob)

		ginkgo.By("admitting the job's workload")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			testJobWorkload = &workloads.Items[0]
			g.Expect(workload.IsAdmitted(testJobWorkload)).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the job is unsuspended")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(testJob.Spec.Suspend, false)).Should(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("resource flavor utilization is correctly recorded")
		gomega.Eventually(func(g gomega.Gomega) {
			cq := &kueue.ClusterQueue{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), cq)).Should(gomega.Succeed())
			g.Expect(len(cq.Status.FlavorsUsage)).Should(gomega.BeEquivalentTo(1))
			g.Expect(len(cq.Status.FlavorsUsage[0].Resources)).Should(gomega.BeEquivalentTo(1))
			g.Expect(cq.Status.FlavorsUsage[0].Resources[0].Total).Should(gomega.BeEquivalentTo(resource.MustParse("300m")))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("reducing the job's parallelism to emulate scale-down operation")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Spec.Parallelism = new(int32(1))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("resource flavor utilization is correctly updated")
		gomega.Eventually(func(g gomega.Gomega) {
			cq := &kueue.ClusterQueue{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), cq)).Should(gomega.Succeed())
			g.Expect(len(cq.Status.FlavorsUsage)).Should(gomega.BeEquivalentTo(1))
			g.Expect(len(cq.Status.FlavorsUsage[0].Resources)).Should(gomega.BeEquivalentTo(1))
			g.Expect(cq.Status.FlavorsUsage[0].Resources[0].Total).Should(gomega.BeEquivalentTo(resource.MustParse("100m")))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("assert the job's workload is updated and still admitted")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			g.Expect(workloads.Items[0].Spec.PodSets[0].Count).Should(gomega.BeEquivalentTo(int32(1)))
			g.Expect(workloads.Items[0].UID).Should(gomega.BeEquivalentTo(testJobWorkload.UID))
			testJobWorkload = &workloads.Items[0]
			g.Expect(workload.IsAdmitted(testJobWorkload)).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("increasing the job's parallelism to emulate scale-up operation")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Spec.Parallelism = new(int32(2))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("resource flavor utilization is correctly updated")
		gomega.Eventually(func(g gomega.Gomega) {
			cq := &kueue.ClusterQueue{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), cq)).Should(gomega.Succeed())
			g.Expect(len(cq.Status.FlavorsUsage)).Should(gomega.BeEquivalentTo(1))
			g.Expect(len(cq.Status.FlavorsUsage[0].Resources)).Should(gomega.BeEquivalentTo(1))
			g.Expect(cq.Status.FlavorsUsage[0].Resources[0].Total).Should(gomega.BeEquivalentTo(resource.MustParse("200m")))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("old workload is finished and new workload is admitted")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(2))
			for i := range workloads.Items {
				if workloads.Items[i].Name == testJobWorkload.Name {
					g.Expect(workload.IsFinished(&workloads.Items[i])).Should(gomega.BeTrue())
					continue
				}
				g.Expect(workload.IsAdmitted(&workloads.Items[i])).Should(gomega.BeTrue())
			}
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should ungate chain pods after the origin workload slice is deleted", framework.SlowSpec, func() {
		// Regression for the stranded-pod bug (kueue#14129): after a scale-up the
		// origin (root) slice can be garbage-collected while a still-gated pod
		// keeps pointing at the gone origin name (e.g. a RayService rollout
		// deletes the old RayCluster and its Workloads). The ungater must recover
		// the owning job from the pod and ungate against the surviving active
		// slice, rather than bailing on the missing origin. Demonstrated here on a
		// plain Job to show it is not Ray-specific.
		jobGVK := batchv1.SchemeGroupVersion.WithKind("Job")
		testJob := testingjob.MakeJob("deleted-origin", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "100m").
			Parallelism(1).
			Completions(2).
			Obj()

		ginkgo.By("creating and admitting the job's origin workload slice")
		behavioral.MustCreate(ctx, k8sClient, testJob)
		var originSlice *kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			originSlice = &workloads.Items[0]
			g.Expect(workload.IsAdmitted(originSlice)).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		originSliceName := originSlice.Name

		ginkgo.By("scaling up parallelism to create a second (active) slice")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Spec.Parallelism = new(int32(2))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		var activeSlice *kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(2))
			activeSlice = nil
			for i := range workloads.Items {
				if !workload.IsFinished(&workloads.Items[i]) {
					activeSlice = &workloads.Items[i]
				}
			}
			g.Expect(activeSlice).ShouldNot(gomega.BeNil())
			g.Expect(activeSlice.Name).ShouldNot(gomega.Equal(originSliceName))
			g.Expect(workload.IsAdmitted(activeSlice)).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("deleting the origin slice to emulate a rollout GC of the old workloads")
		behavioral.DeleteWorkloadSliceAndAwaitDeletion(ctx, k8sClient, types.NamespacedName{Namespace: ns.Name, Name: originSliceName})

		ginkgo.By("creating a still-gated pod that points at the now-deleted origin slice, owned by the Job")
		gatedPod := testingpod.MakePod("worker-0", ns.Name).
			Annotation(kueue.WorkloadAnnotation, originSliceName).
			Annotation(kueue.WorkloadSliceNameAnnotation, originSliceName).
			Label(pkgconstants.PodSetLabel, string(activeSlice.Spec.PodSets[0].Name)).
			OwnerReference(testJob.Name, jobGVK).
			Gate(kueue.ElasticJobSchedulingGate).
			Obj()
		gatedPod.OwnerReferences[0].UID = testJob.UID
		behavioral.MustCreate(ctx, k8sClient, gatedPod)

		ginkgo.By("the ungater removes the elastic scheduling gate despite the origin slice being gone")
		gomega.Eventually(func(g gomega.Gomega) {
			var got corev1.Pod
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gatedPod), &got)).To(gomega.Succeed())
			g.Expect(got.Spec.SchedulingGates).ShouldNot(gomega.ContainElement(
				corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should keep chain pods gated when the origin slice is deleted and no active slice survives", framework.SlowSpec, func() {
		// Negative companion to the deleted-origin recovery test: when the origin
		// slice is gone AND no admitted, non-finished slice remains, there is no
		// granted count to ungate against, so the pod must stay gated rather than
		// be let through against stale capacity.
		jobGVK := batchv1.SchemeGroupVersion.WithKind("Job")
		testJob := testingjob.MakeJob("deleted-origin-no-active", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "100m").
			Parallelism(1).
			Completions(1).
			Obj()

		ginkgo.By("creating and admitting the job's only workload slice")
		behavioral.MustCreate(ctx, k8sClient, testJob)
		var originSlice *kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			originSlice = &workloads.Items[0]
			g.Expect(workload.IsAdmitted(originSlice)).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		originSliceName := originSlice.Name

		ginkgo.By("deleting the only slice so the chain has no eligible active slice")
		behavioral.DeleteWorkloadSliceAndAwaitDeletion(ctx, k8sClient, types.NamespacedName{Namespace: ns.Name, Name: originSliceName})

		ginkgo.By("creating a gated pod that points at the deleted origin, owned by the Job")
		gatedPod := testingpod.MakePod("worker-0", ns.Name).
			Annotation(kueue.WorkloadAnnotation, originSliceName).
			Annotation(kueue.WorkloadSliceNameAnnotation, originSliceName).
			Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).
			OwnerReference(testJob.Name, jobGVK).
			Gate(kueue.ElasticJobSchedulingGate).
			Obj()
		gatedPod.OwnerReferences[0].UID = testJob.UID
		behavioral.MustCreate(ctx, k8sClient, gatedPod)

		ginkgo.By("the pod keeps its elastic scheduling gate, since no active slice grants capacity")
		gomega.Consistently(func(g gomega.Gomega) {
			var got corev1.Pod
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gatedPod), &got)).To(gomega.Succeed())
			g.Expect(got.Spec.SchedulingGates).Should(gomega.ContainElement(
				corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should not wedge the reconciler when scaling down below the accumulated succeeded count", framework.SlowSpec, func() {
		// Regression for kueue#12670: with job-completions-equal-parallelism,
		// the workload's reclaimablePods count mirrors the Job's
		// Status.Succeeded, which only ever grows. Scaling the Job below that
		// value used to leave reclaimablePods[main].count above the shrunk
		// podSet count; the workload webhook then rejected every update to the
		// workload, wedging the Job's reconciler and leaking quota.
		testJob := testingjob.MakeJob("scale-down-below-succeeded", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(workloadjob.JobCompletionsEqualParallelismAnnotation, "true").
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "100m").
			Indexed(true).
			Parallelism(8).
			Completions(8).
			Obj()

		ginkgo.By("creating a job")
		behavioral.MustCreate(ctx, k8sClient, testJob)

		ginkgo.By("admitting the job's workload")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			g.Expect(workload.IsAdmitted(&workloads.Items[0])).Should(gomega.BeTrue())
			g.Expect(workloads.Items[0].Spec.PodSets[0].Count).Should(gomega.BeEquivalentTo(int32(8)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("marking indexes 0-3 as succeeded")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Status.Succeeded = 4
			testJob.Status.CompletedIndexes = "0-3"
			g.Expect(k8sClient.Status().Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the succeeded pods are reported as reclaimable on the workload")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			g.Expect(workloads.Items[0].Status.ReclaimablePods).Should(gomega.BeComparableTo([]kueue.ReclaimablePod{
				{Name: kueue.DefaultPodSetName, Count: 4},
			}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("scaling the job down below the succeeded count")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Spec.Parallelism = new(int32(3))
			testJob.Spec.Completions = new(int32(3))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the workload converges instead of wedging: podSet shrinks to 3 and the surviving completed indexes (0-2) are reclaimable")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			wl := &workloads.Items[0]
			g.Expect(wl.Spec.PodSets[0].Count).Should(gomega.BeEquivalentTo(int32(3)))
			// Of the completed indexes 0-3, only 0-2 survive the scale-down to
			// completions=3, so 3 pods are reclaimable and none are still running
			// (kueue#13117).
			g.Expect(wl.Status.ReclaimablePods).Should(gomega.BeComparableTo([]kueue.ReclaimablePod{
				{Name: kueue.DefaultPodSetName, Count: 3},
			}))
			g.Expect(workload.IsAdmitted(wl)).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should ignore a permanently failed index removed by a scale-down", framework.SlowSpec, func() {
		// kueue#13552: status.failedIndexes still lists an index that a scale-down
		// removed. Counting it would reclaim quota the shrunk podSet already
		// released, so the ClusterQueue could admit beyond its capacity.
		testJob := testingjob.MakeJob("scale-down-failed-index", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(workloadjob.JobCompletionsEqualParallelismAnnotation, "true").
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "100m").
			Indexed(true).
			BackoffLimitPerIndex(0).
			Parallelism(5).
			Completions(5).
			Obj()

		ginkgo.By("creating and admitting the job")
		behavioral.MustCreate(ctx, k8sClient, testJob)
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			g.Expect(workload.IsAdmitted(&workloads.Items[0])).Should(gomega.BeTrue())
			g.Expect(workloads.Items[0].Spec.PodSets[0].Count).Should(gomega.BeEquivalentTo(int32(5)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("index 4 exhausts backoffLimitPerIndex -> reclaimable 1, quota for 4 pods (400m)")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Status.Failed = 1
			testJob.Status.FailedIndexes = new("4")
			g.Expect(k8sClient.Status().Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			g.Expect(workloads.Items[0].Status.ReclaimablePods).Should(gomega.BeComparableTo([]kueue.ReclaimablePod{
				{Name: kueue.DefaultPodSetName, Count: 1},
			}))
			cq := &kueue.ClusterQueue{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), cq)).Should(gomega.Succeed())
			g.Expect(cq.Status.FlavorsUsage[0].Resources[0].Total.MilliValue()).Should(gomega.BeEquivalentTo(int64(400)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("scaling down to 3; the stale failed index 4 is ignored so indexes 0-2 keep their quota (300m)")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Spec.Parallelism = new(int32(3))
			testJob.Spec.Completions = new(int32(3))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			wl := &workloads.Items[0]
			g.Expect(wl.Spec.PodSets[0].Count).Should(gomega.BeEquivalentTo(int32(3)))
			g.Expect(wl.Status.ReclaimablePods).Should(gomega.BeEmpty())
			g.Expect(workload.IsAdmitted(wl)).Should(gomega.BeTrue())
			cq := &kueue.ClusterQueue{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), cq)).Should(gomega.Succeed())
			g.Expect(cq.Status.FlavorsUsage[0].Resources[0].Total.MilliValue()).Should(gomega.BeEquivalentTo(int64(300)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should not over-reserve quota for a non-indexed Job after a scale-down", framework.SlowSpec, func() {
		// kueue#13117: for a non-indexed Job status.Succeeded stays accurate across
		// a scale-down (completed pods are never deleted), so the reclaimable count
		// must track the pods still running and not over-reserve.
		testJob := testingjob.MakeJob("scale-down-nonindexed", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "100m").
			Parallelism(20).
			Completions(20).
			Obj()

		ginkgo.By("creating and admitting the job")
		behavioral.MustCreate(ctx, k8sClient, testJob)
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			g.Expect(workload.IsAdmitted(&workloads.Items[0])).Should(gomega.BeTrue())
			g.Expect(workloads.Items[0].Spec.PodSets[0].Count).Should(gomega.BeEquivalentTo(int32(20)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("15 pods succeed -> 5 running, reclaimable 15, quota for 5 pods (500m)")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Status.Succeeded = 15
			g.Expect(k8sClient.Status().Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items[0].Status.ReclaimablePods).Should(gomega.BeComparableTo([]kueue.ReclaimablePod{
				{Name: kueue.DefaultPodSetName, Count: 15},
			}))
			cq := &kueue.ClusterQueue{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), cq)).Should(gomega.Succeed())
			g.Expect(cq.Status.FlavorsUsage[0].Resources[0].Total.MilliValue()).Should(gomega.BeEquivalentTo(int64(500)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("scaling parallelism 20 -> 10; the 5 still-running pods keep exactly their quota (500m), not the full podSet")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Spec.Parallelism = new(int32(10))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			wl := &workloads.Items[0]
			g.Expect(wl.Spec.PodSets[0].Count).Should(gomega.BeEquivalentTo(int32(10)))
			g.Expect(wl.Status.ReclaimablePods).Should(gomega.BeComparableTo([]kueue.ReclaimablePod{
				{Name: kueue.DefaultPodSetName, Count: 5},
			}))
			g.Expect(workload.IsAdmitted(wl)).Should(gomega.BeTrue())
			cq := &kueue.ClusterQueue{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), cq)).Should(gomega.Succeed())
			g.Expect(cq.Status.FlavorsUsage[0].Resources[0].Total.MilliValue()).Should(gomega.BeEquivalentTo(int64(500)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should derive reclaimable pods from completedIndexes while status.Succeeded is stale after scale-down", framework.SlowSpec, func() {
		// kueue#13117: shrinking completions makes status.Succeeded briefly
		// over-count the removed high indexes until the Job controller recounts
		// it. Deriving the reclaimable count from completedIndexes and failedIndexes,
		// capped at the current completions, gives the correct value immediately,
		// avoiding a quota leak for the surviving running pods.
		testJob := testingjob.MakeJob("scale-down-stale-succeeded", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(workloadjob.JobCompletionsEqualParallelismAnnotation, "true").
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "100m").
			Indexed(true).
			Parallelism(20).
			Completions(20).
			Obj()

		ginkgo.By("creating and admitting the job")
		behavioral.MustCreate(ctx, k8sClient, testJob)
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			g.Expect(workload.IsAdmitted(&workloads.Items[0])).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("scaling down to 10; completedIndexes is pruned to 5-9 but status.Succeeded stays stale at 15")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Spec.Parallelism = new(int32(10))
			testJob.Spec.Completions = new(int32(10))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			// The Kubernetes API keeps completedIndexes within completions, so the
			// removed indexes 10-19 are pruned to leave 5-9; status.Succeeded is
			// deliberately left stale at 15 (the pre-recount over-count).
			testJob.Status.Succeeded = 15
			testJob.Status.CompletedIndexes = "5-9"
			g.Expect(k8sClient.Status().Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("reclaimable is 5 (from completedIndexes 5-9), not derived from the stale Succeeded=15; the 5 running pods (0-4) keep quota (500m)")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			wl := &workloads.Items[0]
			g.Expect(wl.Spec.PodSets[0].Count).Should(gomega.BeEquivalentTo(int32(10)))
			g.Expect(wl.Status.ReclaimablePods).Should(gomega.BeComparableTo([]kueue.ReclaimablePod{
				{Name: kueue.DefaultPodSetName, Count: 5},
			}))
			g.Expect(workload.IsAdmitted(wl)).Should(gomega.BeTrue())
			cq := &kueue.ClusterQueue{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), cq)).Should(gomega.Succeed())
			g.Expect(cq.Status.FlavorsUsage[0].Resources[0].Total.MilliValue()).Should(gomega.BeEquivalentTo(int64(500)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should cap elastic pod ungating to the granted quota", framework.SlowSpec, func() {
		// Regression for kueue#11977: the ungater ungated every gated pod found
		// via the workload-slice index, so surplus pods minted for an over-quota
		// scale-up bypassed the ClusterQueue quota. Not Ray-specific; reproduced
		// here with a batch Job.
		const (
			grantedPodCount = 2
			totalPods       = 3
		)

		testJob := testingjob.MakeJob("ungate-cap", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(grantedPodCount).
			Completions(grantedPodCount).
			Obj()

		ginkgo.By("creating the job")
		behavioral.MustCreate(ctx, k8sClient, testJob)

		var (
			jobWorkload *kueue.Workload
			podSet      kueue.PodSetReference
		)
		ginkgo.By("admitting the job's workload at the granted pod count")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			jobWorkload = &workloads.Items[0]
			g.Expect(workload.IsAdmitted(jobWorkload)).Should(gomega.BeTrue())
			g.Expect(jobWorkload.Spec.PodSets).Should(gomega.HaveLen(1))
			g.Expect(jobWorkload.Spec.PodSets[0].Count).Should(gomega.BeEquivalentTo(int32(grantedPodCount)))
			podSet = jobWorkload.Spec.PodSets[0].Name
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By(fmt.Sprintf("minting %d gated pods (more than the granted %d)", totalPods, grantedPodCount))
		for i := range totalPods {
			pod := testingpod.MakePod(fmt.Sprintf("pod-%d", i), ns.Name).
				Annotation(kueue.WorkloadAnnotation, jobWorkload.Name).
				Annotation(kueue.WorkloadSliceNameAnnotation, jobWorkload.Name).
				Label(pkgconstants.PodSetLabel, string(podSet)).
				Gate(kueue.ElasticJobSchedulingGate).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, pod)
		}

		ginkgo.By("the ungater ungates exactly the granted count and leaves the surplus gated")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(sets.List(ungatedPodNames(g, ns.Name, kueue.ElasticJobSchedulingGate))).Should(gomega.HaveLen(grantedPodCount))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the cap is stable: the ungater never exceeds the granted quota")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(sets.List(ungatedPodNames(g, ns.Name, kueue.ElasticJobSchedulingGate))).Should(gomega.HaveLen(grantedPodCount))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should ungate a replacement after the prior Pod succeeds", framework.SlowSpec, func() {
		// Regression for kueue#13121: a terminal Pod still counted toward the
		// granted PodSet count, leaving the Job's replacement Pod gated indefinitely.
		testJob := testingjob.MakeJob("terminal-pod-replacement", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(1).
			Completions(2).
			Obj()

		ginkgo.By("creating an elastic job with sequential completions")
		behavioral.MustCreate(ctx, k8sClient, testJob)

		var (
			jobWorkload *kueue.Workload
			podSet      kueue.PodSetReference
		)
		ginkgo.By("waiting for Kueue to admit one concurrent pod")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			jobWorkload = &workloads.Items[0]
			g.Expect(workload.IsAdmitted(jobWorkload)).Should(gomega.BeTrue())
			g.Expect(jobWorkload.Spec.PodSets).Should(gomega.HaveLen(1))
			g.Expect(jobWorkload.Spec.PodSets[0].Count).Should(gomega.BeEquivalentTo(int32(1)))
			podSet = jobWorkload.Spec.PodSets[0].Name
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		firstPod := testingpod.MakePod("first-pod", ns.Name).
			Annotation(kueue.WorkloadAnnotation, jobWorkload.Name).
			Annotation(kueue.WorkloadSliceNameAnnotation, jobWorkload.Name).
			Label(pkgconstants.PodSetLabel, string(podSet)).
			Gate(kueue.ElasticJobSchedulingGate).
			Obj()
		ginkgo.By("creating the first pod with an elastic scheduling gate")
		behavioral.MustCreate(ctx, k8sClient, firstPod)
		ginkgo.By("waiting for Kueue to remove the first pod's scheduling gate")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(firstPod), firstPod)).Should(gomega.Succeed())
			g.Expect(utilpod.HasGate(firstPod, kueue.ElasticJobSchedulingGate)).Should(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("recording the first pod as Succeeded")
		integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, firstPod)

		replacementPod := testingpod.MakePod("replacement-pod", ns.Name).
			Annotation(kueue.WorkloadAnnotation, jobWorkload.Name).
			Annotation(kueue.WorkloadSliceNameAnnotation, jobWorkload.Name).
			Label(pkgconstants.PodSetLabel, string(podSet)).
			Gate(kueue.ElasticJobSchedulingGate).
			Obj()
		ginkgo.By("creating a gated replacement for the remaining completion")
		behavioral.MustCreate(ctx, k8sClient, replacementPod)
		ginkgo.By("waiting for Kueue to reuse the slot released by the succeeded pod")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacementPod), replacementPod)).Should(gomega.Succeed())
			g.Expect(utilpod.HasGate(replacementPod, kueue.ElasticJobSchedulingGate)).Should(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should keep an additional pod gated while the admitted pod is running", framework.SlowSpec, func() {
		testJob := testingjob.MakeJob("running-pod-cap", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(1).
			Completions(2).
			Obj()

		ginkgo.By("creating an elastic job with one concurrent slot")
		behavioral.MustCreate(ctx, k8sClient, testJob)

		var (
			jobWorkload *kueue.Workload
			podSet      kueue.PodSetReference
		)
		ginkgo.By("waiting for Kueue to admit one concurrent pod")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			jobWorkload = &workloads.Items[0]
			g.Expect(workload.IsAdmitted(jobWorkload)).Should(gomega.BeTrue())
			g.Expect(jobWorkload.Spec.PodSets).Should(gomega.HaveLen(1))
			g.Expect(jobWorkload.Spec.PodSets[0].Count).Should(gomega.BeEquivalentTo(int32(1)))
			podSet = jobWorkload.Spec.PodSets[0].Name
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		firstPod := testingpod.MakePod("running-pod", ns.Name).
			Annotation(kueue.WorkloadAnnotation, jobWorkload.Name).
			Annotation(kueue.WorkloadSliceNameAnnotation, jobWorkload.Name).
			Label(pkgconstants.PodSetLabel, string(podSet)).
			Gate(kueue.ElasticJobSchedulingGate).
			Obj()
		ginkgo.By("creating the pod that occupies the admitted slot")
		behavioral.MustCreate(ctx, k8sClient, firstPod)
		ginkgo.By("waiting for Kueue to remove its scheduling gate")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(firstPod), firstPod)).Should(gomega.Succeed())
			g.Expect(utilpod.HasGate(firstPod, kueue.ElasticJobSchedulingGate)).Should(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("recording the admitted pod as Running")
		integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, firstPod)

		waitingPod := testingpod.MakePod("waiting-pod", ns.Name).
			Annotation(kueue.WorkloadAnnotation, jobWorkload.Name).
			Annotation(kueue.WorkloadSliceNameAnnotation, jobWorkload.Name).
			Label(pkgconstants.PodSetLabel, string(podSet)).
			Gate(kueue.ElasticJobSchedulingGate).
			Obj()
		ginkgo.By("creating another gated pod in the same pod set")
		behavioral.MustCreate(ctx, k8sClient, waitingPod)

		ginkgo.By("keeping the additional pod gated while the admitted slot is occupied")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(firstPod), firstPod)).Should(gomega.Succeed())
			g.Expect(firstPod.Status.Phase).Should(gomega.Equal(corev1.PodRunning))
			g.Expect(sets.List(ungatedPodNames(g, ns.Name, kueue.ElasticJobSchedulingGate))).Should(gomega.ConsistOf(firstPod.Name))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should ungate a scale-up pod minted after the replacement slice was admitted", framework.SlowSpec, func() {
		// Reproduces the trigger gap behind kueue#12045: after a scale-up the
		// replacement slice is the active workload while the previous slice is
		// Finished. A pod carrying the Finished slice's name enqueues that slice,
		// which the reconcile guard skips, so nothing re-reconciles the active one.
		// Completions must cover the scaled-up size: podsCount is min(parallelism, completions).
		testJob := testingjob.MakeJob("late-ungate", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(1).
			Completions(2).
			Obj()

		ginkgo.By("creating the job with a single pod")
		behavioral.MustCreate(ctx, k8sClient, testJob)

		var (
			rootWorkloadName string
			podSet           kueue.PodSetReference
		)
		ginkgo.By("admitting the root slice at 1 pod")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			g.Expect(workload.IsAdmitted(&workloads.Items[0])).Should(gomega.BeTrue())
			g.Expect(workloads.Items[0].Spec.PodSets[0].Count).Should(gomega.BeEquivalentTo(int32(1)))
			rootWorkloadName = workloads.Items[0].Name
			podSet = workloads.Items[0].Spec.PodSets[0].Name
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		// Ungate the root's pod first so the late pod is the second of the active
		// slice's two: capping at the Finished root's stale count (1) would starve
		// it, so only enqueuing the active slice (granted 2) ungates it.
		initialPod := testingpod.MakePod("initial-pod", ns.Name).
			Annotation(kueue.WorkloadAnnotation, rootWorkloadName).
			Annotation(kueue.WorkloadSliceNameAnnotation, rootWorkloadName).
			Label(pkgconstants.PodSetLabel, string(podSet)).
			Gate(kueue.ElasticJobSchedulingGate).
			Obj()
		ginkgo.By("minting the root slice's pod and waiting for it to be ungated")
		behavioral.MustCreate(ctx, k8sClient, initialPod)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(initialPod), initialPod)).Should(gomega.Succeed())
			g.Expect(utilpod.HasGate(initialPod, kueue.ElasticJobSchedulingGate)).Should(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("increasing the job's parallelism to 2 to emulate scale-up")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Spec.Parallelism = new(int32(2))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		var activeWorkload *kueue.Workload
		ginkgo.By("the replacement slice is admitted at 2 pods and the root slice is finished")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(2))
			var foundFinishedRoot bool
			for i := range workloads.Items {
				wl := &workloads.Items[i]
				if workload.IsFinished(wl) {
					g.Expect(wl.Name).Should(gomega.Equal(rootWorkloadName))
					foundFinishedRoot = true
					continue
				}
				g.Expect(workload.IsAdmitted(wl)).Should(gomega.BeTrue())
				g.Expect(wl.Spec.PodSets[0].Count).Should(gomega.BeEquivalentTo(int32(2)))
				activeWorkload = wl
				podSet = wl.Spec.PodSets[0].Name
			}
			g.Expect(foundFinishedRoot).Should(gomega.BeTrue())
			g.Expect(activeWorkload).ShouldNot(gomega.BeNil())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		// Mint the late pod only now, after the replacement was reconciled,
		// carrying the Finished root slice's name.
		latePod := testingpod.MakePod("late-pod", ns.Name).
			Annotation(kueue.WorkloadAnnotation, rootWorkloadName).
			Annotation(kueue.WorkloadSliceNameAnnotation, rootWorkloadName).
			Label(pkgconstants.PodSetLabel, string(podSet)).
			Gate(kueue.ElasticJobSchedulingGate).
			Obj()
		ginkgo.By("minting a late gated pod annotated with the finished root slice")
		behavioral.MustCreate(ctx, k8sClient, latePod)

		ginkgo.By("the ungater ungates the late pod within the granted quota")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(latePod), latePod)).Should(gomega.Succeed())
			g.Expect(utilpod.HasGate(latePod, kueue.ElasticJobSchedulingGate)).Should(gomega.BeFalse(),
				"late scale-up pod must be ungated, but it stayed scheduling-gated")
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the cap holds: both granted pods are ungated and no surplus is")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(sets.List(ungatedPodNames(g, ns.Name, kueue.ElasticJobSchedulingGate))).Should(gomega.HaveLen(2))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should support scheduling pending workload after freeing capacity on scale-down", func() {
		var (
			testJobAWorkload *kueue.Workload
			testJobBWorkload *kueue.Workload
		)

		testJobA := testingjob.MakeJob("job-a", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(3).
			Completions(3).
			Obj()

		ginkgo.By("creating a job-a")
		behavioral.MustCreate(ctx, k8sClient, testJobA)

		ginkgo.By("admitting the job-a's workload")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJobA.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			testJobAWorkload = &workloads.Items[0]
			g.Expect(workload.IsAdmitted(testJobAWorkload)).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the job-a is unsuspended")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJobA), testJobA)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(testJobA.Spec.Suspend, false)).Should(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		testJobB := testingjob.MakeJob("job-b", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(3).
			Completions(3).
			Obj()

		ginkgo.By("creating a job-b")
		behavioral.MustCreate(ctx, k8sClient, testJobB)

		ginkgo.By("the job-b remains suspended")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJobB), testJobB)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(testJobB.Spec.Suspend, false)).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("job-b's workload remains pending with unreserved quota")
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJobA.Namespace), client.MatchingLabels{constants.JobUIDLabel: string(testJobB.UID)})).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			testJobBWorkload = &workloads.Items[0]
			g.Expect(testJobBWorkload.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(kueue.WorkloadQuotaReserved, kueue.WorkloadQuotaReservedReasonWaitingForQuota))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("scale-down job-a to make room for job-b")
		gomega.Eventually(func(g gomega.Gomega) {
			testJobA.Spec.Parallelism = new(int32(1))
			g.Expect(k8sClient.Update(ctx, testJobA)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("admitting the job-b workload")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJobBWorkload), testJobBWorkload)).Should(gomega.Succeed())
			g.Expect(workload.IsAdmitted(testJobBWorkload)).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the job-b is unsuspended")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJobB), testJobB)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(testJobB.Spec.Suspend, false)).Should(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should apply a WorkloadPriorityClass change to an admitted workload slice", func() {
		lowPriorityClass := utiltestingapi.MakeWorkloadPriorityClass("low").PriorityValue(int32(priorityValue)).Obj()
		behavioral.MustCreate(ctx, k8sClient, lowPriorityClass)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(k8sClient.Delete(ctx, lowPriorityClass)).To(gomega.Succeed())
		})

		highPriorityClass := utiltestingapi.MakeWorkloadPriorityClass("high").PriorityValue(int32(highPriorityValue)).Obj()
		behavioral.MustCreate(ctx, k8sClient, highPriorityClass)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(k8sClient.Delete(ctx, highPriorityClass)).To(gomega.Succeed())
		})

		job := testingjob.MakeJob("job-slice-priority", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1000m").
			Parallelism(1).
			WorkloadPriorityClass(lowPriorityClass.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		var sliceKey client.ObjectKey
		ginkgo.By("waiting for the slice to be admitted with the low class", func() {
			workloads := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, job.Namespace, 1)
			sliceKey = client.ObjectKeyFromObject(&workloads[0])
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &workloads[0])
			behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, lowPriorityClass.Name, lowPriorityClass.Value, sliceKey)
		})

		// The pod set counts stay the same, so the existing slice is compatible and
		// the reconciler takes the slicing path rather than the ordinary one.
		ginkgo.By("changing only the priority class label", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
				job.Labels[constants.WorkloadPriorityClassLabel] = highPriorityClass.Name
				g.Expect(k8sClient.Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("checking the admitted slice follows the label", func() {
			behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, highPriorityClass.Name, highPriorityClass.Value, sliceKey)
		})
	})

	ginkgo.It("Should leave an admitted workload slice alone when the new class does not exist", func() {
		lowPriorityClass := utiltestingapi.MakeWorkloadPriorityClass("low").PriorityValue(int32(priorityValue)).Obj()
		behavioral.MustCreate(ctx, k8sClient, lowPriorityClass)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(k8sClient.Delete(ctx, lowPriorityClass)).To(gomega.Succeed())
		})

		job := testingjob.MakeJob("job-slice-missing-class", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1000m").
			Parallelism(1).
			WorkloadPriorityClass(lowPriorityClass.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		var sliceKey client.ObjectKey
		ginkgo.By("waiting for the slice to be admitted with the low class", func() {
			workloads := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, job.Namespace, 1)
			sliceKey = client.ObjectKeyFromObject(&workloads[0])
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &workloads[0])
			behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, lowPriorityClass.Name, lowPriorityClass.Value, sliceKey)
		})

		ginkgo.By("pointing the label at a class that does not exist", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
				job.Labels[constants.WorkloadPriorityClassLabel] = "missing-wpc"
				g.Expect(k8sClient.Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		// The lookup fails, so the slice keeps the priority it was admitted with
		// rather than being left half updated. Read here rather than through the
		// helper, which waits internally: inside Consistently that would retry
		// until the value came back, and so could not see it move away at all.
		ginkgo.By("checking the slice keeps the class it was admitted with", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, sliceKey, wl)).To(gomega.Succeed())
				g.Expect(wl.Spec.PriorityClassRef).ToNot(gomega.BeNil())
				g.Expect(wl.Spec.PriorityClassRef.Name).To(gomega.Equal(lowPriorityClass.Name))
				g.Expect(wl.Spec.Priority).To(gomega.Equal(&lowPriorityClass.Value))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		// On its own the assertion above would also hold if the controller had
		// simply not reconciled yet. Creating the class makes the slice move,
		// which shows the reconcile was live and had been refusing the label.
		ginkgo.By("checking the slice moves once the class exists", func() {
			missingClass := utiltestingapi.MakeWorkloadPriorityClass("missing-wpc").PriorityValue(int32(highPriorityValue)).Obj()
			behavioral.MustCreate(ctx, k8sClient, missingClass)
			ginkgo.DeferCleanup(func() {
				gomega.Expect(k8sClient.Delete(ctx, missingClass)).To(gomega.Succeed())
			})
			behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, missingClass.Name, missingClass.Value, sliceKey)
		})
	})

	ginkgo.It("Should not fail reconciliation when a class is added to an admitted slice that has none", func() {
		highPriorityClass := utiltestingapi.MakeWorkloadPriorityClass("probe-high").PriorityValue(int32(highPriorityValue)).Obj()
		behavioral.MustCreate(ctx, k8sClient, highPriorityClass)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(k8sClient.Delete(ctx, highPriorityClass)).To(gomega.Succeed())
		})

		// Deliberately no WorkloadPriorityClass, so the slice is created with a nil
		// priorityClassRef.
		job := testingjob.MakeJob("job-probe-noclass", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1000m").
			Parallelism(1).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		var sliceKey client.ObjectKey
		ginkgo.By("waiting for the slice to be admitted with no class", func() {
			workloads := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, job.Namespace, 1)
			sliceKey = client.ObjectKeyFromObject(&workloads[0])
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &workloads[0])
			wl := &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, sliceKey, wl)).To(gomega.Succeed())
			gomega.Expect(wl.Spec.PriorityClassRef).To(gomega.BeNil())
		})

		ginkgo.By("waiting for the job to be running", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
				g.Expect(job.Spec.Suspend).Should(gomega.Equal(new(false)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		// A priority class cannot be added to a job that is not suspended, so the
		// label arrives in the same update that suspends it.
		ginkgo.By("suspending the job and adding the label in one update", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
				if job.Labels == nil {
					job.Labels = map[string]string{}
				}
				job.Labels[constants.WorkloadPriorityClassLabel] = highPriorityClass.Name
				job.Spec.Suspend = new(true)
				g.Expect(k8sClient.Update(ctx, job)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		// The API server refuses to add a priorityClassRef once quota is reserved.
		// Resuming the job is what shows the reconcile got past the slice priority
		// sync: were the update attempted, it would fail before the job is started.
		ginkgo.By("checking the controller resumes the job", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
				g.Expect(job.Spec.Suspend).Should(gomega.Equal(new(false)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("checking the admitted slice kept no priority class", func() {
			wl := &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, sliceKey, wl)).To(gomega.Succeed())
			gomega.Expect(wl.Spec.PriorityClassRef).To(gomega.BeNil())
		})
	})

	ginkgo.It("Should mark old pending workload-slice evicted by scheduler as finished", func() {
		ginkgo.By("create low priority class")
		lowPriorityClass := utiltestingapi.MakeWorkloadPriorityClass("low").PriorityValue(int32(priorityValue)).Obj()
		behavioral.MustCreate(ctx, k8sClient, lowPriorityClass)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(k8sClient.Delete(ctx, lowPriorityClass)).To(gomega.Succeed())
		})

		ginkgo.By("create high priority class")
		highPriorityClass := utiltestingapi.MakeWorkloadPriorityClass("high").PriorityValue(int32(highPriorityValue)).Obj()
		behavioral.MustCreate(ctx, k8sClient, highPriorityClass)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(k8sClient.Delete(ctx, highPriorityClass)).To(gomega.Succeed())
		})

		lowPriorityJob := testingjob.MakeJob("job-low", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1000m").
			Parallelism(3).
			Completions(int32(cpuNominalQuota + 1)).
			WorkloadPriorityClass(lowPriorityClass.Name).
			Obj()

		ginkgo.By("creating a low-priority job")
		behavioral.MustCreate(ctx, k8sClient, lowPriorityJob)

		ginkgo.By("the low-priority job is unsuspended")
		behavioral.ExpectJobUnsuspendedWithNodeSelectors(ctx, k8sClient, client.ObjectKeyFromObject(lowPriorityJob), nil)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lowPriorityJob), lowPriorityJob)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(lowPriorityJob.Spec.Suspend, false)).Should(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		var lowPriorityWorkloadSlice *kueue.Workload
		ginkgo.By("the low-priority workload is admitted")
		workloads := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, lowPriorityJob.Namespace, 1)
		lowPriorityWorkloadSlice = &workloads[0]
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, lowPriorityWorkloadSlice)
		behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, lowPriorityClass.Name, 1)
		behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, highPriorityClass.Name, 0)
		behavioral.ExpectAdmissionWaitTimeMetric(clusterQueue, lowPriorityClass.Name, 1)
		behavioral.ExpectAdmissionWaitTimeMetric(clusterQueue, highPriorityClass.Name, 0)
		behavioral.ExpectQuotaReservedWorkloadsTotalMetric(clusterQueue, lowPriorityClass.Name, 1)
		behavioral.ExpectQuotaReservedWorkloadsTotalMetric(clusterQueue, highPriorityClass.Name, 0)
		behavioral.ExpectQuotaReservedWaitTimeMetric(clusterQueue, lowPriorityClass.Name, 1)
		behavioral.ExpectQuotaReservedWaitTimeMetric(clusterQueue, highPriorityClass.Name, 0)

		ginkgo.By("scale-up low-priority job beyond the queue's nominal capacity")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lowPriorityJob), lowPriorityJob)).Should(gomega.Succeed())
			lowPriorityJob.Spec.Parallelism = new(int32(cpuNominalQuota + 1))
			g.Expect(k8sClient.Update(ctx, lowPriorityJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("low priority new workload slice is pending")
		lowPriorityNewWorkloadSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, lowPriorityWorkloadSlice)
		gomega.Expect(lowPriorityNewWorkloadSlice).Should(gomega.Not(gomega.BeNil()))
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, lowPriorityNewWorkloadSlice)

		highPriorityJob := testingjob.MakeJob("high", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1000m").
			Parallelism(3).
			Completions(3).
			WorkloadPriorityClass(highPriorityClass.Name).
			Obj()

		ginkgo.By("creating a high priority job")
		behavioral.MustCreate(ctx, k8sClient, highPriorityJob)

		ginkgo.By("the high priority job is unsuspended")
		behavioral.ExpectJobUnsuspendedWithNodeSelectors(ctx, k8sClient, client.ObjectKeyFromObject(highPriorityJob), nil)

		behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, lowPriorityClass.Name, 1)
		behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, highPriorityClass.Name, 1)
		behavioral.ExpectAdmissionWaitTimeMetric(clusterQueue, lowPriorityClass.Name, 1)
		behavioral.ExpectAdmissionWaitTimeMetric(clusterQueue, highPriorityClass.Name, 1)
		behavioral.ExpectQuotaReservedWorkloadsTotalMetric(clusterQueue, lowPriorityClass.Name, 1)
		behavioral.ExpectQuotaReservedWorkloadsTotalMetric(clusterQueue, highPriorityClass.Name, 1)
		behavioral.ExpectQuotaReservedWaitTimeMetric(clusterQueue, lowPriorityClass.Name, 1)
		behavioral.ExpectQuotaReservedWaitTimeMetric(clusterQueue, highPriorityClass.Name, 1)

		ginkgo.By("the low priority old workload slice is finished")
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(lowPriorityWorkloadSlice))

		behavioral.ExpectEvictedWorkloadsTotalMetric(clusterQueue.Name, kueue.WorkloadEvictedByPreemption, "", lowPriorityClass.Name, 1)
		behavioral.ExpectEvictedWorkloadsTotalMetric(clusterQueue.Name, kueue.WorkloadEvictedByPreemption, "", highPriorityClass.Name, 0)

		behavioral.ExpectEvictedWorkloadsOnceTotalMetric(clusterQueue.Name, kueue.WorkloadEvictedByPreemption, "", lowPriorityClass.Name, 1)
		behavioral.ExpectEvictedWorkloadsOnceTotalMetric(clusterQueue.Name, kueue.WorkloadEvictedByPreemption, "", highPriorityClass.Name, 0)

		// Eviction clears admission before the obsolete slice is finished.
		behavioral.ExpectFinishedWorkloadsTotalMetric(clusterQueue, lowPriorityClass.Name, 0)
		behavioral.ExpectLQFinishedWorkloadsTotalMetric(localQueue, lowPriorityClass.Name, 0)
		behavioral.ExpectFinishedWorkloadsTotalMetric(clusterQueue, highPriorityClass.Name, 0)
		behavioral.ExpectLQFinishedWorkloadsTotalMetric(localQueue, highPriorityClass.Name, 0)
	})

	ginkgo.It("Should not charge a workload slice and the slice it replaces together", func() {
		elasticJob := testingjob.MakeJob("job-slice-charge", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(2).
			Completions(10).
			Obj()

		ginkgo.By("watching the ClusterQueue status")
		stopWatch := watchClusterQueueQuota(clusterQueue.Name, resource.MustParse(strconv.Itoa(cpuNominalQuota)))
		defer func() { _ = stopWatch() }()

		behavioral.MustCreate(ctx, k8sClient, elasticJob)
		ginkgo.By("admitting the job at 2 Pods")
		expectUnfinishedSliceCounts(ns.Name, true, 2)

		ginkgo.By("scaling up to 4 and 5 Pods; each replacement fits only once the slice it replaces is released")
		setJobParallelism(elasticJob, 4)
		expectUnfinishedSliceCounts(ns.Name, true, 4)
		setJobParallelism(elasticJob, 5)
		expectUnfinishedSliceCounts(ns.Name, true, 5)

		ginkgo.By("scaling to 8 Pods, so the replacement waits for quota, and then to 1 Pod, so it shrinks")
		setJobParallelism(elasticJob, 8)
		expectUnfinishedSliceCounts(ns.Name, false, 8)
		setJobParallelism(elasticJob, 1)
		expectUnfinishedSliceCounts(ns.Name, true, 1)

		ginkgo.By("the ClusterQueue never reported a slice and its replacement charged together")
		gomega.Eventually(func(g gomega.Gomega) {
			cq := &kueue.ClusterQueue{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), cq)).Should(gomega.Succeed())
			g.Expect(cq.Status.ReservingWorkloads).Should(gomega.Equal(int32(1)))
			g.Expect(cq.Status.FlavorsReservation[0].Resources[0].Total.Equal(resource.MustParse("1"))).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(stopWatch()).Should(gomega.BeEmpty())
	})

	ginkgo.It("Should not finish old workload-slice before new slice is admitted", func() {
		elasticJob := testingjob.MakeJob("job-slice-ordering", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "100m").
			Parallelism(1).
			Completions(3).
			Obj()

		ginkgo.By("creating an elastic job")
		behavioral.MustCreate(ctx, k8sClient, elasticJob)

		ginkgo.By("the original workload slice is admitted")
		workloads := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, elasticJob.Namespace, 1)
		oldWorkloadSlice := &workloads[0]
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, oldWorkloadSlice)
		behavioral.ExpectJobUnsuspendedWithNodeSelectors(ctx, k8sClient, client.ObjectKeyFromObject(elasticJob), nil)

		ginkgo.By("setting up a watch on workloads before scaling")
		watchClient, ok := k8sClient.(client.WithWatch)
		gomega.Expect(ok).Should(gomega.BeTrue(), "k8sClient must implement client.WithWatch")
		watcher, err := watchClient.Watch(ctx, &kueue.WorkloadList{}, &client.ListOptions{
			Namespace: elasticJob.Namespace,
		})
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
		defer watcher.Stop()

		ginkgo.By("scaling the job up within quota")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(elasticJob), elasticJob)).Should(gomega.Succeed())
			elasticJob.Spec.Parallelism = new(int32(2))
			g.Expect(k8sClient.Update(ctx, elasticJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("verifying the old slice is not finished when the new slice becomes admitted")
		behavioral.ExpectWorkloadSliceAdmittedBeforeOldFinished(watcher, oldWorkloadSlice.Name, behavioral.Timeout)

		ginkgo.By("old workload is finished")
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(oldWorkloadSlice))
	})

	ginkgo.It("Should overwrite a stale workload-slice annotation when a new slice chain starts", func() {
		// Regression test for kueue#12993: after the active workload slice is
		// deleted manually, the job's pod template retains the slice-name
		// annotation of the old chain. The replacement workload starts a new
		// chain with a different slice name; starting the job used to fail
		// permanently (FailedToStart) on the annotation conflict.
		testJob := testingjob.MakeJob("stale-slice-annotation", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "100m").
			Parallelism(1).
			Completions(3).
			Obj()

		ginkgo.By("creating an elastic job")
		behavioral.MustCreate(ctx, k8sClient, testJob)

		ginkgo.By("admitting the original workload slice")
		workloads := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)
		originalSlice := workloads[0].DeepCopy()
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, originalSlice)

		ginkgo.By("the unsuspended job's pod template carries the original slice name")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(testJob.Spec.Suspend, true)).Should(gomega.BeFalse())
			g.Expect(testJob.Spec.Template.Annotations).Should(gomega.HaveKeyWithValue(kueue.WorkloadSliceNameAnnotation, originalSlice.Name))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("scaling the job up to create a replacement slice")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Spec.Parallelism = new(int32(2))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		replacementSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, originalSlice)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, replacementSlice)
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(originalSlice))

		ginkgo.By("the replacement slice's pod template contains the original slice annotation")
		gomega.Expect(replacementSlice.Spec.PodSets[0].Template.Annotations).
			Should(gomega.HaveKeyWithValue(kueue.WorkloadSliceNameAnnotation, originalSlice.Name))

		ginkgo.By("deleting the replacement workload manually")
		gomega.Expect(k8sClient.Delete(ctx, replacementSlice)).Should(gomega.Succeed())

		ginkgo.By("a workload for a new slice chain is created with a different slice name")
		var newChainSlice *kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			wlList := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, wlList, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			active := behavioral.FindNonFinishedWorkloads(wlList.Items)
			g.Expect(active).Should(gomega.HaveLen(1))
			newChainSlice = &active[0]
			g.Expect(newChainSlice.Name).ShouldNot(gomega.BeElementOf(originalSlice.Name, replacementSlice.Name))
			g.Expect(newChainSlice.Annotations).Should(gomega.HaveKeyWithValue(kueue.WorkloadSliceNameAnnotation, newChainSlice.Name))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the new slice's pod template still contains the stale annotation of the old chain")
		gomega.Expect(newChainSlice.Spec.PodSets[0].Template.Annotations).
			Should(gomega.HaveKeyWithValue(kueue.WorkloadSliceNameAnnotation, originalSlice.Name))

		ginkgo.By("the job restarts with the stale annotation overwritten by the new slice name")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(testJob.Spec.Suspend, true)).Should(gomega.BeFalse())
			g.Expect(testJob.Spec.Template.Annotations).Should(gomega.HaveKeyWithValue(kueue.WorkloadSliceNameAnnotation, newChainSlice.Name))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the new slice stays admitted and is not marked finished")
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, newChainSlice)
		gomega.Consistently(func(g gomega.Gomega) {
			wl := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(newChainSlice), wl)).Should(gomega.Succeed())
			g.Expect(workload.IsFinished(wl)).Should(gomega.BeFalse())
		}, behavioral.ConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should resume with the same slice chain after eviction by a stopped ClusterQueue", func() {
		// Companion to the stale-annotation test above, using an eviction (here
		// via ClusterQueue stopPolicy=HoldAndDrain) instead of a deletion. The
		// workload slice survives, so the slice chain identity is preserved,
		// but after a scale-up the pod template still carries the workload
		// annotation of the first slice. Re-admitting the replacement slice
		// used to fail permanently (FailedToStart) on that annotation conflict.
		testJob := testingjob.MakeJob("evicted-slice", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "100m").
			Parallelism(1).
			Completions(3).
			Obj()

		ginkgo.By("creating an elastic job")
		behavioral.MustCreate(ctx, k8sClient, testJob)

		ginkgo.By("admitting the original workload slice")
		workloads := behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)
		originalSlice := workloads[0].DeepCopy()
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, originalSlice)

		ginkgo.By("scaling the job up to create a replacement slice")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Spec.Parallelism = new(int32(2))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		replacementSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, originalSlice)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, replacementSlice)
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(originalSlice))

		ginkgo.By("the unsuspended job's pod template carries the original slice name")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(testJob.Spec.Suspend, true)).Should(gomega.BeFalse())
			g.Expect(testJob.Spec.Template.Annotations).Should(gomega.HaveKeyWithValue(kueue.WorkloadSliceNameAnnotation, originalSlice.Name))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("draining the ClusterQueue to evict the workload without deleting it")
		behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, clusterQueue, kueue.HoldAndDrain)

		ginkgo.By("the workload slice is evicted and the job is suspended")
		gomega.Eventually(func(g gomega.Gomega) {
			wl := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacementSlice), wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadEvicted, kueue.WorkloadEvictedByClusterQueueStopped))
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(testJob.Spec.Suspend, false)).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("resuming the ClusterQueue")
		behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, clusterQueue, kueue.None)

		ginkgo.By("the same workload slice is re-admitted and the job restarts with the same slice name")
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, replacementSlice)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(testJob.Spec.Suspend, true)).Should(gomega.BeFalse())
			g.Expect(testJob.Spec.Template.Annotations).Should(gomega.HaveKeyWithValue(kueue.WorkloadSliceNameAnnotation, originalSlice.Name))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("no new slice chain is started and the slice is not finished")
		gomega.Consistently(func(g gomega.Gomega) {
			wlList := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, wlList, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			// Only the finished original slice and the re-admitted replacement exist.
			g.Expect(wlList.Items).Should(gomega.HaveLen(2))
			wl := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacementSlice), wl)).Should(gomega.Succeed())
			g.Expect(workload.IsFinished(wl)).Should(gomega.BeFalse())
		}, behavioral.ConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should handle rapid scale cycles without quota leaks", framework.SlowSpec, func() {
		testJob := testingjob.MakeJob("stress-job", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "100m").
			Parallelism(1).
			Completions(100).
			Obj()

		ginkgo.By("creating the job and waiting for admission")
		behavioral.MustCreate(ctx, k8sClient, testJob)

		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			g.Expect(workloads.Items).ShouldNot(gomega.BeEmpty())
			g.Expect(workload.IsAdmitted(&workloads.Items[0])).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(testJob.Spec.Suspend, false)).Should(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("rapidly cycling parallelism through scale-up and scale-down")
		for i := range 10 {
			// Cycle parallelism 1→2→3→4→1→... to alternate scale-up and scale-down.
			targetParallelism := int32(1 + (i % 4))
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
				testJob.Spec.Parallelism = new(targetParallelism)
				g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		ginkgo.By("verifying convergence to exactly one active workload")
		gomega.Eventually(func(g gomega.Gomega) {
			wlList := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, wlList, client.InNamespace(testJob.Namespace))).Should(gomega.Succeed())
			var activeWorkloads []string
			for i := range wlList.Items {
				if workload.HasQuotaReservation(&wlList.Items[i]) && !workload.IsFinished(&wlList.Items[i]) {
					activeWorkloads = append(activeWorkloads, wlList.Items[i].Name)
				}
			}
			g.Expect(activeWorkloads).Should(gomega.HaveLen(1))
		}, behavioral.VeryLongTimeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("verifying cluster queue usage does not exceed quota")
		gomega.Eventually(func(g gomega.Gomega) {
			cq := &kueue.ClusterQueue{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), cq)).Should(gomega.Succeed())
			g.Expect(len(cq.Status.FlavorsUsage)).Should(gomega.BeEquivalentTo(1))
			g.Expect(len(cq.Status.FlavorsUsage[0].Resources)).Should(gomega.BeEquivalentTo(1))
			g.Expect(cq.Status.FlavorsUsage[0].Resources[0].Total.MilliValue()).Should(
				gomega.BeNumerically("<=", int64(cpuNominalQuota)*1000))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should propagate the wait-for-pods-ready annotation from elastic job to workload on update",
		ginkgo.Label("feature:workloadlevelwaitforpodsready"),
		func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadLevelWaitForPodsReady, true)
			ginkgo.By("creating an elastic job with the wait-for-pods-ready annotation")
			testJob := testingjob.MakeJob("elastic-wfpr", ns.Name).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":100}`).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Request(corev1.ResourceCPU, "1").
				Parallelism(1).
				Completions(3).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, testJob)

			ginkgo.By("checking the Workload is created with the annotation copied from the job")
			createdWorkload := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				wlList := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, wlList, client.InNamespace(ns.Name))).Should(gomega.Succeed())
				g.Expect(wlList.Items).Should(gomega.HaveLen(1))
				createdWorkload = &wlList.Items[0]
				g.Expect(createdWorkload.Spec.WaitForPodsReady.TimeoutSeconds).Should(gomega.HaveValue(gomega.Equal(int64(100))))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			createdUID := createdWorkload.UID

			ginkgo.By("updating the annotation on the elastic job to a smaller timeout")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
				testJob.Annotations[constants.WaitForPodsReadyAnnotation] = `{"timeoutSeconds":50}`
				g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("checking the existing Workload's spec updated in place")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdWorkload), createdWorkload)).Should(gomega.Succeed())
				g.Expect(createdWorkload.Spec.WaitForPodsReady.TimeoutSeconds).Should(gomega.HaveValue(gomega.Equal(int64(50))))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying the Workload was updated in place, not recreated", func() {
				gomega.Expect(createdWorkload.UID).Should(gomega.Equal(createdUID))
			})

			behavioral.ExpectEventAppeared(ctx, k8sClient, eventsv1.Event{
				Reason: jobframework.ReasonUpdatedWorkload,
				Type:   corev1.EventTypeNormal,
				Note:   "Updated workload spec WaitForPodsReady to timeoutSeconds=50",
			})
		})
})

var _ = ginkgo.Describe("Job reconciliation", func() {
	const (
		cqName = "cluster-queue"
		rfName = "default"
		lqName = "user-queue"
	)

	var (
		rf          *kueue.ResourceFlavor
		lq          *kueue.LocalQueue
		cq          *kueue.ClusterQueue
		managedNs   *corev1.Namespace
		unmanagedNs *corev1.Namespace
	)

	ginkgo.BeforeEach(func() {
		var managedByQueueRequirement, err = labels.NewRequirement("managed-by-kueue", selection.In, []string{"true"})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		fwk.StartManagerForSpec(ctx, cfg,
			managerSetup(
				jobframework.WithManagedJobsNamespaceSelector(labels.NewSelector().Add(*managedByQueueRequirement)),
			),
		)

		managedNs = utiltesting.MakeNamespaceWrapper("").
			GenerateName("managed-ns-").
			Label("managed-by-kueue", "true").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, managedNs)

		unmanagedNs = utiltesting.MakeNamespaceWrapper("").
			GenerateName("unmanaged-ns-").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, unmanagedNs)

		rf = utiltestingapi.MakeResourceFlavor(rfName).Obj()
		behavioral.MustCreate(ctx, k8sClient, rf)

		cq = utiltestingapi.MakeClusterQueue(cqName).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rfName).Resource(corev1.ResourceCPU, "5").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)

		lq = utiltestingapi.MakeLocalQueue(lqName, managedNs.Name).ClusterQueue(cqName).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, managedNs)).To(gomega.Succeed())
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, unmanagedNs)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeletedWithTimeout(ctx, k8sClient, rf, true, behavioral.MediumTimeout)
		behavioral.ExpectObjectToBeDeletedWithTimeout(ctx, k8sClient, lq, true, behavioral.MediumTimeout)
		behavioral.ExpectObjectToBeDeletedWithTimeout(ctx, k8sClient, cq, true, behavioral.MediumTimeout)
	})

	ginkgo.It("should not reconcile a job in an unmanaged namespace", func() {
		job := testingjob.MakeJob("unmanaged-job", unmanagedNs.Name).
			Queue(kueue.LocalQueueName(lq.Name)).
			Suspend(true).
			Obj()

		gomega.Expect(k8sClient.Create(ctx, job)).To(gomega.Succeed())

		gomega.Consistently(func(g gomega.Gomega) {
			wls := &kueue.WorkloadList{}
			gomega.Expect(k8sClient.List(ctx, wls, client.InNamespace(unmanagedNs.Name))).To(gomega.Succeed())
			gomega.Expect(wls.Items).To(gomega.BeEmpty(), "Expected no workload in unmanaged namespace")
		}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("should reconcile a job in managed namespace and create a workload", func() {
		job := testingjob.MakeJob("managed-job", managedNs.Name).
			Queue(kueue.LocalQueueName(lq.Name)).
			Suspend(true).
			Obj()

		gomega.Expect(k8sClient.Create(ctx, job)).To(gomega.Succeed())

		ginkgo.By("check that only one workload is created", func() {
			createdWorkloads := &kueue.WorkloadList{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.List(ctx, createdWorkloads, client.InNamespace(managedNs.Name))).To(gomega.Succeed())
				g.Expect(createdWorkloads.Items).To(gomega.HaveLen(1))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("Job controller with annotationKeysToCopy", ginkgo.Label("job:batch", "area:jobs"), func() {
	var (
		ns *corev1.Namespace
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.CustomMetricLabels, false)
		// The reserved key and the metric source must not reach the set.
		configuration := &configapi.Configuration{
			Integrations: &configapi.Integrations{
				AnnotationKeysToCopy: []string{"toCopyAnnotation", "kueue.x-k8s.io/reserved-annotation"},
			},
			Metrics: configapi.ControllerMetrics{
				CustomLabels: []configapi.ControllerMetricsCustomLabel{
					{
						Name:                "metric_only",
						SourceAnnotationKey: "metricOnlyAnnotation",
						SourceKind:          new(configapi.SourceKindWorkload),
						TrackedValues:       []string{"metricOnlyValue"},
					},
				},
			},
		}
		labelKeysToCopy, annotationsToCopy := jobframework.KeysToCopy(ginkgo.GinkgoLogr, configuration)
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			jobframework.WithLabelKeysToCopy(labelKeysToCopy),
			jobframework.WithAnnotationsToCopy(annotationsToCopy),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "annotation-keys-to-copy-")
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.It("should copy the listed annotations only when the workload is created", func() {
		ginkgo.By("creating a job with listed and unlisted annotations")
		job := testingjob.MakeJob("test-job-annotations", ns.Name).
			Queue("foo").
			SetAnnotation("toCopyAnnotation", "toCopyValue").
			SetAnnotation("doNotCopyAnnotation", "doNotCopyValue").
			SetAnnotation("metricOnlyAnnotation", "metricOnlyValue").
			SetAnnotation("kueue.x-k8s.io/reserved-annotation", "reservedValue").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		ginkgo.By("verifying the workload carries only the listed annotation")
		wl := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Expect(wl.Annotations).Should(gomega.HaveKeyWithValue("toCopyAnnotation", "toCopyValue"))
		gomega.Expect(wl.Annotations).ShouldNot(gomega.HaveKey("doNotCopyAnnotation"))
		gomega.Expect(wl.Annotations).ShouldNot(gomega.HaveKey("metricOnlyAnnotation"))
		gomega.Expect(wl.Annotations).ShouldNot(gomega.HaveKey("kueue.x-k8s.io/reserved-annotation"))

		ginkgo.By("changing the annotation on the job")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
			job.Annotations["toCopyAnnotation"] = "changedValue"
			g.Expect(k8sClient.Update(ctx, job)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("verifying the workload keeps the value copied at creation")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Annotations).Should(gomega.HaveKeyWithValue("toCopyAnnotation", "toCopyValue"))
		}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
	})
})

var _ = ginkgo.Describe("Job controller with CustomMetricLabels", ginkgo.Label("job:batch", "area:jobs"), func() {
	var (
		ns *corev1.Namespace
	)

	ginkgo.BeforeEach(func() {
		configuration := &configapi.Configuration{
			Metrics: configapi.ControllerMetrics{
				CustomLabels: []configapi.ControllerMetricsCustomLabel{
					{
						Name:           "custom_label_key",
						SourceLabelKey: "job-label",
						SourceKind:     new(configapi.SourceKindWorkload),
						TrackedValues:  []string{"label-value"},
					},
					{
						Name:                "custom_annotation_key",
						SourceAnnotationKey: "job-annotation",
						SourceKind:          new(configapi.SourceKindWorkload),
						TrackedValues:       []string{"annotation-value"},
					},
					{
						Name:           "team",
						SourceLabelKey: "team",
						SourceKind:     new(configapi.SourceKindLocalQueue),
					},
				},
			},
		}

		labelKeysToCopy, annotationsToCopy := metrics.WorkloadCustomLabelSources(configuration.Metrics.CustomLabels)
		// The spec names every non-inheritable key.
		labelKeysToCopy.Insert(kueue.MultiKueueOriginLabel, constants.ConcurrentAdmissionParentLabelKey,
			constants.JobUIDLabel)
		annotationsToCopy.Insert(constants.ComponentWorkloadIndexAnnotation, constants.JobOwnerGVKAnnotation,
			constants.JobOwnerNameAnnotation,
			constants.WorkloadAllowedResourceFlavorAnnotation, kueue.WorkloadSliceNameAnnotation,
			workloadslicing.WorkloadSliceReplacementFor, podconstants.IsGroupWorkloadAnnotationKey)
		ginkgo.DeferCleanup(func() { metrics.InitMetricVectors(nil) })
		fwk.StartManagerForSpec(ctx, cfg, managerAndControllersSetup(false, false, configuration,
			jobframework.WithLabelKeysToCopy(labelKeysToCopy),
			jobframework.WithAnnotationsToCopy(annotationsToCopy),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-metric-labels-")
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.It("should create workloads with copied labels and annotations based on CustomMetricLabels configuration", func() {
		ginkgo.By("creating a job with configured labels and annotations")
		job := testingjob.MakeJob("test-job-custom-labels", ns.Name).
			Queue("foo").
			Label("job-label", "label-value").
			Label("dont-copy-label", "ignored").
			SetAnnotation("job-annotation", "annotation-value").
			SetAnnotation("dont-copy-annotation", "ignored").
			Obj()
		gomega.Expect(k8sClient.Create(ctx, job)).To(gomega.Succeed())

		ginkgo.By("verifying the workload is created with the copied label and annotation")
		wl := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Expect(wl.Labels).Should(gomega.HaveKeyWithValue("job-label", "label-value"))
		gomega.Expect(wl.Labels).ShouldNot(gomega.HaveKey("dont-copy-label"))
		gomega.Expect(wl.Annotations).Should(gomega.HaveKeyWithValue("job-annotation", "annotation-value"))
		gomega.Expect(wl.Annotations).ShouldNot(gomega.HaveKey("dont-copy-annotation"))
	})

	ginkgo.It("should not copy Kueue's internal labels and annotations", func() {
		nonInheritableLabels := map[string]string{
			kueue.MultiKueueOriginLabel:                 "multikueue",
			constants.ConcurrentAdmissionParentLabelKey: "true",
		}
		nonInheritableAnnotations := map[string]string{
			constants.ComponentWorkloadIndexAnnotation:        "0",
			constants.JobOwnerGVKAnnotation:                   "batch/v1, Kind=Job",
			constants.JobOwnerNameAnnotation:                  "someone-elses-job",
			constants.WorkloadAllowedResourceFlavorAnnotation: "expensive",
			kueue.WorkloadSliceNameAnnotation:                 "someone-elses-workload",
			workloadslicing.WorkloadSliceReplacementFor:       "ns/someone-elses-workload",
			podconstants.IsGroupWorkloadAnnotationKey:         "true",
		}
		job := testingjob.MakeJob("test-job-internal-metadata", ns.Name).Queue("foo").
			Label("job-label", "label-value").
			Label(constants.JobUIDLabel, "someone-elses-uid").
			SetAnnotation("job-annotation", "annotation-value").
			Obj()
		maps.Copy(job.Labels, nonInheritableLabels)
		maps.Copy(job.Annotations, nonInheritableAnnotations)
		behavioral.MustCreate(ctx, k8sClient, job)

		wl := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Expect(wl.Labels).Should(gomega.HaveKeyWithValue("job-label", "label-value"))
		gomega.Expect(wl.Annotations).Should(gomega.HaveKeyWithValue("job-annotation", "annotation-value"))
		for key := range nonInheritableLabels {
			gomega.Expect(wl.Labels).ShouldNot(gomega.HaveKey(key))
		}
		for key := range nonInheritableAnnotations {
			gomega.Expect(wl.Annotations).ShouldNot(gomega.HaveKey(key))
		}
		// The reconciler sets the job UID label itself.
		gomega.Expect(wl.Labels).Should(gomega.HaveKeyWithValue(constants.JobUIDLabel, string(job.UID)))
	})

	ginkgo.When("the LocalQueue exists", func() {
		var (
			cq *kueue.ClusterQueue
			lq *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			cq = utiltestingapi.MakeClusterQueue("creation-latency-cq").Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)
			lq = utiltestingapi.MakeLocalQueue("creation-latency-lq", ns.Name).
				ClusterQueue(cq.Name).
				Label("team", "red").
				Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		})

		ginkgo.It("should record the LocalQueue workload creation latency until the LocalQueue is deleted", func() {
			job := testingjob.MakeJob("test-job-creation-latency", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			ginkgo.By("checking the latency is recorded with the LocalQueue custom label", func() {
				behavioral.ExpectLQWorkloadCreationLatencyMetric(lq, "Job", 1, "red")
			})

			ginkgo.By("deleting the LocalQueue", func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			})

			ginkgo.By("checking the latency series is removed", func() {
				behavioral.ExpectNoLQWorkloadCreationLatencyMetric(lq)
			})
		})

		ginkgo.It("should not record the LocalQueue workload creation latency while the LocalQueue is stopped", func() {
			heldLQ := utiltestingapi.MakeLocalQueue("creation-latency-held-lq", ns.Name).
				ClusterQueue(cq.Name).
				StopPolicy(kueue.Hold).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, heldLQ)
			job := testingjob.MakeJob("test-job-held-lq", ns.Name).Queue(kueue.LocalQueueName(heldLQ.Name)).Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			ginkgo.By("waiting for the Workload to be created", func() {
				wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, &kueue.Workload{})).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking no latency series is recorded", func() {
				behavioral.ExpectNoLQWorkloadCreationLatencyMetric(heldLQ)
			})
		})
	})
})

var _ = ginkgo.Describe("Job controller with waitForPodsReady unscheduledTimeout", func() {
	const (
		shortUnscheduledTimeout  = behavioral.ShortTimeout
		mediumUnscheduledTimeout = 3 * behavioral.ShortTimeout
		longUnscheduledTimeout   = time.Minute
	)

	var (
		backoffBaseSeconds int32
		timeout            time.Duration
		unscheduledTimeout *metav1.Duration
		ns                 *corev1.Namespace
		fl                 *kueue.ResourceFlavor
		cq                 *kueue.ClusterQueue
		lq                 *kueue.LocalQueue
		jobKey             types.NamespacedName
		wlKey              types.NamespacedName
		admission          *kueue.Admission
	)

	ginkgo.JustBeforeEach(func() {
		waitForPodsReady := &configapi.WaitForPodsReady{
			BlockAdmission: new(true),
			Timeout:        metav1.Duration{Duration: timeout},
			RequeuingStrategy: &configapi.RequeuingStrategy{
				Timestamp:          new(configapi.EvictionTimestamp),
				BackoffBaseSeconds: new(backoffBaseSeconds),
			},
			RecoveryTimeout:    &metav1.Duration{},
			UnscheduledTimeout: unscheduledTimeout,
		}
		fwk.StartManagerForSpec(ctx, cfg, managerAndControllersSetup(
			false,
			false,
			&configapi.Configuration{WaitForPodsReady: waitForPodsReady},
			jobframework.WithWaitForPodsReady(waitForPodsReady),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "unscheduled-")

		fl = utiltestingapi.MakeResourceFlavor("fl").Obj()
		behavioral.MustCreate(ctx, k8sClient, fl)

		cq = utiltestingapi.MakeClusterQueue("cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(fl.Name).
				Resource(corev1.ResourceCPU, "10").
				Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)

		lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).
			ClusterQueue(cq.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)

		ginkgo.By("creating the job")
		job := testingjob.MakeJob("job", ns.Name).
			Queue(kueue.LocalQueueName(lq.Name)).
			Request(corev1.ResourceCPU, "2").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		jobKey = client.ObjectKeyFromObject(job)
		wlKey = types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: job.Namespace}
		admission = utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "2").
				Obj()).
			Obj()
	})

	ginkgo.JustAfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, fl, true)
	})

	ginkgo.When("waitForPodsReady is configured with a long unscheduledTimeout", func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WaitForPodsReadyUnscheduledTimeout, true)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TopologyAwareScheduling, false)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.SchedulerLibraryIntegration, false)
			backoffBaseSeconds = 10
			timeout = 5 * time.Minute
			unscheduledTimeout = &metav1.Duration{Duration: longUnscheduledTimeout}
		})

		ginkgo.It("should not extend an expired admission deadline when the first pod is observed late", func() {
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)
			fakeClock := testingclock.NewFakeClock(time.Now().Truncate(time.Second))
			admittedAt := metav1.NewTime(fakeClock.Now().Add(-longUnscheduledTimeout))
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)).To(gomega.BeNil())
				apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted).LastTransitionTime = admittedAt
				g.Expect(k8sClient.Status().Update(ctx, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("creating the first pod after the scheduling deadline, before the overall readiness deadline")
			podCreatedAt := time.Now().Truncate(time.Second)
			pod := testingpod.MakePod("late-pod", ns.Name).
				Annotation(kueue.WorkloadAnnotation, wlKey.Name).
				Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).Obj()
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// envtest has no kubelet to complete graceful deletion after binding.
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			behavioral.MustCreate(ctx, k8sClient, pod)
			var evicted metav1.Condition
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(cond).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(wl.Status.SchedulingStats).To(gomega.HaveValue(gomega.HaveField("Evictions", gomega.ContainElement(
					kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadEvictedByPodsReadyTimeout,
						UnderlyingCause: kueue.WorkloadWaitForScheduling,
						Count:           1,
					},
				))))
				evicted = *cond
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, kueue.WorkloadEvictedByPodsReadyTimeout, kueue.WorkloadWaitForScheduling, "", 1)
			gomega.Expect(evicted.LastTransitionTime.Time).To(gomega.BeTemporally(">=", admittedAt.Add(longUnscheduledTimeout)))
			gomega.Expect(evicted.LastTransitionTime.Time).To(gomega.BeTemporally("<", podCreatedAt.Add(longUnscheduledTimeout)))
		})

		ginkgo.DescribeTable("scheduling requires both node binding and PodScheduled=True", func(nodeNameFirst bool) {
			pod := testingpod.MakePod("job-pod", ns.Name).
				Annotation(kueue.WorkloadAnnotation, wlKey.Name).
				Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).Obj()
			if nodeNameFirst {
				pod.Spec.NodeName = "node"
			}
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// envtest has no kubelet to complete graceful deletion after binding.
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			behavioral.MustCreate(ctx, k8sClient, pod)
			if !nodeNameFirst {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
					pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
					g.Expect(k8sClient.Status().Update(ctx, pod)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)

			ginkgo.By("checking the workload annotations are injected into the pod template of the job")
			gomega.Eventually(func(g gomega.Gomega) {
				job := &batchv1.Job{}
				g.Expect(k8sClient.Get(ctx, jobKey, job)).To(gomega.Succeed())
				g.Expect(job.Spec.Template.Annotations).To(gomega.HaveKeyWithValue(kueue.WorkloadAnnotation, wlKey.Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("waiting for scheduling while only one signal is present")
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				admitted := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted)
				g.Expect(admitted).To(gomega.HaveValue(gomega.HaveField("Status", metav1.ConditionTrue)))
				observed := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
				g.Expect(observed).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadPodsScheduled,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForScheduling,
					Message: "At least one required pod is not scheduled",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(observed.LastTransitionTime.Time).To(gomega.BeTemporally(">", admitted.LastTransitionTime.Time))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse,
				Reason: kueue.WorkloadWaitForScheduling, Message: workload.PodsNotReadyMessage,
			})

			ginkgo.By("completing scheduling when the second signal is observed")
			if pod.Spec.NodeName == "" {
				integration.BindPodWithNode(ctx, k8sClient, "node", pod)
			}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
				g.Expect(k8sClient.Status().Update(ctx, pod)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				admitted := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted)
				g.Expect(admitted).To(gomega.HaveValue(gomega.HaveField("Status", metav1.ConditionTrue)))
				observed := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
				g.Expect(observed).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadPodsScheduled,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadAllRequiredPodsScheduled,
					Message: "All required pods were scheduled or succeeded",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(observed.LastTransitionTime.Time).To(gomega.BeTemporally(">", admitted.LastTransitionTime.Time))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse,
				Reason: kueue.WorkloadWaitForStart, Message: workload.PodsNotReadyMessage,
			})
		},
			ginkgo.Entry("node name is set first", true),
			ginkgo.Entry("PodScheduled=True is set first", false),
		)

		ginkgo.DescribeTable("the tracker resets scheduled history on non-admission", func(gateEnabled bool, schedulingTimeout *metav1.Duration, wantReset bool) {
			pod := testingpod.MakePod("job-pod", ns.Name).
				Annotation(kueue.WorkloadAnnotation, wlKey.Name).
				Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).
				NodeName("node").Obj()
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// envtest has no kubelet to complete graceful deletion after binding.
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			behavioral.MustCreate(ctx, k8sClient, pod)
			if pod.Spec.NodeName == "" {
				integration.BindPodWithNode(ctx, k8sClient, "node", pod)
			}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
				g.Expect(k8sClient.Status().Update(ctx, pod)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)
			var observation metav1.Condition
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				admitted := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted)
				g.Expect(admitted).To(gomega.HaveValue(gomega.HaveField("Status", metav1.ConditionTrue)))
				observed := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
				g.Expect(observed).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadPodsScheduled,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadAllRequiredPodsScheduled,
					Message: "All required pods were scheduled or succeeded",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(observed.LastTransitionTime.Time).To(gomega.BeTemporally(">", admitted.LastTransitionTime.Time))
				observation = *observed
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				job := &batchv1.Job{}
				g.Expect(k8sClient.Get(ctx, jobKey, job)).To(gomega.Succeed())
				job.Status.Active = 1
				job.Status.Ready = new(int32(1))
				job.Status.Failed = 0
				g.Expect(k8sClient.Status().Update(ctx, job)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type: kueue.WorkloadPodsReady, Status: metav1.ConditionTrue,
				Reason: kueue.WorkloadStarted, Message: "All pods reached readiness and the workload is running",
			})
			ginkgo.By("deleting the pod before quota release, leaving no further Pod events for the reset")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
			fwk.StopManager(ctx)
			features.SetFeatureGatesDuringTest(ginkgo.GinkgoTB(), map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: gateEnabled,
			})
			wl := &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			fakeClock := testingclock.NewFakeClock(time.Now())
			gomega.Expect(workloadpatching.PatchAdmissionStatus(ctx, k8sClient, wl, fakeClock, func(wl *kueue.Workload) (bool, error) {
				return workload.UnsetQuotaReservationWithCondition(wl, kueue.WorkloadOnHold, "Job on hold", fakeClock.Now()), nil
			})).To(gomega.Succeed())
			gomega.Expect(apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)).To(gomega.HaveValue(gomega.Equal(observation)))

			waitForPodsReady := &configapi.WaitForPodsReady{Timeout: metav1.Duration{Duration: timeout}, UnscheduledTimeout: schedulingTimeout}
			fwk.StartManager(ctx, cfg, managerAndControllersSetup(false, false,
				&configapi.Configuration{WaitForPodsReady: waitForPodsReady},
				jobframework.WithWaitForPodsReady(waitForPodsReady),
			))
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse,
				Reason: kueue.WorkloadWaitForStart, Message: workload.PodsNotReadyMessage,
			})
			if !wantReset {
				wl := &kueue.Workload{}
				gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				got := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
				gomega.Expect(got).To(gomega.HaveValue(gomega.BeComparableTo(observation, behavioral.IgnoreConditionTimestamps)))
				gomega.Expect(got.LastTransitionTime.Time).To(gomega.BeTemporally("==", observation.LastTransitionTime.Time))
				return
			}
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type: kueue.WorkloadPodsScheduled, Status: metav1.ConditionFalse,
				Reason: kueue.WorkloadWaitForStart, Message: workload.PodsNotReadyMessage,
			})

			ginkgo.By("preserving the scheduling reset across a readiness-only update")
			wl = &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			reset := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled).DeepCopy()
			gomega.Expect(workload.SetConditionAndUpdate(ctx, k8sClient, wl, kueue.WorkloadPodsReady,
				metav1.ConditionFalse, kueue.WorkloadWaitForStart, workload.PodsNotReadyMessage,
				pkgconstants.JobControllerName, fakeClock)).To(gomega.Succeed())
			wl = &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			got := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
			gomega.Expect(got).To(gomega.HaveValue(gomega.BeComparableTo(*reset, behavioral.IgnoreConditionTimestamps)))
			gomega.Expect(got.LastTransitionTime.Time).To(gomega.BeTemporally("==", reset.LastTransitionTime.Time))

			ginkgo.By("re-admitting and preserving the fresh observation across readiness updates")
			// envtest has no Job controller to clear active/ready counts after suspension.
			gomega.Eventually(func(g gomega.Gomega) {
				job := &batchv1.Job{}
				g.Expect(k8sClient.Get(ctx, jobKey, job)).To(gomega.Succeed())
				job.Status.Active = 0
				job.Status.Ready = new(int32(0))
				job.Status.Failed = 0
				g.Expect(k8sClient.Status().Update(ctx, job)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			replacementPod := testingpod.MakePod("replacement-pod", ns.Name).
				Annotation(kueue.WorkloadAnnotation, wlKey.Name).
				Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).
				NodeName("node").Obj()
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// envtest has no kubelet to complete graceful deletion after binding.
			replacementPod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			behavioral.MustCreate(ctx, k8sClient, replacementPod)
			if replacementPod.Spec.NodeName == "" {
				integration.BindPodWithNode(ctx, k8sClient, "node", replacementPod)
			}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacementPod), replacementPod)).To(gomega.Succeed())
				replacementPod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
				g.Expect(k8sClient.Status().Update(ctx, replacementPod)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)
			var refreshed metav1.Condition
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				admitted := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted)
				g.Expect(admitted).To(gomega.HaveValue(gomega.HaveField("Status", metav1.ConditionTrue)))
				observed := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
				g.Expect(observed).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadPodsScheduled,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadAllRequiredPodsScheduled,
					Message: "All required pods were scheduled or succeeded",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(observed.LastTransitionTime.Time).To(gomega.BeTemporally(">", admitted.LastTransitionTime.Time))
				refreshed = *observed
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				job := &batchv1.Job{}
				g.Expect(k8sClient.Get(ctx, jobKey, job)).To(gomega.Succeed())
				job.Status.Active = 1
				job.Status.Ready = new(int32(1))
				job.Status.Failed = 0
				g.Expect(k8sClient.Status().Update(ctx, job)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type: kueue.WorkloadPodsReady, Status: metav1.ConditionTrue,
				Reason: kueue.WorkloadStarted, Message: "All pods reached readiness and the workload is running",
			})
			wl = &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			got = apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
			gomega.Expect(got).To(gomega.HaveValue(gomega.BeComparableTo(refreshed, behavioral.IgnoreConditionTimestamps)))
			gomega.Expect(got.LastTransitionTime.Time).To(gomega.BeTemporally("==", refreshed.LastTransitionTime.Time))
		},
			ginkgo.Entry("without pods", true, &metav1.Duration{Duration: longUnscheduledTimeout}, true),
			ginkgo.Entry("gate disabled", false, nil, false),
			ginkgo.Entry("timeout omitted", true, nil, false),
			ginkgo.Entry("timeout zero", true, &metav1.Duration{}, false),
		)
	})

	ginkgo.When("waitForPodsReady is configured with a short unscheduledTimeout and no requeuing backoff", func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WaitForPodsReadyUnscheduledTimeout, true)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TopologyAwareScheduling, false)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.SchedulerLibraryIntegration, false)
			backoffBaseSeconds = 0
			timeout = 5 * time.Minute
			unscheduledTimeout = &metav1.Duration{Duration: shortUnscheduledTimeout}
		})

		ginkgo.It("should evict the workload when a required pod is not scheduled within the unscheduledTimeout, and again after a re-admission", func() {
			ginkgo.By("creating an unscheduled pod linked to the workload")
			pod := testingpod.MakePod("job-pod", ns.Name).
				Annotation(kueue.WorkloadAnnotation, wlKey.Name).
				Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).
				Obj()
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// envtest has no kubelet to complete graceful deletion after binding.
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			behavioral.MustCreate(ctx, k8sClient, pod)

			ginkgo.By("admitting the workload")
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)

			ginkgo.By("checking the workload is evicted with the WaitForScheduling cause and the unscheduled observation")
			var observation metav1.Condition
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(cond).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(wl.Status.SchedulingStats).To(gomega.HaveValue(gomega.HaveField("Evictions", gomega.ContainElement(
					kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadEvictedByPodsReadyTimeout,
						UnderlyingCause: kueue.WorkloadWaitForScheduling,
						Count:           1,
					},
				))))
				observed := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
				g.Expect(observed).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadPodsScheduled,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForScheduling,
					Message: "At least one required pod is not scheduled",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				observation = *observed
			}, behavioral.Timeout+shortUnscheduledTimeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, kueue.WorkloadEvictedByPodsReadyTimeout, kueue.WorkloadWaitForScheduling, "", 1)
			behavioral.ExpectEventAppeared(ctx, k8sClient, eventsv1.Event{
				Reason: "EvictedDueToPodsReadyTimeoutDueToWaitForScheduling",
				Type:   corev1.EventTypeNormal,
				Note:   fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
			})

			ginkgo.By("checking quota is released and Job reconcile resets PodsReady")
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeFalse())
				g.Expect(wl.Status.Conditions).To(gomega.ContainElement(
					gomega.BeComparableTo(
						metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, Message: workload.PodsNotReadyMessage},
						behavioral.IgnoreConditionTimestampsAndObservedGeneration,
					),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("checking the unscheduled observation is retained after quota release and readiness reset")
			wl := &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			got := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
			gomega.Expect(got).To(gomega.HaveValue(gomega.BeComparableTo(observation, behavioral.IgnoreConditionTimestamps)))
			gomega.Expect(got.LastTransitionTime.Time).To(gomega.BeTemporally("==", observation.LastTransitionTime.Time))

			ginkgo.By("admitting the workload again while the pod is still unscheduled")
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)

			ginkgo.By("checking the workload is evicted again with the WaitForScheduling cause and a new unscheduled observation")
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(cond).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(wl.Status.SchedulingStats).To(gomega.HaveValue(gomega.HaveField("Evictions", gomega.ContainElement(
					kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadEvictedByPodsReadyTimeout,
						UnderlyingCause: kueue.WorkloadWaitForScheduling,
						Count:           2,
					},
				))))
				observed := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
				g.Expect(observed).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadPodsScheduled,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForScheduling,
					Message: "At least one required pod is not scheduled",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(observed.LastTransitionTime.Time).To(gomega.BeTemporally(">", observation.LastTransitionTime.Time))
			}, behavioral.Timeout+shortUnscheduledTimeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, kueue.WorkloadEvictedByPodsReadyTimeout, kueue.WorkloadWaitForScheduling, "", 2)
		})

		ginkgo.It("should not apply the unscheduledTimeout once all the required pods were scheduled, even after a pod disappears", func() {
			ginkgo.By("creating a scheduled pod linked to the workload")
			pod := testingpod.MakePod("job-pod", ns.Name).
				Annotation(kueue.WorkloadAnnotation, wlKey.Name).
				Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).
				Obj()
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// envtest has no kubelet to complete graceful deletion after binding.
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			behavioral.MustCreate(ctx, k8sClient, pod)
			if pod.Spec.NodeName == "" {
				integration.BindPodWithNode(ctx, k8sClient, "node", pod)
			}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
				g.Expect(k8sClient.Status().Update(ctx, pod)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("admitting the workload")
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)

			ginkgo.By("checking the tracker reports all the pods scheduled while the workload waits for the pods to be ready")
			var observation metav1.Condition
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				admitted := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted)
				g.Expect(admitted).To(gomega.HaveValue(gomega.HaveField("Status", metav1.ConditionTrue)))
				observed := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
				g.Expect(observed).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadPodsScheduled,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadAllRequiredPodsScheduled,
					Message: "All required pods were scheduled or succeeded",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(observed.LastTransitionTime.Time).To(gomega.BeTemporally(">", admitted.LastTransitionTime.Time))
				observation = *observed
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, Message: workload.PodsNotReadyMessage},
			)

			ginkgo.By("checking the workload is not evicted after the unscheduledTimeout")
			gomega.Consistently(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.IsEvicted(wl)).To(gomega.BeFalse())
				g.Expect(workload.IsAdmitted(wl)).To(gomega.BeTrue())
			}, shortUnscheduledTimeout+behavioral.ShortTimeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("deleting the scheduled pod")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)

			ginkgo.By("checking the observation of the admission is kept")
			gomega.Consistently(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				got := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
				g.Expect(got).To(gomega.HaveValue(gomega.BeComparableTo(observation, behavioral.IgnoreConditionTimestamps)))
				g.Expect(got.LastTransitionTime.Time).To(gomega.BeTemporally("==", observation.LastTransitionTime.Time))
			}, pkgconstants.UpdatesBatchPeriod+behavioral.ShortTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should keep the PodsScheduled observation while the workload waits for recovery", func() {
			ginkgo.By("creating a scheduled pod linked to the workload")
			pod := testingpod.MakePod("job-pod", ns.Name).
				Annotation(kueue.WorkloadAnnotation, wlKey.Name).
				Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).
				Obj()
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// envtest has no kubelet to complete graceful deletion after binding.
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			behavioral.MustCreate(ctx, k8sClient, pod)
			if pod.Spec.NodeName == "" {
				integration.BindPodWithNode(ctx, k8sClient, "node", pod)
			}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
				g.Expect(k8sClient.Status().Update(ctx, pod)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("admitting the workload")
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)
			var observation metav1.Condition
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				admitted := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted)
				g.Expect(admitted).To(gomega.HaveValue(gomega.HaveField("Status", metav1.ConditionTrue)))
				observed := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
				g.Expect(observed).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadPodsScheduled,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadAllRequiredPodsScheduled,
					Message: "All required pods were scheduled or succeeded",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(observed.LastTransitionTime.Time).To(gomega.BeTemporally(">", admitted.LastTransitionTime.Time))
				observation = *observed
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("setting all job's pods to be ready")
			gomega.Eventually(func(g gomega.Gomega) {
				job := &batchv1.Job{}
				g.Expect(k8sClient.Get(ctx, jobKey, job)).To(gomega.Succeed())
				job.Status.Active = 1
				job.Status.Ready = new(int32(1))
				job.Status.Failed = 0
				g.Expect(k8sClient.Status().Update(ctx, job)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionTrue, Reason: kueue.WorkloadStarted, Message: "All pods reached readiness and the workload is running"},
			)

			ginkgo.By("failing the pod and deleting it")
			gomega.Eventually(func(g gomega.Gomega) {
				job := &batchv1.Job{}
				g.Expect(k8sClient.Get(ctx, jobKey, job)).To(gomega.Succeed())
				job.Status.Active = 0
				job.Status.Ready = new(int32(0))
				job.Status.Failed = 1
				g.Expect(k8sClient.Status().Update(ctx, job)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)

			ginkgo.By("checking the workload waits for recovery with the observation of the admission kept")
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForRecovery, Message: "At least one pod has failed, waiting for recovery"},
			)
			wl := &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			got := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
			gomega.Expect(got).To(gomega.HaveValue(gomega.BeComparableTo(observation, behavioral.IgnoreConditionTimestamps)))
			gomega.Expect(got.LastTransitionTime.Time).To(gomega.BeTemporally("==", observation.LastTransitionTime.Time))

			ginkgo.By("checking the workload is not evicted")
			gomega.Consistently(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.IsEvicted(wl)).To(gomega.BeFalse())
				g.Expect(workload.IsAdmitted(wl)).To(gomega.BeTrue())
			}, shortUnscheduledTimeout+behavioral.ShortTimeout, behavioral.Interval).Should(gomega.Succeed())
			wl = &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			got = apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
			gomega.Expect(got).To(gomega.HaveValue(gomega.BeComparableTo(observation, behavioral.IgnoreConditionTimestamps)))
			gomega.Expect(got.LastTransitionTime.Time).To(gomega.BeTemporally("==", observation.LastTransitionTime.Time))
		})

		ginkgo.It("should apply only the timeout when no pod is linked to the workload", func() {
			ginkgo.By("admitting the workload")
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, Message: workload.PodsNotReadyMessage},
			)

			ginkgo.By("checking the workload keeps waiting without a PodsScheduled condition")
			gomega.Consistently(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.IsEvicted(wl)).To(gomega.BeFalse())
				g.Expect(workload.IsAdmitted(wl)).To(gomega.BeTrue())
			}, shortUnscheduledTimeout+behavioral.ShortTimeout, behavioral.Interval).Should(gomega.Succeed())
			wl := &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			gomega.Expect(wl.Status.Conditions).NotTo(gomega.ContainElement(gomega.HaveField("Type", kueue.WorkloadPodsScheduled)))
		})
	})

	ginkgo.When("waitForPodsReady is configured without unscheduledTimeout", func() {
		const podsReadyTimeout = 10 * time.Second

		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WaitForPodsReadyUnscheduledTimeout, true)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TopologyAwareScheduling, false)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.SchedulerLibraryIntegration, false)
			backoffBaseSeconds = 10
			timeout = podsReadyTimeout
			unscheduledTimeout = nil
		})

		ginkgo.It("should use only the ordinary readiness timeout without tracking", func() {
			ginkgo.By("creating an unscheduled pod linked to the workload and admitting the workload")
			pod := testingpod.MakePod("job-pod", ns.Name).
				Annotation(kueue.WorkloadAnnotation, wlKey.Name).
				Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).
				Obj()
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// envtest has no kubelet to complete graceful deletion after binding.
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			behavioral.MustCreate(ctx, k8sClient, pod)
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)

			ginkgo.By("checking no scheduling observation or linking annotation is introduced")
			wl := &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			admittedAt := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted).LastTransitionTime.Time
			gomega.Expect(apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)).To(gomega.BeNil())
			job := &batchv1.Job{}
			gomega.Expect(k8sClient.Get(ctx, jobKey, job)).To(gomega.Succeed())
			gomega.Expect(job.Spec.Template.Annotations).To(gomega.HaveKeyWithValue(kueue.WorkloadAnnotation, wlKey.Name))
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, Message: workload.PodsNotReadyMessage},
			)

			ginkgo.By("checking the workload is evicted at the timeout")
			var evicted metav1.Condition
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(cond).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(wl.Status.SchedulingStats).To(gomega.HaveValue(gomega.HaveField("Evictions", gomega.ContainElement(
					kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadEvictedByPodsReadyTimeout,
						UnderlyingCause: kueue.WorkloadWaitForStart,
						Count:           1,
					},
				))))
				evicted = *cond
			}, behavioral.Timeout+podsReadyTimeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, kueue.WorkloadEvictedByPodsReadyTimeout, kueue.WorkloadWaitForStart, "", 1)
			gomega.Expect(evicted.LastTransitionTime.Time).To(gomega.BeTemporally(">=", admittedAt.Add(podsReadyTimeout)))
			wl = &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			gomega.Expect(apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)).To(gomega.BeNil())
		})
	})

	ginkgo.When("waitForPodsReady is configured with unscheduledTimeout set to zero", func() {
		const podsReadyTimeout = 10 * time.Second

		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WaitForPodsReadyUnscheduledTimeout, true)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TopologyAwareScheduling, false)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.SchedulerLibraryIntegration, false)
			backoffBaseSeconds = 10
			timeout = podsReadyTimeout
			unscheduledTimeout = &metav1.Duration{}
		})

		ginkgo.It("should use only the ordinary readiness timeout without tracking", func() {
			ginkgo.By("creating an unscheduled pod linked to the workload and admitting the workload")
			pod := testingpod.MakePod("job-pod", ns.Name).
				Annotation(kueue.WorkloadAnnotation, wlKey.Name).
				Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).
				Obj()
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// envtest has no kubelet to complete graceful deletion after binding.
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			behavioral.MustCreate(ctx, k8sClient, pod)
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)

			ginkgo.By("checking no scheduling observation or linking annotation is introduced")
			wl := &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			admittedAt := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted).LastTransitionTime.Time
			gomega.Expect(apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)).To(gomega.BeNil())
			job := &batchv1.Job{}
			gomega.Expect(k8sClient.Get(ctx, jobKey, job)).To(gomega.Succeed())
			gomega.Expect(job.Spec.Template.Annotations).To(gomega.HaveKeyWithValue(kueue.WorkloadAnnotation, wlKey.Name))
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, Message: workload.PodsNotReadyMessage},
			)

			ginkgo.By("checking the workload is evicted at the timeout")
			var evicted metav1.Condition
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(cond).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(wl.Status.SchedulingStats).To(gomega.HaveValue(gomega.HaveField("Evictions", gomega.ContainElement(
					kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadEvictedByPodsReadyTimeout,
						UnderlyingCause: kueue.WorkloadWaitForStart,
						Count:           1,
					},
				))))
				evicted = *cond
			}, behavioral.Timeout+podsReadyTimeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, kueue.WorkloadEvictedByPodsReadyTimeout, kueue.WorkloadWaitForStart, "", 1)
			gomega.Expect(evicted.LastTransitionTime.Time).To(gomega.BeTemporally(">=", admittedAt.Add(podsReadyTimeout)))
			wl = &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			gomega.Expect(apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)).To(gomega.BeNil())
		})
	})

	ginkgo.When("scheduling tracking is disabled after an observation", func() {
		const podsReadyTimeout = 25 * time.Second

		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WaitForPodsReadyUnscheduledTimeout, true)
			backoffBaseSeconds = 10
			timeout = podsReadyTimeout
			unscheduledTimeout = &metav1.Duration{Duration: 15 * time.Second}
		})

		ginkgo.DescribeTable("should ignore the leftover condition and use the normal deadline and cause after restart", func(gateEnabled bool, schedulingTimeout *metav1.Duration) {
			pod := testingpod.MakePod("job-pod", ns.Name).
				Annotation(kueue.WorkloadAnnotation, wlKey.Name).
				Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).
				Obj()
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// envtest has no kubelet to complete graceful deletion after binding.
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			behavioral.MustCreate(ctx, k8sClient, pod)
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)
			var observation metav1.Condition
			var admittedAt time.Time
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				admitted := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted)
				g.Expect(admitted).To(gomega.HaveValue(gomega.HaveField("Status", metav1.ConditionTrue)))
				observed := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
				g.Expect(observed).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadPodsScheduled,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForScheduling,
					Message: "At least one required pod is not scheduled",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(observed.LastTransitionTime.Time).To(gomega.BeTemporally(">", admitted.LastTransitionTime.Time))
				observation = *observed
				admittedAt = admitted.LastTransitionTime.Time
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, Message: workload.PodsNotReadyMessage},
			)

			ginkgo.By("restarting with scheduling tracking disabled")
			fwk.StopManager(ctx)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WaitForPodsReadyUnscheduledTimeout, gateEnabled)
			waitForPodsReady := &configapi.WaitForPodsReady{
				BlockAdmission:     new(true),
				Timeout:            metav1.Duration{Duration: podsReadyTimeout},
				UnscheduledTimeout: schedulingTimeout,
				RecoveryTimeout:    &metav1.Duration{},
				RequeuingStrategy: &configapi.RequeuingStrategy{
					Timestamp:          new(configapi.EvictionTimestamp),
					BackoffBaseSeconds: new(int32(10)),
				},
			}
			fwk.StartManager(ctx, cfg, managerAndControllersSetup(false, false,
				&configapi.Configuration{WaitForPodsReady: waitForPodsReady},
				jobframework.WithWaitForPodsReady(waitForPodsReady),
			))
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, Message: workload.PodsNotReadyMessage},
			)
			wl := &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			got := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
			gomega.Expect(got).To(gomega.HaveValue(gomega.BeComparableTo(observation, behavioral.IgnoreConditionTimestamps)))
			gomega.Expect(got.LastTransitionTime.Time).To(gomega.BeTemporally("==", observation.LastTransitionTime.Time))
			var evicted metav1.Condition
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(cond).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(wl.Status.SchedulingStats).To(gomega.HaveValue(gomega.HaveField("Evictions", gomega.ContainElement(
					kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadEvictedByPodsReadyTimeout,
						UnderlyingCause: kueue.WorkloadWaitForStart,
						Count:           1,
					},
				))))
				evicted = *cond
			}, behavioral.Timeout+podsReadyTimeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, kueue.WorkloadEvictedByPodsReadyTimeout, kueue.WorkloadWaitForStart, "", 1)
			gomega.Expect(evicted.LastTransitionTime.Time).To(gomega.BeTemporally(">=", admittedAt.Add(podsReadyTimeout)))
			wl = &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			got = apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
			gomega.Expect(got).To(gomega.HaveValue(gomega.BeComparableTo(observation, behavioral.IgnoreConditionTimestamps)))
			gomega.Expect(got.LastTransitionTime.Time).To(gomega.BeTemporally("==", observation.LastTransitionTime.Time))
		},
			ginkgo.Entry("feature gate disabled", false, nil),
			ginkgo.Entry("timeout omitted", true, nil),
			ginkgo.Entry("timeout set to zero", true, &metav1.Duration{}),
		)
	})

	ginkgo.When("the scheduling feature gate is disabled", func() {
		const podsReadyTimeout = 10 * time.Second

		ginkgo.BeforeEach(func() {
			features.SetFeatureGatesDuringTest(ginkgo.GinkgoTB(), map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: false,
				features.TopologyAwareScheduling:            false,
				features.SchedulerLibraryIntegration:        false,
			})
			backoffBaseSeconds = 10
			timeout = podsReadyTimeout
			unscheduledTimeout = nil
		})

		ginkgo.It("should retain the original annotations, conditions, deadline and eviction cause", func() {
			pod := testingpod.MakePod("job-pod", ns.Name).
				Annotation(kueue.WorkloadAnnotation, wlKey.Name).
				Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).
				Obj()
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// envtest has no kubelet to complete graceful deletion after binding.
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			behavioral.MustCreate(ctx, k8sClient, pod)
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)
			job := &batchv1.Job{}
			gomega.Expect(k8sClient.Get(ctx, jobKey, job)).To(gomega.Succeed())
			gomega.Expect(job.Spec.Template.Annotations).To(gomega.HaveKeyWithValue(kueue.WorkloadAnnotation, wlKey.Name))
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, Message: workload.PodsNotReadyMessage},
			)
			wl := &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			admittedAt := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted).LastTransitionTime.Time
			gomega.Consistently(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(wl.Status.Conditions).NotTo(gomega.ContainElement(gomega.HaveField("Type", kueue.WorkloadPodsScheduled)))
			}, behavioral.ShortTimeout, behavioral.Interval).Should(gomega.Succeed())
			var evicted metav1.Condition
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(cond).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(wl.Status.SchedulingStats).To(gomega.HaveValue(gomega.HaveField("Evictions", gomega.ContainElement(
					kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadEvictedByPodsReadyTimeout,
						UnderlyingCause: kueue.WorkloadWaitForStart,
						Count:           1,
					},
				))))
				evicted = *cond
			}, behavioral.Timeout+podsReadyTimeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, kueue.WorkloadEvictedByPodsReadyTimeout, kueue.WorkloadWaitForStart, "", 1)
			gomega.Expect(evicted.LastTransitionTime.Time).To(gomega.BeTemporally(">=", admittedAt.Add(podsReadyTimeout)))
			behavioral.ExpectEventAppeared(ctx, k8sClient, eventsv1.Event{
				Reason: "EvictedDueToPodsReadyTimeout",
				Type:   corev1.EventTypeNormal,
				Note:   fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
			})
		})
	})

	ginkgo.When("unscheduledTimeout is equal to the timeout", func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WaitForPodsReadyUnscheduledTimeout, true)
			backoffBaseSeconds = 10
			timeout = mediumUnscheduledTimeout
			unscheduledTimeout = &metav1.Duration{Duration: mediumUnscheduledTimeout}
		})

		ginkgo.It("should evict the workload at the timeout and not before", func() {
			ginkgo.By("creating an unscheduled pod linked to the workload and admitting the workload")
			pod := testingpod.MakePod("job-pod", ns.Name).
				Annotation(kueue.WorkloadAnnotation, wlKey.Name).
				Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).
				Obj()
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// envtest has no kubelet to complete graceful deletion after binding.
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			behavioral.MustCreate(ctx, k8sClient, pod)
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)

			ginkgo.By("checking the tracker reports the unscheduled pod and the job framework propagates it")
			var admittedAt time.Time
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				admitted := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted)
				g.Expect(admitted).To(gomega.HaveValue(gomega.HaveField("Status", metav1.ConditionTrue)))
				observed := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
				g.Expect(observed).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadPodsScheduled,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForScheduling,
					Message: "At least one required pod is not scheduled",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(observed.LastTransitionTime.Time).To(gomega.BeTemporally(">", admitted.LastTransitionTime.Time))
				admittedAt = admitted.LastTransitionTime.Time
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, Message: workload.PodsNotReadyMessage},
			)

			ginkgo.By("checking the workload is evicted at the timeout since the admission")
			var evicted metav1.Condition
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(cond).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(wl.Status.SchedulingStats).To(gomega.HaveValue(gomega.HaveField("Evictions", gomega.ContainElement(
					kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadEvictedByPodsReadyTimeout,
						UnderlyingCause: kueue.WorkloadWaitForScheduling,
						Count:           1,
					},
				))))
				evicted = *cond
			}, behavioral.Timeout+mediumUnscheduledTimeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, kueue.WorkloadEvictedByPodsReadyTimeout, kueue.WorkloadWaitForScheduling, "", 1)
			gomega.Expect(evicted.LastTransitionTime.Time).To(gomega.BeTemporally(">=", admittedAt.Add(mediumUnscheduledTimeout)))
		})
	})

	ginkgo.When("waitForPodsReady is configured with a medium unscheduledTimeout and no requeuing backoff", func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WaitForPodsReadyUnscheduledTimeout, true)
			backoffBaseSeconds = 0
			timeout = 5 * time.Minute
			unscheduledTimeout = &metav1.Duration{Duration: mediumUnscheduledTimeout}
		})

		ginkgo.It("should time the re-admitted workload from its new admission", func() {
			ginkgo.By("creating an unscheduled pod linked to the workload and admitting the workload")
			pod := testingpod.MakePod("job-pod", ns.Name).
				Annotation(kueue.WorkloadAnnotation, wlKey.Name).
				Label(pkgconstants.PodSetLabel, string(kueue.DefaultPodSetName)).
				Obj()
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// envtest has no kubelet to complete graceful deletion after binding.
			pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
			behavioral.MustCreate(ctx, k8sClient, pod)
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)
			var first metav1.Condition
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				admitted := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted)
				g.Expect(admitted).To(gomega.HaveValue(gomega.HaveField("Status", metav1.ConditionTrue)))
				observed := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
				g.Expect(observed).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadPodsScheduled,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForScheduling,
					Message: "At least one required pod is not scheduled",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(observed.LastTransitionTime.Time).To(gomega.BeTemporally(">", admitted.LastTransitionTime.Time))
				first = *observed
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, Message: workload.PodsNotReadyMessage},
			)

			ginkgo.By("checking the workload is evicted with the WaitForScheduling cause")
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(cond).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(wl.Status.SchedulingStats).To(gomega.HaveValue(gomega.HaveField("Evictions", gomega.ContainElement(
					kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadEvictedByPodsReadyTimeout,
						UnderlyingCause: kueue.WorkloadWaitForScheduling,
						Count:           1,
					},
				))))
			}, behavioral.Timeout+mediumUnscheduledTimeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, kueue.WorkloadEvictedByPodsReadyTimeout, kueue.WorkloadWaitForScheduling, "", 1)

			ginkgo.By("re-admitting the workload as soon as its quota reservation is released")
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeFalse())
				released := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted)
				fakeClock := testingclock.NewFakeClock(released.LastTransitionTime.Add(time.Second))
				g.Expect(workloadpatching.PatchAdmissionStatus(ctx, k8sClient, wl, fakeClock, func(wl *kueue.Workload) (bool, error) {
					return workload.SetQuotaReservation(wl, admission, fakeClock), nil
				})).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)

			ginkgo.By("checking the tracker observes the pod again for the new admission")
			var second metav1.Condition
			var admittedAt time.Time
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				admitted := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted)
				g.Expect(admitted).To(gomega.HaveValue(gomega.HaveField("Status", metav1.ConditionTrue)))
				observed := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsScheduled)
				g.Expect(observed).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadPodsScheduled,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForScheduling,
					Message: "At least one required pod is not scheduled",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(observed.LastTransitionTime.Time).To(gomega.BeTemporally(">", admitted.LastTransitionTime.Time))
				second = *observed
				admittedAt = admitted.LastTransitionTime.Time
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(second.LastTransitionTime.Time).To(gomega.BeTemporally(">", first.LastTransitionTime.Time))
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, Message: workload.PodsNotReadyMessage},
			)

			ginkgo.By("checking the workload is evicted again, timed from the new admission")
			var evicted metav1.Condition
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(cond).To(gomega.HaveValue(gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
				g.Expect(wl.Status.SchedulingStats).To(gomega.HaveValue(gomega.HaveField("Evictions", gomega.ContainElement(
					kueue.WorkloadSchedulingStatsEviction{
						Reason:          kueue.WorkloadEvictedByPodsReadyTimeout,
						UnderlyingCause: kueue.WorkloadWaitForScheduling,
						Count:           2,
					},
				))))
				evicted = *cond
			}, behavioral.Timeout+mediumUnscheduledTimeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, kueue.WorkloadEvictedByPodsReadyTimeout, kueue.WorkloadWaitForScheduling, "", 2)
			gomega.Expect(evicted.LastTransitionTime.Time).To(gomega.BeTemporally(">=", admittedAt.Add(mediumUnscheduledTimeout)))
		})
	})
})

var _ = ginkgo.Describe("Job controller with Concurrent Admission", ginkgo.Label("job:batch", "area:jobs"), func() {
	var (
		ns                 *corev1.Namespace
		admissionCheck     *kueue.AdmissionCheck
		reservedFlavor     *kueue.ResourceFlavor
		provisioningFlavor *kueue.ResourceFlavor
		clusterQueue       *kueue.ClusterQueue
		localQueue         *kueue.LocalQueue
		provisioningCheck  = kueue.AdmissionCheckReference("provisioning")
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ConcurrentAdmission, true)
		fwk.StartManager(ctx, cfg, managerAndControllersSetup(false, true, nil))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "concurrent-")

		admissionCheck = utiltestingapi.MakeAdmissionCheck(string(provisioningCheck)).ControllerName("ac-controller").Obj()
		behavioral.MustCreate(ctx, k8sClient, admissionCheck)
		behavioral.SetAdmissionCheckActive(ctx, k8sClient, admissionCheck, metav1.ConditionTrue)

		reservedFlavor = utiltestingapi.MakeResourceFlavor("reserved").Obj()
		behavioral.MustCreate(ctx, k8sClient, reservedFlavor)
		provisioningFlavor = utiltestingapi.MakeResourceFlavor("provisioning").NodeLabel(instanceKey, "provisioning").Obj()
		behavioral.MustCreate(ctx, k8sClient, provisioningFlavor)

		// Only the provisioning flavor has quota and requires the admission check, so
		// the admitted Variant is the one carrying the check state.
		clusterQueue = utiltestingapi.MakeClusterQueue("concurrent-cq").
			ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas(reservedFlavor.Name).Resource(corev1.ResourceCPU, "0").Obj(),
				*utiltestingapi.MakeFlavorQuotas(provisioningFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj(),
			).
			AdmissionCheckStrategy(
				*utiltestingapi.MakeAdmissionCheckStrategyRule(provisioningCheck, kueue.ResourceFlavorReference(provisioningFlavor.Name)).Obj(),
			).Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)
		localQueue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, provisioningFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, reservedFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, admissionCheck, true)
		fwk.StopManager(ctx)
	})

	ginkgo.It("Should start the job with the pod set updates of the admitted Variant's admission checks", func() {
		job := testingjob.MakeJob(jobName, ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Obj()
		ginkgo.By("creating the job", func() {
			behavioral.MustCreate(ctx, k8sClient, job)
		})

		var variant *kueue.Workload
		ginkgo.By("waiting for the Variant to reserve quota on the provisioning flavor", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				workloads := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).To(gomega.Succeed())
				for _, wl := range behavioral.FindConcurrentAdmissionVariants(workloads.Items) {
					if workload.HasQuotaReservation(&wl) {
						variant = &wl
					}
				}
				g.Expect(variant).NotTo(gomega.BeNil())
				g.Expect(workload.IsAdmitted(variant)).To(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("setting the admission check ready with pod set updates on the Variant", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(variant), variant)).To(gomega.Succeed())
				workloadpatching.SetAdmissionCheckState(&variant.Status.AdmissionChecks, kueue.AdmissionCheckState{
					Name:  provisioningCheck,
					State: kueue.CheckStateReady,
					PodSetUpdates: []kueue.PodSetUpdate{{
						Name:         kueue.DefaultPodSetName,
						Labels:       map[string]string{"label1": "label-value1"},
						Annotations:  map[string]string{"ann1": "ann-value1"},
						NodeSelector: map[string]string{"selector1": "selector-value1"},
					}},
				}, behavioral.RealClock)
				g.Expect(k8sClient.Status().Update(ctx, variant)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verifying the job is started with the Variant's pod set updates", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).To(gomega.Succeed())
				g.Expect(ptr.Deref(job.Spec.Suspend, false)).To(gomega.BeFalse())
				g.Expect(job.Spec.Template.Annotations).To(gomega.HaveKeyWithValue("ann1", "ann-value1"))
				g.Expect(job.Spec.Template.Labels).To(gomega.HaveKeyWithValue("label1", "label-value1"))
				g.Expect(job.Spec.Template.Spec.NodeSelector).To(gomega.HaveKeyWithValue("selector1", "selector-value1"))
				g.Expect(job.Spec.Template.Spec.NodeSelector).To(gomega.HaveKeyWithValue(instanceKey, "provisioning"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})
