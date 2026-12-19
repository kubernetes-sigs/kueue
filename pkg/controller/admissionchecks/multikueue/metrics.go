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
	"context"
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	mkindexer "sigs.k8s.io/kueue/pkg/controller/admissionchecks/multikueue/indexer"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
)

// reportWorkerClusterStatuses refreshes the metrics from current references.
func (a *ACReconciler) reportWorkerClusterStatuses(ctx context.Context) error {
	a.metricsMu.Lock()
	defer a.metricsMu.Unlock()

	queuesByCheck, err := a.clusterQueuesByAdmissionCheck(ctx)
	if err != nil {
		return err
	}
	snapshot, err := a.workerClusterStatusSnapshot(ctx, queuesByCheck)
	if err != nil {
		return err
	}
	// A failed read above leaves the last complete snapshot in place.
	metrics.ReportMultiKueueClusterStatuses(snapshot, a.roleTracker)
	return nil
}

// clusterQueuesByAdmissionCheck groups queues by the MultiKueue admission check they reference.
func (a *ACReconciler) clusterQueuesByAdmissionCheck(ctx context.Context) (map[kueue.AdmissionCheckReference][]kueue.ClusterQueueReference, error) {
	queues := &kueue.ClusterQueueList{}
	if err := a.client.List(ctx, queues); err != nil {
		return nil, err
	}
	checks := &kueue.AdmissionCheckList{}
	if err := a.client.List(ctx, checks, client.MatchingFields{mkindexer.AdmissionCheckControllerNameKey: kueue.MultiKueueControllerName}); err != nil {
		return nil, err
	}
	checksByName := sets.New[kueue.AdmissionCheckReference]()
	for _, check := range checks.Items {
		checksByName.Insert(kueue.AdmissionCheckReference(check.Name))
	}
	queuesByCheck := make(map[kueue.AdmissionCheckReference][]kueue.ClusterQueueReference)
	for i := range queues.Items {
		queue := &queues.Items[i]
		if name, found := firstMultiKueueCheck(queue.Spec.AdmissionChecksStrategy, checksByName); found {
			queuesByCheck[name] = append(queuesByCheck[name], kueue.ClusterQueueReference(queue.Name))
		}
	}
	return queuesByCheck, nil
}

func firstMultiKueueCheck(
	strategy *kueue.AdmissionChecksStrategy,
	checks sets.Set[kueue.AdmissionCheckReference],
) (kueue.AdmissionCheckReference, bool) {
	if strategy == nil {
		return "", false
	}
	for _, rule := range strategy.AdmissionChecks {
		if checks.Has(rule.Name) {
			return rule.Name, true
		}
	}
	return "", false
}

// workerClusterStatusSnapshot resolves each queue's workers and their current Active conditions.
func (a *ACReconciler) workerClusterStatusSnapshot(
	ctx context.Context,
	queuesByCheck map[kueue.AdmissionCheckReference][]kueue.ClusterQueueReference,
) (map[kueue.ClusterQueueReference]map[string]metav1.ConditionStatus, error) {
	snapshot := make(map[kueue.ClusterQueueReference]map[string]metav1.ConditionStatus)
	// A worker shared by several checks is read only once; nil denotes a missing object.
	workers := make(map[string]*metav1.ConditionStatus)
	for checkName, queueNames := range queuesByCheck {
		clusterNames, err := admissioncheck.GetRemoteClusters(ctx, a.helper, checkName)
		if apierrors.IsNotFound(err) || errors.Is(err, admissioncheck.ErrNilParametersRef) ||
			errors.Is(err, admissioncheck.ErrBadParametersRef) || errors.Is(err, admissioncheck.ErrNoActiveClusters) {
			continue
		}
		if err != nil {
			return nil, err
		}
		statuses, err := a.workerStatusesForCheck(ctx, clusterNames, workers)
		if err != nil {
			return nil, err
		}
		for _, name := range queueNames {
			snapshot[name] = statuses
		}
	}
	return snapshot, nil
}

// workerStatusesForCheck collects the workers for one check, reusing reads across checks.
func (a *ACReconciler) workerStatusesForCheck(
	ctx context.Context,
	names []string,
	cache map[string]*metav1.ConditionStatus,
) (map[string]metav1.ConditionStatus, error) {
	statuses := make(map[string]metav1.ConditionStatus, len(names))
	for _, name := range names {
		status, found := cache[name]
		if !found {
			var err error
			status, err = a.readWorkerStatus(ctx, name)
			if err != nil {
				return nil, err
			}
			cache[name] = status
		}
		if status != nil {
			statuses[name] = *status
		}
	}
	return statuses, nil
}

// readWorkerStatus returns nil for a missing worker and Unknown for a missing Active condition.
func (a *ACReconciler) readWorkerStatus(ctx context.Context, name string) (*metav1.ConditionStatus, error) {
	cluster := &kueue.MultiKueueCluster{}
	if err := a.client.Get(ctx, types.NamespacedName{Name: name}, cluster); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	condition := apimeta.FindStatusCondition(cluster.Status.Conditions, kueue.MultiKueueClusterActive)
	if condition == nil {
		return new(metav1.ConditionUnknown), nil
	}
	return new(condition.Status), nil
}
