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
	"cmp"
	"context"
	"os"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	versionutil "k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/kueue/pkg/util/kubeversion"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/e2e"
)

var (
	managerK8SVersion  *versionutil.Version
	managerClusterName string
	worker1ClusterName string
	worker2ClusterName string
	kueueNS            = e2e.GetKueueNamespace()

	k8sManagerClient client.Client
	k8sWorker1Client client.Client
	k8sWorker2Client client.Client
	ctx              context.Context

	managerCfg *rest.Config
	worker1Cfg *rest.Config
	worker2Cfg *rest.Config

	worker1KConfig []byte
	worker2KConfig []byte

	managerRestClient *rest.RESTClient
	worker1RestClient *rest.RESTClient
	worker2RestClient *rest.RESTClient
)

func TestAPIs(t *testing.T) {
	e2e.RunE2ESuite(t, "End To End Extended MultiKueue Suite")
}

var _ = ginkgo.SynchronizedBeforeSuite(
	func() {
		behavioral.SetupLogger()

		initClusterClients()
		createSharedMultiKueueSecrets(context.Background())
	},
	func() {
		behavioral.SetupLogger()

		initClusterClients()
		ctx = ginkgo.GinkgoT().Context()

		waitForAvailableStart := time.Now()
		e2e.WaitForKueueAvailability(ctx, k8sManagerClient)
		e2e.WaitForKueueAvailability(ctx, k8sWorker1Client)
		e2e.WaitForKueueAvailability(ctx, k8sWorker2Client)

		labelFilter := ginkgo.GinkgoLabelFilter()

		if ginkgo.Label("feature:jobset", "feature:trainjob").MatchesLabelFilter(labelFilter) {
			e2e.WaitForJobSetAvailability(ctx, k8sManagerClient)
			e2e.WaitForJobSetAvailability(ctx, k8sWorker1Client)
			e2e.WaitForJobSetAvailability(ctx, k8sWorker2Client)
		}

		if ginkgo.Label("feature:pytorchjob").MatchesLabelFilter(labelFilter) {
			e2e.WaitForKubeFlowTrainingOperatorAvailability(ctx, k8sManagerClient)
			e2e.WaitForKubeFlowTrainingOperatorAvailability(ctx, k8sWorker1Client)
			e2e.WaitForKubeFlowTrainingOperatorAvailability(ctx, k8sWorker2Client)
		}

		if ginkgo.Label("feature:mpijob").MatchesLabelFilter(labelFilter) {
			e2e.WaitForKubeFlowMPIOperatorAvailability(ctx, k8sWorker1Client)
			e2e.WaitForKubeFlowMPIOperatorAvailability(ctx, k8sWorker2Client)
		}

		if ginkgo.Label("feature:appwrapper").MatchesLabelFilter(labelFilter) {
			e2e.WaitForAppWrapperAvailability(ctx, k8sManagerClient)
			e2e.WaitForAppWrapperAvailability(ctx, k8sWorker1Client)
			e2e.WaitForAppWrapperAvailability(ctx, k8sWorker2Client)
		}

		if ginkgo.Label("feature:kuberay", "feature:kuberay-multikueue-autoscaling").MatchesLabelFilter(labelFilter) {
			e2e.WaitForKubeRayOperatorAvailability(ctx, k8sManagerClient)
			e2e.WaitForKubeRayOperatorAvailability(ctx, k8sWorker1Client)
			e2e.WaitForKubeRayOperatorAvailability(ctx, k8sWorker2Client)
		}

		if ginkgo.Label("feature:leaderworkerset", "feature:disaggregatedset").MatchesLabelFilter(labelFilter) {
			e2e.WaitForLeaderWorkerSetAvailability(ctx, k8sManagerClient, managerCfg)
			e2e.WaitForLeaderWorkerSetAvailability(ctx, k8sWorker1Client, worker1Cfg)
			e2e.WaitForLeaderWorkerSetAvailability(ctx, k8sWorker2Client, worker2Cfg)
		}

		if ginkgo.Label("feature:spark").MatchesLabelFilter(labelFilter) {
			e2e.WaitForSparkOperatorAvailability(ctx, k8sManagerClient)
			e2e.WaitForSparkOperatorAvailability(ctx, k8sWorker1Client)
			e2e.WaitForSparkOperatorAvailability(ctx, k8sWorker2Client)
		}

		ginkgo.GinkgoLogr.Info(
			"Kueue and all required operators are available in all the clusters",
			"waitingTime", time.Since(waitForAvailableStart),
		)

		discoveryClient, err := discovery.NewDiscoveryClientForConfig(managerCfg)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		managerK8SVersion, err = kubeversion.FetchServerVersion(discoveryClient)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	},
)

var _ = ginkgo.SynchronizedAfterSuite(
	func() {},
	func() {
		cleanupSharedMultiKueueSecrets(context.Background())
	},
)

func initClusterClients() {
	ginkgo.GinkgoHelper()
	managerClusterName = cmp.Or(os.Getenv("MANAGER_KIND_CLUSTER_NAME"), "kind-manager")
	worker1ClusterName = cmp.Or(os.Getenv("WORKER1_KIND_CLUSTER_NAME"), "kind-worker1")
	worker2ClusterName = cmp.Or(os.Getenv("WORKER2_KIND_CLUSTER_NAME"), "kind-worker2")

	var err error
	k8sManagerClient, managerCfg, err = e2e.CreateClientUsingCluster("kind-" + managerClusterName)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	k8sWorker1Client, worker1Cfg, err = e2e.CreateClientUsingCluster("kind-" + worker1ClusterName)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	k8sWorker2Client, worker2Cfg, err = e2e.CreateClientUsingCluster("kind-" + worker2ClusterName)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	managerRestClient = e2e.CreateRestClient(managerCfg)
	worker1RestClient = e2e.CreateRestClient(worker1Cfg)
	worker2RestClient = e2e.CreateRestClient(worker2Cfg)
}

func createSharedMultiKueueSecrets(ctx context.Context) {
	ginkgo.GinkgoHelper()
	var err error
	worker1KConfig, err = e2e.KubeconfigForMultiKueueSA(ctx, k8sWorker1Client, worker1Cfg, kueueNS, "mksa", worker1ClusterName, e2e.MultiKueueRulesForManager(ctx, k8sManagerClient))
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	gomega.Expect(e2e.MakeMultiKueueSecret(ctx, k8sManagerClient, kueueNS, "multikueue1", worker1KConfig)).NotTo(gomega.HaveOccurred())

	worker2KConfig, err = e2e.KubeconfigForMultiKueueSA(ctx, k8sWorker2Client, worker2Cfg, kueueNS, "mksa", worker2ClusterName, e2e.MultiKueueRulesForManager(ctx, k8sManagerClient))
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(e2e.MakeMultiKueueSecret(ctx, k8sManagerClient, kueueNS, "multikueue2", worker2KConfig)).NotTo(gomega.HaveOccurred())
}

func cleanupSharedMultiKueueSecrets(ctx context.Context) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(e2e.CleanMultiKueueSecret(ctx, k8sManagerClient, kueueNS, "multikueue1")).To(gomega.Succeed())
		g.Expect(e2e.CleanMultiKueueSecret(ctx, k8sManagerClient, kueueNS, "multikueue2")).To(gomega.Succeed())
		g.Expect(e2e.CleanKubeconfigForMultiKueueSA(ctx, k8sWorker1Client, kueueNS, "mksa")).To(gomega.Succeed())
		g.Expect(e2e.CleanKubeconfigForMultiKueueSA(ctx, k8sWorker2Client, kueueNS, "mksa")).To(gomega.Succeed())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}
