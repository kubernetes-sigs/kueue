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

package kueuectl

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/duration"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/listlimit"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("Kueuectl List", func() {
	var ns *corev1.Namespace

	ginkgo.BeforeEach(func() {
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "ns-")
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.When("List Pods", func() {
		var labelPod, annotationPod, otherPod *corev1.Pod
		ginkgo.BeforeEach(func() {
			labelPod = testingpod.MakePod("train-0", ns.Name).GroupNameLabel("train").Obj()
			annotationPod = testingpod.MakePod("train-1", ns.Name).GroupNameAnnotation("train").Obj()
			otherPod = testingpod.MakePod("other-0", ns.Name).GroupNameAnnotation("other").Obj()
			behavioral.MustCreate(ctx, k8sClient, labelPod)
			behavioral.MustCreate(ctx, k8sClient, annotationPod)
			behavioral.MustCreate(ctx, k8sClient, otherPod)
		})

		ginkgo.It("Should list mixed Pod group members only in the label-based Pod's namespace", func() {
			otherNs := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "ns-other-")
			ginkgo.DeferCleanup(func() {
				gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, otherNs)).To(gomega.Succeed())
			})
			sameGroupNamePod := testingpod.MakePod("train-other-ns", otherNs.Name).GroupNameLabel("train").Obj()
			behavioral.MustCreate(ctx, k8sClient, sameGroupNamePod)

			output, errOutput := executeKueuectl(cfg, []string{"list", "pods", "-A", "--for", "pod/" + labelPod.Name})
			gomega.Expect(errOutput.String()).To(gomega.ContainSubstring("listing all Pods in namespace %q", ns.Name))
			gomega.Expect(output.String()).To(gomega.ContainSubstring(labelPod.Name))
			gomega.Expect(output.String()).To(gomega.ContainSubstring(annotationPod.Name))
			gomega.Expect(output.String()).NotTo(gomega.ContainSubstring(otherPod.Name))
			gomega.Expect(output.String()).NotTo(gomega.ContainSubstring(sameGroupNamePod.Name))
		})

		ginkgo.It("Should list mixed Pod group members as JSON for an annotation-based Pod", func() {
			output, errOutput := executeKueuectl(cfg, []string{"list", "pods", "--namespace", ns.Name, "--for", "pod/" + annotationPod.Name, "-o", "json"})
			gomega.Expect(errOutput.String()).To(gomega.ContainSubstring("listing all Pods in namespace %q", ns.Name))

			var pods corev1.PodList
			gomega.Expect(json.Unmarshal(output.Bytes(), &pods)).To(gomega.Succeed())
			gomega.Expect(pods.Items).To(gomega.ConsistOf(
				gomega.HaveField("Name", labelPod.Name),
				gomega.HaveField("Name", annotationPod.Name),
			))
		})
	})

	ginkgo.When("List LocalQueue", func() {
		var (
			lq1 *kueue.LocalQueue
			lq2 *kueue.LocalQueue
			lq3 *kueue.LocalQueue
		)

		ginkgo.JustBeforeEach(func() {
			lq1 = utiltestingapi.MakeLocalQueue("lq1", ns.Name).ClusterQueue("cq1").Obj()
			behavioral.MustCreate(ctx, k8sClient, lq1)

			lq2 = utiltestingapi.MakeLocalQueue("lq2", ns.Name).ClusterQueue("very-long-cluster-queue-name").Obj()
			behavioral.MustCreate(ctx, k8sClient, lq2)

			lq3 = utiltestingapi.MakeLocalQueue("very-long-local-queue-name", ns.Name).ClusterQueue("cq1").Obj()
			behavioral.MustCreate(ctx, k8sClient, lq3)
		})

		// Simple client set that are using on unit tests not allow to filter by field selector.
		ginkgo.It("Should print local queues list filtered by field selector", func() {
			executeTime := time.Now()
			output, errOutput := executeKueuectl(cfg, []string{"list", "localqueue", "--field-selector",
				fmt.Sprintf("metadata.name=%s", lq1.Name), "--namespace", ns.Name}, withClock(testingclock.NewFakeClock(executeTime)))
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())

			gomega.Expect(output.String()).Should(gomega.Equal(fmt.Sprintf(`NAME   CLUSTERQUEUE   PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
lq1    cq1            0                   0                    false    %s
`,
				duration.HumanDuration(executeTime.Sub(lq1.CreationTimestamp.Time)),
			)))
		})

		ginkgo.It("Should print local queues list filtered by active status", func() {
			cq1 := utiltestingapi.MakeClusterQueue("cq1").Obj()
			behavioral.MustCreate(ctx, k8sClient, cq1)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq1, true)
			})
			behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq1, lq3)

			ginkgo.By("Listing active local queues", func() {
				executeTime := time.Now()
				output, errOutput := executeKueuectl(cfg, []string{"list", "localqueue", "--active=true", "--namespace", ns.Name}, withClock(testingclock.NewFakeClock(executeTime)))
				gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())

				gomega.Expect(output.String()).Should(gomega.Equal(fmt.Sprintf(`NAME                         CLUSTERQUEUE   PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
lq1                          cq1            0                   0                    true     %s
very-long-local-queue-name   cq1            0                   0                    true     %s
`,
					duration.HumanDuration(executeTime.Sub(lq1.CreationTimestamp.Time)),
					duration.HumanDuration(executeTime.Sub(lq3.CreationTimestamp.Time)),
				)))
			})

			ginkgo.By("Listing inactive local queues", func() {
				executeTime := time.Now()
				output, errOutput := executeKueuectl(cfg, []string{"list", "localqueue", "--active=false", "--namespace", ns.Name}, withClock(testingclock.NewFakeClock(executeTime)))
				gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())

				gomega.Expect(output.String()).Should(gomega.Equal(fmt.Sprintf(`NAME   CLUSTERQUEUE                   PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
lq2    very-long-cluster-queue-name   0                   0                    false    %s
`,
					duration.HumanDuration(executeTime.Sub(lq2.CreationTimestamp.Time)),
				)))
			})
		})

		// Simple client set that are using on unit tests not allow paging.
		ginkgo.It("Should print local queues list with paging", func() {
			executeTime := time.Now()
			ginkgo.GinkgoT().Setenv(listlimit.KueuectlListRequestLimitEnvName, "1")
			output, errOutput := executeKueuectl(cfg, []string{"list", "localqueue", "--namespace", ns.Name}, withClock(testingclock.NewFakeClock(executeTime)))
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())

			gomega.Expect(output.String()).Should(gomega.Equal(fmt.Sprintf(`NAME                         CLUSTERQUEUE                   PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
lq1                          cq1                            0                   0                    false    %s
lq2                          very-long-cluster-queue-name   0                   0                    false    %s
very-long-local-queue-name   cq1                            0                   0                    false    %s
`,
				duration.HumanDuration(executeTime.Sub(lq1.CreationTimestamp.Time)),
				duration.HumanDuration(executeTime.Sub(lq2.CreationTimestamp.Time)),
				duration.HumanDuration(executeTime.Sub(lq3.CreationTimestamp.Time)),
			)))
		})

		ginkgo.It("Should list local queues in the current namespace as JSON", func() {
			output, errOutput := executeKueuectl(cfg, []string{"list", "localqueue", "--namespace", ns.Name, "-o", "json"})
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())

			ginkgo.By("Verify the JSON output round-trips into the LocalQueueList type", func() {
				var listOut kueue.LocalQueueList
				gomega.Expect(json.Unmarshal(output.Bytes(), &listOut)).To(gomega.Succeed())
				gomega.Expect(listOut.Items).To(gomega.HaveLen(3))
				gomega.Expect(listOut.Items).To(gomega.ContainElement(gomega.SatisfyAll(
					gomega.HaveField("Name", "lq1"),
					gomega.HaveField("Spec.ClusterQueue", kueue.ClusterQueueReference("cq1")),
				)))
			})
		})

		ginkgo.It("Should list local queues across all namespaces with -A", func() {
			otherNs := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "ns-other-")
			ginkgo.DeferCleanup(func() {
				gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, otherNs)).To(gomega.Succeed())
			})
			otherLq := utiltestingapi.MakeLocalQueue("lq-other", otherNs.Name).ClusterQueue("cq1").Obj()
			behavioral.MustCreate(ctx, k8sClient, otherLq)

			// Create an LQ in the primary namespace so we can assert that both
			// LQs (primary and other-ns) appear in the cross-namespace list.
			primaryLq := utiltestingapi.MakeLocalQueue("lq-primary", ns.Name).ClusterQueue("cq1").Obj()
			behavioral.MustCreate(ctx, k8sClient, primaryLq)

			output, errOutput := executeKueuectl(cfg, []string{"list", "localqueue", "-A", "-o", "json"})
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())

			ginkgo.By("Verify the JSON output contains the LQs from both namespaces", func() {
				var listOut kueue.LocalQueueList
				gomega.Expect(json.Unmarshal(output.Bytes(), &listOut)).To(gomega.Succeed())
				gomega.Expect(listOut.Items).To(gomega.ContainElement(gomega.SatisfyAll(
					gomega.HaveField("Name", "lq-primary"),
					gomega.HaveField("Namespace", ns.Name),
				)))
				gomega.Expect(listOut.Items).To(gomega.ContainElement(gomega.SatisfyAll(
					gomega.HaveField("Name", "lq-other"),
					gomega.HaveField("Namespace", otherNs.Name),
				)))
			})
		})
	})

	ginkgo.When("List ClusterQueue", func() {
		var (
			cq1 *kueue.ClusterQueue
			cq2 *kueue.ClusterQueue
		)

		ginkgo.JustBeforeEach(func() {
			cq1 = utiltestingapi.MakeClusterQueue("cq1").Obj()
			behavioral.MustCreate(ctx, k8sClient, cq1)

			cq2 = utiltestingapi.MakeClusterQueue("very-long-cluster-queue-name").Obj()
			behavioral.MustCreate(ctx, k8sClient, cq2)

			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq1, cq2)
		})

		ginkgo.JustAfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq1, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq2, true)
		})

		// Simple client set that are using on unit tests not allow to filter by field selector.
		ginkgo.It("Should print cluster queues list filtered by field selector", func() {
			executeTime := time.Now()
			output, errOutput := executeKueuectl(cfg, []string{"list", "clusterqueue", "--field-selector",
				fmt.Sprintf("metadata.name=%s", cq1.Name)}, withClock(testingclock.NewFakeClock(executeTime)))
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())
			gomega.Expect(output.String()).Should(gomega.Equal(fmt.Sprintf(`NAME   COHORT   PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
cq1             0                   0                    true     %s
`,
				duration.HumanDuration(executeTime.Sub(cq1.CreationTimestamp.Time)),
			)))
		})

		// Simple client set that are using on unit tests not allow paging.
		ginkgo.It("Should print cluster queues list with paging", func() {
			executeTime := time.Now()
			ginkgo.GinkgoT().Setenv(listlimit.KueuectlListRequestLimitEnvName, "1")
			output, errOutput := executeKueuectl(cfg, []string{"list", "clusterqueue"}, withClock(testingclock.NewFakeClock(executeTime)))
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())
			gomega.Expect(output.String()).Should(gomega.Equal(fmt.Sprintf(`NAME                           COHORT   PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
cq1                                     0                   0                    true     %s
very-long-cluster-queue-name            0                   0                    true     %s
`,
				duration.HumanDuration(executeTime.Sub(cq1.CreationTimestamp.Time)),
				duration.HumanDuration(executeTime.Sub(cq2.CreationTimestamp.Time)),
			)))
		})
	})

	ginkgo.When("List Workloads", func() {
		var (
			wl1 *kueue.Workload
			wl2 *kueue.Workload
			wl3 *kueue.Workload
		)

		ginkgo.JustBeforeEach(func() {
			wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).Queue("lq1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).Queue("very-long-local-queue-name").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)

			wl3 = utiltestingapi.MakeWorkload("very-long-workload-name", ns.Name).Queue("lq1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl3)
		})

		// Simple client set that are using on unit tests not allow to filter by field selector.
		ginkgo.It("Should print workloads list filtered by field selector", func() {
			executeTime := time.Now()
			output, errOutput := executeKueuectl(cfg, []string{"list", "workload", "--field-selector",
				fmt.Sprintf("metadata.name=%s", wl1.Name), "--namespace", ns.Name}, withClock(testingclock.NewFakeClock(executeTime)))
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())
			gomega.Expect(output.String()).Should(gomega.Equal(fmt.Sprintf(`NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1                          lq1                         PENDING                                   %s
`,
				duration.HumanDuration(executeTime.Sub(wl1.CreationTimestamp.Time)))))
		})

		// Simple client set that are using on unit tests not allow paging.
		ginkgo.It("Should print workloads list with paging", func() {
			executeTime := time.Now()
			ginkgo.GinkgoT().Setenv(listlimit.KueuectlListRequestLimitEnvName, "1")
			output, errOutput := executeKueuectl(cfg, []string{"list", "workload", "--namespace", ns.Name}, withClock(testingclock.NewFakeClock(executeTime)))
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())
			gomega.Expect(output.String()).
				Should(gomega.Equal(fmt.Sprintf(`NAME                      JOB TYPE   JOB NAME   LOCALQUEUE                   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
very-long-workload-name                         lq1                                         PENDING                                   %s
wl1                                             lq1                                         PENDING                                   %s
wl2                                             very-long-local-queue-name                  PENDING                                   %s
`,
					duration.HumanDuration(executeTime.Sub(wl3.CreationTimestamp.Time)),
					duration.HumanDuration(executeTime.Sub(wl1.CreationTimestamp.Time)),
					duration.HumanDuration(executeTime.Sub(wl2.CreationTimestamp.Time)),
				)))
		})

		ginkgo.It("Should print workloads list with the API group in JOB TYPE", func() {
			wlOwned := utiltestingapi.MakeWorkload("wl-owned", ns.Name).
				Queue("lq1").
				OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "job1-uid").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlOwned)

			executeTime := time.Now()
			output, errOutput := executeKueuectl(cfg, []string{"list", "workload", "--field-selector",
				fmt.Sprintf("metadata.name=%s", wlOwned.Name), "--namespace", ns.Name}, withClock(testingclock.NewFakeClock(executeTime)))
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())
			gomega.Expect(output.String()).Should(gomega.Equal(fmt.Sprintf(`NAME       JOB TYPE    JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl-owned   job.batch   job1       lq1                         PENDING                                   %s
`,
				duration.HumanDuration(executeTime.Sub(wlOwned.CreationTimestamp.Time)))))
		})

		ginkgo.It("Should filter workloads by status.admission.clusterQueue field selector", func() {
			wlCQ1 := utiltestingapi.MakeWorkload("wl-cq1", ns.Name).Queue("lq1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlCQ1)
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wlCQ1), utiltestingapi.MakeAdmission("cq1").Obj())

			wlCQ2a := utiltestingapi.MakeWorkload("wl-cq2a", ns.Name).Queue("lq1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlCQ2a)
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wlCQ2a), utiltestingapi.MakeAdmission("cq2").Obj())

			wlCQ2b := utiltestingapi.MakeWorkload("wl-cq2b", ns.Name).Queue("lq1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlCQ2b)
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wlCQ2b), utiltestingapi.MakeAdmission("cq2").Obj())

			wlPending := utiltestingapi.MakeWorkload("wl-pending", ns.Name).Queue("lq1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlPending)

			ginkgo.By("filtering for a specific ClusterQueue")
			output, errOutput := executeKueuectl(cfg, []string{"list", "workload", "--field-selector",
				"status.admission.clusterQueue=cq2", "--namespace", ns.Name})
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())
			gomega.Expect(output.String()).Should(gomega.ContainSubstring("wl-cq2a"))
			gomega.Expect(output.String()).Should(gomega.ContainSubstring("wl-cq2b"))
			gomega.Expect(output.String()).ShouldNot(gomega.ContainSubstring("wl-cq1"))
			gomega.Expect(output.String()).ShouldNot(gomega.ContainSubstring("wl-pending"))
			gomega.Expect(output.String()).ShouldNot(gomega.ContainSubstring("very-long-workload-name"))

			ginkgo.By("filtering for any ClusterQueue (all reserved workloads)")
			output, errOutput = executeKueuectl(cfg, []string{"list", "workload", "--field-selector",
				"status.admission.clusterQueue!=", "--namespace", ns.Name})
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())
			gomega.Expect(output.String()).Should(gomega.ContainSubstring("wl-cq1"))
			gomega.Expect(output.String()).Should(gomega.ContainSubstring("wl-cq2a"))
			gomega.Expect(output.String()).Should(gomega.ContainSubstring("wl-cq2b"))
			gomega.Expect(output.String()).ShouldNot(gomega.ContainSubstring("wl-pending"))
			gomega.Expect(output.String()).ShouldNot(gomega.ContainSubstring("very-long-workload-name"))

			ginkgo.By("filtering for workloads without quota reserved")
			output, errOutput = executeKueuectl(cfg, []string{"list", "workload", "--field-selector",
				"status.admission.clusterQueue=", "--namespace", ns.Name})
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())
			gomega.Expect(output.String()).Should(gomega.ContainSubstring("wl-pending"))
			gomega.Expect(output.String()).Should(gomega.ContainSubstring("wl1"))
			gomega.Expect(output.String()).Should(gomega.ContainSubstring("wl2"))
			gomega.Expect(output.String()).Should(gomega.ContainSubstring("very-long-workload-name"))
			gomega.Expect(output.String()).ShouldNot(gomega.ContainSubstring("wl-cq1"))
			gomega.Expect(output.String()).ShouldNot(gomega.ContainSubstring("wl-cq2a"))
			gomega.Expect(output.String()).ShouldNot(gomega.ContainSubstring("wl-cq2b"))
		})

		ginkgo.It("Should print workloads list when a pending workload has no queue name", func() {
			wlNoQueue := utiltestingapi.MakeWorkload("wl-no-queue", ns.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, wlNoQueue)

			output, errOutput := executeKueuectl(cfg, []string{"list", "workload", "--namespace", ns.Name})
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())
			gomega.Expect(output.String()).Should(gomega.ContainSubstring("wl-no-queue"))
			gomega.Expect(output.String()).Should(gomega.ContainSubstring("wl1"))
			gomega.Expect(output.String()).Should(gomega.ContainSubstring("wl2"))
			gomega.Expect(output.String()).Should(gomega.ContainSubstring("very-long-workload-name"))
		})
	})

	ginkgo.When("List ResourceFlavors", func() {
		var (
			rf1 *kueue.ResourceFlavor
			rf2 *kueue.ResourceFlavor
		)

		ginkgo.JustBeforeEach(func() {
			rf1 = utiltestingapi.MakeResourceFlavor("rf1").Obj()
			behavioral.MustCreate(ctx, k8sClient, rf1)

			rf2 = utiltestingapi.MakeResourceFlavor("very-long-resource-flavor-name").Obj()
			behavioral.MustCreate(ctx, k8sClient, rf2)
		})

		ginkgo.JustAfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf1, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf2, true)
		})

		// Simple client set that are using on unit tests not allow to filter by field selector.
		ginkgo.It("Should print resource flavor list filtered by field selector", func() {
			executeTime := time.Now()
			output, errOutput := executeKueuectl(cfg, []string{"list", "resourceflavor", "--field-selector",
				fmt.Sprintf("metadata.name=%s", rf1.Name)}, withClock(testingclock.NewFakeClock(executeTime)))
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())
			gomega.Expect(output.String()).Should(gomega.Equal(fmt.Sprintf(`NAME   NODE LABELS   AGE
rf1                  %s
`,
				duration.HumanDuration(executeTime.Sub(rf1.CreationTimestamp.Time)),
			)))
		})

		// Simple client set that are using on unit tests not allow paging.
		ginkgo.It("Should print resource flavor list with paging", func() {
			executeTime := time.Now()
			ginkgo.GinkgoT().Setenv(listlimit.KueuectlListRequestLimitEnvName, "1")
			output, errOutput := executeKueuectl(cfg, []string{"list", "resourceflavor"}, withClock(testingclock.NewFakeClock(executeTime)))
			gomega.Expect(errOutput.String()).Should(gomega.BeEmpty())
			gomega.Expect(output.String()).Should(gomega.Equal(fmt.Sprintf(`NAME                             NODE LABELS   AGE
rf1                                            %s
very-long-resource-flavor-name                 %s
`,
				duration.HumanDuration(executeTime.Sub(rf1.CreationTimestamp.Time)),
				duration.HumanDuration(executeTime.Sub(rf2.CreationTimestamp.Time)),
			)))
		})
	})
})
