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

package scheduler

import (
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	queueafs "sigs.k8s.io/kueue/pkg/cache/queue/afs"
	"sigs.k8s.io/kueue/pkg/features"
)

// AfsAccountedUsage keeps the live usage AFS decays towards aligned with the
// entry-penalty anchor: both move to quota reservation only for ClusterQueues
// that admit on usage. Sampling behind the anchor would let a Workload's cost
// decay away while it still holds quota.
//
// It takes the cache and LocalQueue read locks, so callers must hold neither.
func (c *Cache) AfsAccountedUsage(cqName kueue.ClusterQueueReference, lq *LocalQueue) queueafs.Usage {
	if features.Enabled(features.AdmissionFairSharingAnchorAtQuotaReservation) &&
		c.ClusterQueueUsesAdmissionFairSharing(cqName) {
		return lq.ReservedUsage()
	}
	return lq.AdmittedUsage()
}
