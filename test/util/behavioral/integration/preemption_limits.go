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

package integration

import (
	"context"

	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

func CreatePreemptionLimitAndWaitForSync(ctx context.Context, k8sClient client.Client, limit *kueuealpha.PreemptionLimit) {
	ginkgo.GinkgoHelper()
	behavioral.MustCreate(ctx, k8sClient, limit)
	var got kueuealpha.PreemptionLimit
	gomega.Eventually(func(g gomega.Gomega) {
		got = kueuealpha.PreemptionLimit{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(limit), &got)).To(gomega.Succeed())
		g.Expect(got.Status.Window).NotTo(gomega.BeNil())
		g.Expect(got.Status.Window.LastUpdateTime.IsZero()).To(gomega.BeFalse())
	}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed(), behavioral.AssertMsg("PreemptionLimit status did not sync", &got))
}

func UpdatePreemptionLimit(ctx context.Context, k8sClient client.Client, limit *kueuealpha.PreemptionLimit, mutate func(*kueuealpha.PreemptionLimit)) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(limit), limit)).To(gomega.Succeed())
		mutate(limit)
		err := k8sClient.Update(ctx, limit)
		if err != nil && !apierrors.IsConflict(err) {
			gomega.StopTrying("failed to update PreemptionLimit").Wrap(err).Now()
		}
		g.Expect(err).To(gomega.Succeed())
	}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed(), behavioral.AssertMsg("Failed to update PreemptionLimit", limit))
}

func ExpectWorkloadsNotEvictedConsistently(ctx context.Context, k8sClient client.Client, wls ...*kueue.Workload) {
	ginkgo.GinkgoHelper()
	wlObjects := make([]*kueue.Workload, len(wls))
	gomega.Consistently(func(g gomega.Gomega) {
		for i, wl := range wls {
			got := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), got)).To(gomega.Succeed())
			wlObjects[i] = got
			g.Expect(got.Status.Admission).NotTo(gomega.BeNil())
			g.Expect(apimeta.IsStatusConditionTrue(got.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
		}
	}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed(), behavioral.AssertMsg("Workload was unexpectedly evicted", wlObjects...))
}

func ExpectPreemptionLimitCounts(ctx context.Context, k8sClient client.Client, limit *kueuealpha.PreemptionLimit, want []kueuealpha.PreemptionLimitTopAggregatedCount) {
	ginkgo.GinkgoHelper()
	var got kueuealpha.PreemptionLimit
	gomega.Eventually(func(g gomega.Gomega) {
		got = kueuealpha.PreemptionLimit{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(limit), &got)).To(gomega.Succeed())
		g.Expect(got.Status.Window).NotTo(gomega.BeNil())
		g.Expect(got.Status.Window.LastUpdateTime.IsZero()).To(gomega.BeFalse())
		g.Expect(got.Status.Window.TopAggregatedCounts).To(gomega.BeComparableTo(want, cmpopts.EquateEmpty()))
	}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed(), behavioral.AssertMsg("PreemptionLimit counts did not match expected", &got))
}
