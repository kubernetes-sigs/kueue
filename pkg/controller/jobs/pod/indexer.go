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

package pod

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
)

const (
	PodGroupNameCacheKey = "PodGroupNameCacheKey"
)

func IndexPodGroupName(o client.Object) []string {
	pod, ok := o.(*corev1.Pod)
	if !ok {
		return nil
	}

	if groupName := utilpod.GetPodGroupName(pod); groupName != "" {
		return []string{groupName}
	}
	return nil
}

// IndexReplicaSetControllerUID indexes ReplicaSets by the UID of their
// controlling owner, so the ReplicaSets of one Deployment can be listed with
// a field selector instead of scanning the namespace.
func IndexReplicaSetControllerUID(o client.Object) []string {
	rs, ok := o.(*appsv1.ReplicaSet)
	if !ok {
		return nil
	}
	owner := metav1.GetControllerOf(rs)
	if owner == nil {
		return nil
	}
	return []string{string(owner.UID)}
}
