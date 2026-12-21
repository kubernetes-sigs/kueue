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

package taints

import (
	corev1 "k8s.io/api/core/v1"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/klog/v2"
)

// TaintKeyExists checks if the given taint key exists in list of taints. Returns true if exists false otherwise.
func TaintKeyExists(taints []corev1.Taint, taintKeyToMatch string) bool {
	for _, taint := range taints {
		if taint.Key == taintKeyToMatch {
			return true
		}
	}
	return false
}

// IsSchedulingTaint checks if the taint effect is NoSchedule or NoExecute.
func IsSchedulingTaint(t *corev1.Taint) bool {
	return t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute
}

// FindUntoleratedSchedulingTaint returns a pointer to the first untolerated
// scheduling taint (NoSchedule or NoExecute) in taints, or nil if all
// scheduling taints are tolerated. Unlike corev1helpers.FindMatchingUntoleratedTaint,
// it filters inline without allocating a filtered taint slice.
func FindUntoleratedSchedulingTaint(logger klog.Logger, taints []corev1.Taint, tolerations []corev1.Toleration, enableComparisonOperators bool) *corev1.Taint {
	for i := range taints {
		if !IsSchedulingTaint(&taints[i]) {
			continue
		}
		if !corev1helpers.TolerationsTolerateTaint(logger, tolerations, &taints[i], enableComparisonOperators) {
			return &taints[i]
		}
	}
	return nil
}
