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

package nodefailurerecovery

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
)

// Confirmed checks if this effective quota was computed after the specific
// failure. The API reader must issue an exact Node LIST to the API server.
func Confirmed(ctx context.Context, reader client.Reader, obs *kueue.LocalCapacityObservation, recovery *kueue.NodeFailureRecoveryStatus) (bool, error) {
	if reader == nil || obs == nil || obs.NodeListResourceVersion == "" {
		return false, nil
	}
	var nodes corev1.NodeList
	if err := reader.List(ctx, &nodes, client.MatchingFields{"metadata.name": recovery.NodeName}, &client.ListOptions{
		Raw: &metav1.ListOptions{
			ResourceVersion:      obs.NodeListResourceVersion,
			ResourceVersionMatch: metav1.ResourceVersionMatchExact,
		},
	}); err != nil {
		return false, err
	}
	if nodes.ResourceVersion != obs.NodeListResourceVersion || len(nodes.Items) != 1 {
		return false, nil
	}
	node := &nodes.Items[0]
	// A missing node or different UID may describe a snapshot taken before
	// the failed node was created. Only the recorded Ready transition proves
	// that this capacity observation included the failure.
	if string(node.UID) != recovery.NodeUID {
		return false, nil
	}
	ready := utiltas.GetNodeCondition(node, corev1.NodeReady)
	return ready != nil && (ready.Status == corev1.ConditionFalse || ready.Status == corev1.ConditionUnknown) &&
		ready.LastTransitionTime.Equal(&recovery.FailedSince), nil
}
