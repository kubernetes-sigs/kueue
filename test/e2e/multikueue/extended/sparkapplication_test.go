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
	sparkcommon "github.com/kubeflow/spark-operator/v2/pkg/common"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	workloadsparkapplication "sigs.k8s.io/kueue/pkg/controller/jobs/sparkapplication"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingsparkapplication "sigs.k8s.io/kueue/pkg/util/testingjobs/sparkapplication"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/e2e"
)

type sparkApplicationTestContext struct {
	managerNs    *corev1.Namespace
	managerLq    *kueue.LocalQueue
	multiKueueAc *kueue.AdmissionCheck
}

func registerSparkApplicationTests(contextProvider func() sparkApplicationTestContext) {
	ginkgo.It("Should run a SparkApplication on worker if admitted", ginkgo.Label("feature:spark"), func() {
		tc := contextProvider()
		managerNs := tc.managerNs
		managerLq := tc.managerLq
		multiKueueAc := tc.multiKueueAc

		const serviceAccountName = "spark"

		ginkgo.By("Creating the Spark service account in the manager cluster", func() {
			// The SparkApplication must not run here. Without the service account
			// no driver Pod could be created, and the check below would always pass.
			behavioral.MustCreate(ctx, k8sManagerClient, &corev1.ServiceAccount{
				Name:      serviceAccountName,
				Namespace: managerNs.Name,
			})
		})

		ginkgo.By("Creating the Spark service account in the worker clusters", func() {
			for _, workerClient := range []client.Client{k8sWorker1Client, k8sWorker2Client} {
				behavioral.MustCreate(ctx, workerClient, &corev1.ServiceAccount{
					Name:      serviceAccountName,
					Namespace: managerNs.Name,
				})
				behavioral.MustCreate(ctx, workerClient, utiltesting.MakeRoleBinding("spark-edit", managerNs.Name).
					Subject(rbacv1.ServiceAccountKind, serviceAccountName, managerNs.Name).
					RoleRef(rbacv1.GroupName, "ClusterRole", "edit").
					Obj())
			}
		})

		sparkImage := e2e.GetSparkTestImage()
		sparkApp := testingsparkapplication.MakeSparkApplication("sparkapplication1", managerNs.Name).
			Image(sparkImage).
			SparkVersion(e2e.VersionFromImage(sparkImage)).
			DriverServiceAccount(serviceAccountName).
			ExecutorServiceAccount(serviceAccountName).
			Queue(managerLq.Name).
			Obj()

		ginkgo.By("Creating the SparkApplication", func() {
			behavioral.MustCreate(ctx, k8sManagerClient, sparkApp)
			gomega.Expect(sparkApp.Spec.ManagedBy).To(gomega.HaveValue(gomega.Equal(kueue.MultiKueueControllerName)))
		})

		wlLookupKey := types.NamespacedName{Name: workloadsparkapplication.GetWorkloadNameForSparkApplication(sparkApp.Name, sparkApp.UID), Namespace: managerNs.Name}

		admittedWorker := e2e.ExpectWorkloadsToBeAdmittedAndGetWorkerName(ctx, k8sManagerClient, wlLookupKey, multiKueueAc.Name)
		ginkgo.GinkgoLogr.Info("SparkApplication is admitted in a worker cluster", "sparkApplication", client.ObjectKeyFromObject(sparkApp), "workerCluster", admittedWorker)

		ginkgo.By("Waiting for the SparkApplication to complete", func() {
			e2e.ExpectSparkApplicationToComplete(ctx, k8sManagerClient, client.ObjectKeyFromObject(sparkApp))
			behavioral.ExpectWorkloadToFinish(ctx, k8sManagerClient, wlLookupKey)
		})

		ginkgo.By("Checking the SparkApplication did not run in the manager cluster", func() {
			pods := &corev1.PodList{}
			gomega.Expect(k8sManagerClient.List(ctx, pods, client.InNamespace(managerNs.Name), client.MatchingLabels{
				sparkcommon.LabelSparkAppName: sparkApp.Name,
			})).To(gomega.Succeed())
			gomega.Expect(pods.Items).To(gomega.BeEmpty())
		})

		ginkgo.By("Checking no objects are left in the worker clusters", func() {
			wl := &kueue.Workload{
				Name:      wlLookupKey.Name,
				Namespace: wlLookupKey.Namespace,
			}
			e2e.ExpectObjectToBeDeletedOnClusters(ctx, wl, k8sWorker1Client, k8sWorker2Client)
			e2e.ExpectObjectToBeDeletedOnClusters(ctx, sparkApp, k8sWorker1Client, k8sWorker2Client)
		})
	})
}
