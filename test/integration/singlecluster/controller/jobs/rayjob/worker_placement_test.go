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

package rayjob

import (
	"context"
	"fmt"
	"strings"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	rayutils "github.com/ray-project/kuberay/ray-operator/controllers/ray/utils"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	workloadrayjob "sigs.k8s.io/kueue/pkg/controller/jobs/rayjob"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	testingraycluster "sigs.k8s.io/kueue/pkg/util/testingjobs/raycluster"
	testingrayjob "sigs.k8s.io/kueue/pkg/util/testingjobs/rayjob"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("Worker placement metrics", ginkgo.Label("job:ray", "area:jobs"), func() {
	ginkgo.It("observes worker bindings without another RayJob or Workload update", func() {
		fwk.StartManagerForSpec(ctx, cfg, func(ctx context.Context, mgr ctrl.Manager) {
			integrations := jobframework.NewIntegrationManager()
			gomega.Expect(workloadrayjob.RegisterIntegration(integrations)).To(gomega.Succeed())
			cb, found := integrations.GetIntegration(workloadrayjob.FrameworkName)
			gomega.Expect(found).To(gomega.BeTrue())
			for _, factory := range cb.NewAdditionalReconcilers {
				r, err := factory(ctx, mgr.GetClient(), mgr.GetFieldIndexer(), mgr.GetEventRecorder("test"))
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(r.SetupWithManager(mgr)).To(gomega.Succeed())
			}
			gomega.Expect(cb.SetupWebhook(mgr)).To(gomega.Succeed())
		})
		ns := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "ray-placement-")
		ginkgo.DeferCleanup(func() { gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed()) })
		job := testingrayjob.MakeJob("job", ns.Name).Suspend(false).
			WithWorkerGroups(*testingraycluster.MakeWorkerGroup("workers", 2).Obj()).Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		cluster := testingraycluster.MakeCluster("cluster", ns.Name).Obj()
		rayJobGVK := rayv1.GroupVersion.WithKind("RayJob")
		cluster.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, rayJobGVK)}
		behavioral.MustCreate(ctx, k8sClient, cluster)
		job.Status.RayClusterName = cluster.Name
		gomega.Expect(k8sClient.Status().Update(ctx, job)).To(gomega.Succeed())
		wl := utiltestingapi.MakeWorkload(workloadrayjob.GetWorkloadNameForRayJob(job.Name, job.UID), ns.Name).
			Queue("queue").ControllerReference(rayJobGVK, job.Name, string(job.UID)).Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)
		integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wl), utiltestingapi.MakeAdmission("cq").
			PodSets(kueue.PodSetAssignment{Name: kueue.DefaultPodSetName}).Obj())
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)

		for i, want := range []int{4, 0} {
			p := testingpod.MakePod(fmt.Sprintf("worker-%d", i), ns.Name).
				OwnerReferenceWithUID(cluster.Name, rayv1.GroupVersion.WithKind("RayCluster"), string(cluster.UID)).
				Label(rayutils.RayNodeTypeLabelKey, string(rayv1.WorkerNode)).Label(rayutils.RayNodeGroupLabelKey, "workers").
				RequestAndLimit("nvidia.com/gpu", "4").Obj()
			behavioral.MustCreate(ctx, k8sClient, p)
			integration.BindPodWithNode(ctx, k8sClient, "node", p)
			gomega.Eventually(func(g gomega.Gomega) {
				const name = "kueue_rayjob_partial_placement_held_gpus"
				wantMetric := fmt.Sprintf("# HELP %s GPU requests of bound workers of partially placed fixed-size RayJobs.\n# TYPE %s gauge\n%s %d\n", name, name, name, want)
				g.Expect(testutil.GatherAndCompare(ctrlmetrics.Registry, strings.NewReader(wantMetric), name)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}
	})
})
