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
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"sigs.k8s.io/kueue/test/integration/framework"
)

var _ = ginkgo.Describe("MultiKueue cluster teardown", func() {
	ginkgo.It("Should tear down zero-value and partially initialized clusters without panicking", func() {
		var nilCluster *cluster
		gomega.Expect(nilCluster.stopAndTeardown).NotTo(gomega.Panic())

		var zero cluster
		gomega.Expect(zero.stopAndTeardown).NotTo(gomega.Panic())

		partial := cluster{fwk: &framework.Framework{}}
		gomega.Expect(partial.stopAndTeardown).NotTo(gomega.Panic())
	})
})
