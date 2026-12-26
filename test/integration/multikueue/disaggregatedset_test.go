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

package multikueue

import (
	"context"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/multikueue"
	workloaddisaggregatedset "sigs.k8s.io/kueue/pkg/controller/jobs/disaggregatedset"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingds "sigs.k8s.io/kueue/pkg/util/testingjobs/disaggregatedset"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("MultiKueue DisaggregatedSet", ginkgo.Label("area:multikueue", "feature:multikueue"), ginkgo.Ordered, ginkgo.ContinueOnFailure, func() {
	var f *multiKueueFixture

	ginkgo.BeforeAll(func() {
		managerTestCluster.fwk.StartManagerForSpec(managerTestCluster.ctx, managerTestCluster.cfg, func(ctx context.Context, mgr manager.Manager) {
			enabledIntegrations := defaultEnabledIntegrations.Union(sets.New(workloaddisaggregatedset.FrameworkName))
			// A long worker lost timeout keeps the periodic requeue from syncing the
			// DisaggregatedSet, so that the tests rely on the watch of the local one.
			managerAndMultiKueueSetup(ctx, mgr, 2*time.Second, enabledIntegrations, config.MultiKueueDispatcherModeAllAtOnce,
				multikueue.WithWorkerLostTimeout(time.Minute))
		})
	})

	ginkgo.BeforeEach(func() {
		f = setupMultiKueueFixture()
	})

	ginkgo.AfterEach(func() {
		f.teardown()
	})

	sliceKey := func(ds *disaggregatedsetv1.DisaggregatedSet, slice int32) types.NamespacedName {
		return types.NamespacedName{Name: workloaddisaggregatedset.GetWorkloadName(ds.UID, ds.Name, slice), Namespace: ds.Namespace}
	}

	admission := func() *utiltestingapi.AdmissionWrapper {
		return utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
			utiltestingapi.MakePodSetAssignment("prefill").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
			utiltestingapi.MakePodSetAssignment("decode").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
		)
	}

	// admitSliceOnWorker2 admits a slice after another one was admitted on worker2.
	admitSliceOnWorker2 := func(key types.NamespacedName) {
		ginkgo.GinkgoHelper()
		integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, key, admission().Obj())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, key, &kueue.Workload{})).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, key, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
		integration.SetQuotaReservation(worker2TestCluster.ctx, worker2TestCluster.client, key, admission().Obj())
		behavioral.ExpectAdmissionCheckStateWithMessage(
			managerTestCluster.ctx, managerTestCluster.client, key,
			f.multiKueueAC.Name,
			kueue.CheckStateReady,
			`The workload was admitted on "worker2"`,
		)
	}

	// admitTwoSlicesOnWorker2 creates a DisaggregatedSet with two slices and
	// admits both on worker2, starting with the given slice. It returns the
	// manager and the remote objects.
	admitTwoSlicesOnWorker2 := func(first int32) (*disaggregatedsetv1.DisaggregatedSet, *disaggregatedsetv1.DisaggregatedSet) {
		ginkgo.GinkgoHelper()
		ds := testingds.MakeDisaggregatedSet("ds", f.managerNs.Name).
			Queue(f.managerLq.Name).
			Slices(2).
			Roles(
				testingds.MakeRole("prefill").Request(corev1.ResourceCPU, "1"),
				testingds.MakeRole("decode").Request(corev1.ResourceCPU, "1"),
			).
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, ds)

		admitWorkloadAndCheckWorkerCopies(f.multiKueueAC.Name, sliceKey(ds, first), admission())
		ginkgo.By("admitting the other slice on the same worker", func() {
			admitSliceOnWorker2(sliceKey(ds, 1-first))
		})

		remoteDS := &disaggregatedsetv1.DisaggregatedSet{}
		ginkgo.By("checking the DisaggregatedSet is created on worker2 only", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(ds), remoteDS)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(ds), &disaggregatedsetv1.DisaggregatedSet{})).
				To(utiltesting.BeNotFoundError())
		})
		return ds, remoteDS
	}

	expectRemoteSlices := func(remoteDS *disaggregatedsetv1.DisaggregatedSet, slices int32) {
		ginkgo.GinkgoHelper()
		gomega.Eventually(func(g gomega.Gomega) {
			got := &disaggregatedsetv1.DisaggregatedSet{}
			g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(remoteDS), got)).To(gomega.Succeed())
			g.Expect(got.UID).To(gomega.Equal(remoteDS.UID))
			g.Expect(got.Spec.Slices).To(gomega.Equal(new(slices)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	}

	expectRemoteDeleted := func(remoteDS *disaggregatedsetv1.DisaggregatedSet) {
		ginkgo.GinkgoHelper()
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(remoteDS), &disaggregatedsetv1.DisaggregatedSet{})).
				To(utiltesting.BeNotFoundError())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	}

	updateDS := func(ds *disaggregatedsetv1.DisaggregatedSet, mutate func(*disaggregatedsetv1.DisaggregatedSet)) {
		ginkgo.GinkgoHelper()
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(ds), ds)).To(gomega.Succeed())
			mutate(ds)
			g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, ds)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	}

	ginkgo.It("Should keep the remote DisaggregatedSet until its last slice is evicted", func() {
		ds, remoteDS := admitTwoSlicesOnWorker2(0)

		ginkgo.By("evicting the first slice, only its remote workload is deleted", func() {
			evictWorkload(sliceKey(ds, 0))
			waitForRemoteWorkloadToBeDeleted(worker2TestCluster.ctx, worker2TestCluster.client, sliceKey(ds, 0), "worker2", behavioral.Timeout)
			gomega.Consistently(func(g gomega.Gomega) {
				got := &disaggregatedsetv1.DisaggregatedSet{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(ds), got)).To(gomega.Succeed())
				g.Expect(got.UID).To(gomega.Equal(remoteDS.UID))
				g.Expect(got.DeletionTimestamp.IsZero()).To(gomega.BeTrue())
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, sliceKey(ds, 1), &kueue.Workload{})).To(gomega.Succeed())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("evicting the last slice, the DisaggregatedSet is deleted from worker2", func() {
			evictWorkload(sliceKey(ds, 1))
			waitForRemoteWorkloadToBeDeleted(worker2TestCluster.ctx, worker2TestCluster.client, sliceKey(ds, 1), "worker2", behavioral.Timeout)
			expectRemoteDeleted(remoteDS)
		})
	})

	ginkgo.It("Should let a slice select the worker while a slice with a lower index has no quota", func() {
		admitTwoSlicesOnWorker2(1)
	})

	ginkgo.It("Should delete the remote DisaggregatedSet after reconnect when it was deleted on the manager", func() {
		ds, remoteDS := admitTwoSlicesOnWorker2(0)

		restoreConnectionToWorker2 := behavioral.BreakConnection(managerTestCluster.ctx, managerTestCluster.client, f.workerCluster2, managersConfigNamespace.Name)

		ginkgo.By("deleting the DisaggregatedSet and its workloads on the manager", func() {
			behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, ds, true)
			for slice := range int32(2) {
				// The test environment has no garbage collector for the owned workloads.
				wl := utiltestingapi.MakeWorkload(sliceKey(ds, slice).Name, ds.Namespace).Obj()
				behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, wl, true)
			}
			gomega.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(ds), remoteDS)).To(gomega.Succeed())
		})

		restoreConnectionToWorker2()

		ginkgo.By("checking the garbage collector deletes the remote objects", func() {
			for slice := range int32(2) {
				waitForRemoteWorkloadToBeDeleted(worker2TestCluster.ctx, worker2TestCluster.client, sliceKey(ds, slice), "worker2", behavioral.MediumTimeout)
			}
			expectRemoteDeleted(remoteDS)
		})
	})

	ginkgo.It("Should scale the slices of the remote DisaggregatedSet", func() {
		ds, remoteDS := admitTwoSlicesOnWorker2(0)

		ginkgo.By("removing a slice", func() {
			updateDS(ds, func(ds *disaggregatedsetv1.DisaggregatedSet) { ds.Spec.Slices = new(int32(1)) })
			waitForRemoteWorkloadToBeDeleted(worker2TestCluster.ctx, worker2TestCluster.client, sliceKey(ds, 1), "worker2", behavioral.Timeout)
			expectRemoteSlices(remoteDS, 1)
		})

		ginkgo.By("adding two slices, which follow the running one to worker2", func() {
			updateDS(ds, func(ds *disaggregatedsetv1.DisaggregatedSet) { ds.Spec.Slices = new(int32(3)) })
			admitSliceOnWorker2(sliceKey(ds, 1))
			admitSliceOnWorker2(sliceKey(ds, 2))
			expectRemoteSlices(remoteDS, 3)
		})

		ginkgo.By("scaling every role to zero, the DisaggregatedSet is deleted from worker2", func() {
			updateDS(ds, func(ds *disaggregatedsetv1.DisaggregatedSet) {
				for i := range ds.Spec.Roles {
					ds.Spec.Roles[i].Spec.Replicas = new(int32(0))
				}
			})
			expectRemoteDeleted(remoteDS)
		})
	})

	ginkgo.It("Should copy a changed template to the remote DisaggregatedSet", func() {
		ds, remoteDS := admitTwoSlicesOnWorker2(0)

		updateDS(ds, func(ds *disaggregatedsetv1.DisaggregatedSet) {
			ds.Spec.Roles[0].Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Image = "new-image"
		})
		gomega.Eventually(func(g gomega.Gomega) {
			got := &disaggregatedsetv1.DisaggregatedSet{}
			g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(ds), got)).To(gomega.Succeed())
			g.Expect(got.UID).To(gomega.Equal(remoteDS.UID))
			g.Expect(got.Spec.Roles[0].Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Image).To(gomega.Equal("new-image"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
})
