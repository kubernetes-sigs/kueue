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

package handlers

import (
	"cmp"
	"errors"
	"net/url"
	"slices"
	"strings"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

type workloadFilters struct {
	search, status, localQueue, clusterQueue string
	preemptedOnly                            bool
}

type workloadFilterOptions struct {
	LocalQueues   []string `json:"localQueues"`
	ClusterQueues []string `json:"clusterQueues"`
}

func parseWorkloadFilters(query url.Values) (workloadFilters, error) {
	f := workloadFilters{
		search:        strings.ToLower(strings.TrimSpace(query.Get("search"))),
		status:        query.Get("status"),
		localQueue:    query.Get("localQueue"),
		clusterQueue:  query.Get("clusterQueue"),
		preemptedOnly: query.Get("preempted") == "true",
	}
	switch f.status {
	case "", "Pending", kueue.WorkloadQuotaReserved, kueue.WorkloadAdmitted, kueue.WorkloadFinished:
	default:
		return workloadFilters{}, errors.New("status must be Pending, QuotaReserved, Admitted, or Finished")
	}
	switch query.Get("preempted") {
	case "", "true", "false":
	default:
		return workloadFilters{}, errors.New("preempted must be true or false")
	}
	return f, nil
}

func (f workloadFilters) matches(w *kueue.Workload, clusterQueue string) bool {
	if f.localQueue != "" && f.localQueue != string(w.Spec.QueueName) ||
		f.clusterQueue != "" && f.clusterQueue != clusterQueue ||
		f.preemptedOnly && !apimeta.IsStatusConditionTrue(w.Status.Conditions, kueue.WorkloadPreempted) {
		return false
	}
	if f.status != "" {
		// Same precedence as kueuectl's STATUS column.
		status := "Pending"
		for _, t := range []string{kueue.WorkloadFinished, kueue.WorkloadAdmitted, kueue.WorkloadQuotaReserved} {
			if apimeta.IsStatusConditionTrue(w.Status.Conditions, t) {
				status = t
				break
			}
		}
		if f.status != status {
			return false
		}
	}
	if f.search == "" || strings.Contains(w.Name, f.search) {
		return true
	}
	return slices.ContainsFunc(w.OwnerReferences, func(owner metav1.OwnerReference) bool {
		return strings.Contains(strings.ToLower(owner.Kind+"/"+owner.Name), f.search)
	})
}

// Collect choices across the namespace scope, before filtering or pagination.
// Keep all Workloads in items: the UID lookup still needs off-page preemptors.
func filterDashboardWorkloads(items []kueue.Workload, f workloadFilters) ([]kueue.Workload, workloadFilterOptions) {
	localQueues, clusterQueues := sets.New[string](), sets.New[string]()
	matched := 0
	for i := range items {
		w := &items[i]
		if w.Spec.QueueName != "" {
			localQueues.Insert(string(w.Spec.QueueName))
		}
		clusterQueue := ""
		if w.Status.Admission != nil {
			clusterQueue = string(w.Status.Admission.ClusterQueue)
			if clusterQueue != "" {
				clusterQueues.Insert(clusterQueue)
			}
		}
		if f.matches(w, clusterQueue) {
			if i != matched {
				items[matched], items[i] = items[i], items[matched]
			}
			matched++
		}
	}
	rows := items[:matched]
	slices.SortFunc(rows, func(a, b kueue.Workload) int {
		return cmp.Or(
			b.CreationTimestamp.Compare(a.CreationTimestamp.Time),
			cmp.Compare(a.Namespace, b.Namespace),
			cmp.Compare(a.Name, b.Name),
		)
	})
	return rows, workloadFilterOptions{LocalQueues: sets.List(localQueues), ClusterQueues: sets.List(clusterQueues)}
}
