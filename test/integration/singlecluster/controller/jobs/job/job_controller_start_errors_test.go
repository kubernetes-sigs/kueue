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
	"sync/atomic"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("Job controller start errors", ginkgo.Label("job:batch", "area:jobs"), func() {
	var (
		ns                   *corev1.Namespace
		failStart            atomic.Bool
		startFailureObserved chan struct{}
	)

	newTransientStartFailingClient := func(config *rest.Config, options client.Options) (client.Client, error) {
		baseClient, err := client.NewWithWatch(config, options)
		if err != nil {
			return nil, err
		}
		return interceptor.NewClient(baseClient, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*batchv1.Job); ok && failStart.CompareAndSwap(true, false) {
					close(startFailureObserved)
					return apierrors.NewServiceUnavailable("simulated transient start failure")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}), nil
	}

	ginkgo.BeforeEach(func() {
		failStart.Store(false)
		startFailureObserved = make(chan struct{})
		fwk.StartManagerForSpec(ctx, cfg,
			managerSetup(),
			framework.WithNewClient(newTransientStartFailingClient))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "start-errors-")
	})

	ginkgo.AfterEach(func() {
		failStart.Store(false)
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.It("Should retry starting the job after a transient API error", func() {
		job := testingjob.MakeJob(jobName, ns.Name).Queue("queue").Suspend(true).Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("failing the first Job start update with a transient API error")
		failStart.Store(true)
		admission := utiltestingapi.MakeAdmission("cq").Obj()
		integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
		gomega.Eventually(startFailureObserved, behavioral.Timeout).Should(gomega.BeClosed())

		ginkgo.By("checking a later reconciliation starts the Job without finishing the Workload")
		createdJob := &batchv1.Job{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)).To(gomega.Succeed())
			g.Expect(ptr.Deref(createdJob.Spec.Suspend, true)).To(gomega.BeFalse())
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			g.Expect(apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadFinished)).To(gomega.BeNil())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
})
