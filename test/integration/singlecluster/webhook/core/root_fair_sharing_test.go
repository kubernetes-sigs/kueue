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

package core

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("Cohort root Fair Sharing schema", ginkgo.Label("feature:fairsharing"), func() {
	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.RootCohortFairSharing, true)
		fwk.StartManagerForSpec(ctx, cfg, managerSetup)
	})

	ginkgo.DescribeTable("should enforce root-only placement on create", func(cohort *kueue.Cohort, matcher types.GomegaMatcher) {
		err := k8sClient.Create(ctx, cohort)
		if err == nil {
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohort, true)
			})
		}
		gomega.Expect(err).To(matcher)
	},
		ginkgo.Entry("an Enabled root is valid", utiltestingapi.MakeCohort("placement").FairSharingEnabled(true).Obj(), gomega.Succeed()),
		ginkgo.Entry("a Disabled root is valid", utiltestingapi.MakeCohort("placement").FairSharingEnabled(false).Obj(), gomega.Succeed()),
		ginkgo.Entry("an unknown mode is invalid", utiltestingapi.MakeCohort("placement").FairSharingMode("Unknown").Obj(), utiltesting.BeInvalidError()),
		ginkgo.Entry("an inheriting child is valid", utiltestingapi.MakeCohort("placement").Parent("parent").Obj(), gomega.Succeed()),
		ginkgo.Entry("a child with only a fair-sharing weight is valid", utiltestingapi.MakeCohort("placement").Parent("parent").FairWeight(resource.MustParse("2")).Obj(), gomega.Succeed()),
		ginkgo.Entry("a child cannot enable Fair Sharing", utiltestingapi.MakeCohort("placement").Parent("parent").FairSharingEnabled(true).Obj(), utiltesting.BeInvalidError()),
		ginkgo.Entry("a child cannot disable Fair Sharing", utiltestingapi.MakeCohort("placement").Parent("parent").FairSharingEnabled(false).Obj(), utiltesting.BeInvalidError()),
	)

	ginkgo.DescribeTable("should enforce root-only placement on update", func(cohort, updated *kueue.Cohort, matcher types.GomegaMatcher) {
		behavioral.MustCreate(ctx, k8sClient, cohort)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohort, true)
		})
		before := cohort.DeepCopy()
		cohort.Spec = updated.Spec
		gomega.Expect(k8sClient.Patch(ctx, cohort, client.MergeFrom(before))).To(matcher)
	},
		ginkgo.Entry("changing a root to an unknown mode is invalid",
			utiltestingapi.MakeCohort("placement").FairSharingEnabled(true).Obj(),
			utiltestingapi.MakeCohort("placement").FairSharingMode("Unknown").Obj(),
			utiltesting.BeInvalidError()),
		ginkgo.Entry("moving a configured root is invalid",
			utiltestingapi.MakeCohort("placement").FairSharingEnabled(true).Obj(),
			utiltestingapi.MakeCohort("placement").Parent("parent").FairSharingEnabled(true).Obj(),
			utiltesting.BeInvalidError()),
		ginkgo.Entry("removing the override while moving is valid",
			utiltestingapi.MakeCohort("placement").FairSharingEnabled(true).Obj(),
			utiltestingapi.MakeCohort("placement").Parent("parent").Obj(),
			gomega.Succeed()),
		ginkgo.Entry("adding an override to a child is invalid",
			utiltestingapi.MakeCohort("placement").Parent("parent").Obj(),
			utiltestingapi.MakeCohort("placement").Parent("parent").FairSharingEnabled(false).Obj(),
			utiltesting.BeInvalidError()),
		ginkgo.Entry("detaching a child while enabling Fair Sharing is valid",
			utiltestingapi.MakeCohort("placement").Parent("parent").Obj(),
			utiltestingapi.MakeCohort("placement").FairSharingEnabled(true).Obj(),
			gomega.Succeed()),
	)
})
