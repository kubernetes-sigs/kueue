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

package tas

import (
	corev1 "k8s.io/api/core/v1"
)

// NodeHostname returns the value that identifies the node in a hostname-level
// topology domain: its kubernetes.io/hostname label, which can differ from the
// Node name, or the Node name when the label is missing.
func NodeHostname(node *corev1.Node) string {
	if hostname := node.Labels[corev1.LabelHostname]; hostname != "" {
		return hostname
	}
	return node.Name
}

// PodNodeSelectorHostname returns the kubernetes.io/hostname value from the
// nodeSelector of the Pod, or an empty string when there is none. TAS sets
// this value when it assigns the Pod to a node.
func PodNodeSelectorHostname(pod *corev1.Pod) string {
	return pod.Spec.NodeSelector[corev1.LabelHostname]
}

// NodeMatchesFlavor checks if a node's labels match the required labels
// and contains all required topology levels. Returns true if matches.
// A required label matches only when the node has it, even if the required value is empty.
func NodeMatchesFlavor(nodeLabels map[string]string, requiredLabels map[string]string, requiredLevels []string) bool {
	for k, v := range requiredLabels {
		if val, ok := nodeLabels[k]; !ok || val != v {
			return false
		}
	}
	for _, level := range requiredLevels {
		if _, ok := nodeLabels[level]; !ok {
			return false
		}
	}
	return true
}
