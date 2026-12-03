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

package jobframework

import (
	"context"
	"fmt"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const scaleUpBatchDelay = time.Minute

// deferScaleUp returns the active slice and a retry delay when a scale-up should
// wait. It is called when ensureOneWorkload returns nil, before reconciling the
// workload lifecycle. A nil workload leaves the normal creation path unchanged.
func (r *JobReconciler) deferScaleUp(ctx context.Context, job GenericJob) (*kueue.Workload, time.Duration, error) {
	if !features.Enabled(features.ElasticJobsViaWorkloadSlicesWithScaleUpBatching) ||
		!WorkloadSliceEnabled(job) || PrebuiltWorkloadNameFor(job.Object()) != "" {
		return nil, 0, nil
	}

	jobWithScaleUpBatching, ok := job.(JobWithScaleUpBatching)
	if !ok {
		return nil, 0, nil
	}

	batchSize, configured := jobWithScaleUpBatching.ScaleUpBatchSize()
	if !configured || batchSize <= 0 {
		return nil, 0, nil
	}

	active, err := workloadslicing.FindLatestActiveWorkload(ctx, r.client, job.Object(), job.GVK())
	if err != nil || active == nil {
		return nil, 0, err
	}

	requeueAfter := scaleUpRequeueAfter(active, r.clock.Now())
	if requeueAfter == 0 {
		return nil, 0, nil
	}

	podSets, err := JobPodSets(ctx, job, r.client)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to retrieve pod sets from job: %w", err)
	}

	// A partially admitted slice can already request more than it was granted.
	// Measure the remaining scale-up against its grant, not its requested count.
	if !isSmallScaleUp(workload.ExtractPodSetCounts(podSets), workload.ExtractGrantedPodSetCounts(active), batchSize) {
		return nil, 0, nil
	}

	// ensureOneWorkload skipped this sync when it returned no workload.
	if err := UpdateWaitForPodsReady(ctx, r.client, r.record, job.Object(), active); err != nil {
		return nil, 0, err
	}
	return active, requeueAfter, nil
}

func isSmallScaleUp(desired, granted workload.PodSetsCounts, batchSize int32) bool {
	if !desired.HasSamePodSetKeys(granted) {
		return false
	}
	hasScaleUp := false
	for name, count := range desired {
		if count <= granted[name] {
			continue
		}
		hasScaleUp = true
		if count-granted[name] >= batchSize {
			return false
		}
	}
	return hasScaleUp
}

// scaleUpRequeueAfter returns the remaining batch delay measured from the
// active Workload's latest quota reservation.
func scaleUpRequeueAfter(active *kueue.Workload, now time.Time) time.Duration {
	condition := apimeta.FindStatusCondition(active.Status.Conditions, kueue.WorkloadQuotaReserved)
	if condition == nil || condition.Status != metav1.ConditionTrue || condition.LastTransitionTime.IsZero() {
		return 0
	}
	return max(condition.LastTransitionTime.Add(scaleUpBatchDelay).Sub(now), 0)
}
