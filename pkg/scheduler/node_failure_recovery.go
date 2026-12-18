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
	"context"
	"time"

	"github.com/go-logr/logr"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/nodefailurerecovery"
)

const nodeFailureQuotaRetryInterval = 5 * time.Second

func (s *Scheduler) waitForNodeFailureQuota(ctx context.Context, log logr.Logger, e *entry) bool {
	recovery := e.Obj.Status.NodeFailureRecovery
	if recovery == nil || !features.Enabled(features.NonTASNodeFailureRecovery) {
		return false
	}
	now := s.clock.Now()
	if !now.Before(recovery.RecoveryDeadline.Time) {
		return false
	}
	confirmed, err := nodefailurerecovery.Confirmed(ctx, s.nodeFailureRecoveryAPIReader,
		e.clusterQueueSnapshot.LocalCapacityObservation, recovery, recovery.RecoveryDeadline.Sub(now))
	if err != nil {
		log.V(3).Info("Could not confirm effective quota after node failure", "error", err)
	}
	now = s.clock.Now()
	if confirmed || !now.Before(recovery.RecoveryDeadline.Time) {
		return false
	}
	e.inadmissibleMsg = "Waiting for effective quota that reflects the failed node"
	e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonPendingEvaluation
	retryAt := now.Add(nodeFailureQuotaRetryInterval)
	if recovery.RecoveryDeadline.Time.Before(retryAt) {
		retryAt = recovery.RecoveryDeadline.Time
	}
	e.retryAt = &retryAt
	return true
}
