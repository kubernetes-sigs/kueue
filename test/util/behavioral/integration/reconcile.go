// Copyright The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package integration

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	controllermetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"sigs.k8s.io/kueue/test/util/behavioral"
)

// SuccessfulReconciles returns the current value of
// controller_runtime_reconcile_total{controller=controllerName, result="success"}.
func SuccessfulReconciles(controllerName string) float64 {
	ginkgo.GinkgoHelper()
	families, err := controllermetrics.Registry.Gather()
	gomega.Expect(err).Should(gomega.Succeed())
	for _, family := range families {
		if family.GetName() != "controller_runtime_reconcile_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			var controller, result string
			for _, label := range metric.GetLabel() {
				switch label.GetName() {
				case "controller":
					controller = label.GetValue()
				case "result":
					result = label.GetValue()
				}
			}
			if controller == controllerName && result == "success" {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// ExpectSuccessfulReconcile waits until SuccessfulReconciles(controllerName)
// increments above before.
func ExpectSuccessfulReconcile(controllerName string, before float64) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(SuccessfulReconciles(controllerName)).Should(gomega.BeNumerically(">", before))
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}
