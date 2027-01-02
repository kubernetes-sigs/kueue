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
	"context"
	"fmt"
	"log/slog"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"kueueviz/middleware"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

// CohortsWebSocketHandler streams all cohorts.
// The ClusterQueue informer follows cluster-wide watch permission.
func (h *Handlers) CohortsWebSocketHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		identity, _ := middleware.IdentityFromContext(c)
		gvks := h.gvksWithAuthorizedSecondaryWatches(c, identity, []schema.GroupVersionKind{CohortsGVK()},
			secondaryWatch{gvk: ClusterQueuesGVK(), gvr: ClusterQueuesGVR()},
		)
		h.GenericWebSocketHandler(func(ctx context.Context) (any, error) {
			return h.fetchCohorts(ctx, identity)
		}, gvks...)(c)
	}
}

// CohortDetailsWebSocketHandler streams details for a specific cohort.
// The ClusterQueue informer follows cluster-wide watch permission.
func (h *Handlers) CohortDetailsWebSocketHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		cohortName := c.Param("cohort_name")
		identity, _ := middleware.IdentityFromContext(c)
		gvks := h.gvksWithAuthorizedSecondaryWatches(c, identity, []schema.GroupVersionKind{CohortsGVK()},
			secondaryWatch{gvk: ClusterQueuesGVK(), gvr: ClusterQueuesGVR()},
		)

		h.GenericWebSocketHandler(func(ctx context.Context) (any, error) {
			return h.fetchCohortDetails(ctx, cohortName, identity)
		}, gvks...)(c)
	}
}

// Fetch all cohorts
func (h *Handlers) fetchCohorts(ctx context.Context, identity middleware.Identity) (any, error) {
	// Fetch all Cohort CRD objects directly
	cohortList := &kueue.CohortList{}
	if err := h.client.List(ctx, cohortList); err != nil {
		return nil, fmt.Errorf("error fetching cohorts: %w", err)
	}

	hasClusterQueuesAccess := true
	if h.authorizer != nil {
		allowed, err := h.authorizer.Authorize(ctx, identity, middleware.ResourceAccess("list", ClusterQueuesGVR(), "", ""))
		if err != nil || !allowed {
			hasClusterQueuesAccess = false
		}
	}

	// Build a map of cohort name to ClusterQueues
	cohortQueues := make(map[string][]map[string]any)
	if hasClusterQueuesAccess {
		// Fetch all ClusterQueues to map them to cohorts
		cql := &kueue.ClusterQueueList{}
		if err := h.client.List(ctx, cql); err != nil {
			slog.Warn("Error fetching cluster queues for cohorts", "error", err)
		}

		for _, cq := range cql.Items {
			cohortName := string(cq.Spec.CohortName)
			if cohortName == "" {
				continue
			}
			cohortQueues[cohortName] = append(cohortQueues[cohortName], map[string]any{
				"name": cq.Name,
			})
		}
	}

	// Build result from Cohort CRD objects
	result := make([]map[string]any, 0)
	for _, cohort := range cohortList.Items {
		item := map[string]any{
			"name": cohort.Name,
		}
		if hasClusterQueuesAccess {
			queues := cohortQueues[cohort.Name]
			if queues == nil {
				queues = []map[string]any{}
			}
			item["clusterQueues"] = queues
		}
		if cohort.Spec.ParentName != "" {
			item["parentName"] = string(cohort.Spec.ParentName)
		}
		result = append(result, item)
	}

	// A Cohort referenced by a ClusterQueue or as a parent exists implicitly,
	// even when no Cohort object was created for it.
	for _, name := range implicitCohortNames(cohortList.Items, cohortQueues) {
		item := map[string]any{
			"name": name,
		}
		if hasClusterQueuesAccess {
			queues := cohortQueues[name]
			if queues == nil {
				queues = []map[string]any{}
			}
			item["clusterQueues"] = queues
		}
		result = append(result, item)
	}

	return result, nil
}

// implicitCohortNames returns, sorted, the Cohort names that ClusterQueues or
// Cohort parents reference but that have no Cohort object.
func implicitCohortNames(cohorts []kueue.Cohort, cohortQueues map[string][]map[string]any) []string {
	explicit := sets.New[string]()
	for _, cohort := range cohorts {
		explicit.Insert(cohort.Name)
	}
	implicit := sets.New[string]()
	for name := range cohortQueues {
		if !explicit.Has(name) {
			implicit.Insert(name)
		}
	}
	for _, cohort := range cohorts {
		if parent := string(cohort.Spec.ParentName); parent != "" && !explicit.Has(parent) {
			implicit.Insert(parent)
		}
	}
	return sets.List(implicit)
}

// isParentCohort reports whether another Cohort names cohortName as its parent.
func (h *Handlers) isParentCohort(ctx context.Context, cohortName string) (bool, error) {
	cohortList := &kueue.CohortList{}
	if err := h.client.List(ctx, cohortList); err != nil {
		return false, fmt.Errorf("error fetching cohorts: %w", err)
	}
	for _, cohort := range cohortList.Items {
		if string(cohort.Spec.ParentName) == cohortName {
			return true, nil
		}
	}
	return false, nil
}

// Fetch details for a specific cohort
func (h *Handlers) fetchCohortDetails(ctx context.Context, cohortName string, identity middleware.Identity) (map[string]any, error) {
	// Fetch the specific Cohort CRD
	cohort := &kueue.Cohort{}
	getErr := h.client.Get(ctx, ctrlclient.ObjectKey{Name: cohortName}, cohort)
	if getErr != nil && !apierrors.IsNotFound(getErr) {
		return nil, fmt.Errorf("error fetching cohort %s: %w", cohortName, getErr)
	}

	var clusterQueues []map[string]any

	hasClusterQueuesAccess := true
	if h.authorizer != nil {
		allowed, err := h.authorizer.Authorize(ctx, identity, middleware.ResourceAccess("list", ClusterQueuesGVR(), "", ""))
		if err != nil || !allowed {
			hasClusterQueuesAccess = false
		}
	}

	if hasClusterQueuesAccess {
		cql := &kueue.ClusterQueueList{}
		if err := h.client.List(ctx, cql); err != nil {
			return nil, fmt.Errorf("error fetching cluster queues: %w", err)
		}

		for _, item := range cql.Items {
			if string(item.Spec.CohortName) == cohortName {
				clusterQueues = append(clusterQueues, map[string]any{
					"name": item.GetName(),
					"spec": map[string]any{
						"cohortName":        string(item.Spec.CohortName),
						"resourceGroups":    convertResourceGroups(item.Spec.ResourceGroups),
						"preemption":        item.Spec.Preemption,
						"flavorFungibility": item.Spec.FlavorFungibility,
						"queueingStrategy":  item.Spec.QueueingStrategy,
					},
					"status": map[string]any{
						"admittedWorkloads":  item.Status.AdmittedWorkloads,
						"reservingWorkloads": item.Status.ReservingWorkloads,
						"pendingWorkloads":   item.Status.PendingWorkloads,
						"flavorsUsage":       convertFlavorsUsage(item.Status.FlavorsUsage),
						"flavorsReservation": convertFlavorsUsage(item.Status.FlavorsReservation),
						"fairSharing":        convertFairSharingStatus(item.Status.FairSharing),
					},
				})
			}
		}
	}

	// Without a Cohort object, the Cohort exists only implicitly, when one of
	// the ClusterQueues listed above or another Cohort references it.
	if getErr != nil && len(clusterQueues) == 0 {
		isParent, err := h.isParentCohort(ctx, cohortName)
		if err != nil {
			return nil, err
		}
		if !isParent {
			return nil, fmt.Errorf("error fetching cohort %s: %w", cohortName, getErr)
		}
	}

	if clusterQueues == nil {
		clusterQueues = []map[string]any{}
	}

	omittedPanels := []string{}
	if !hasClusterQueuesAccess {
		omittedPanels = append(omittedPanels, "clusterQueues")
	}

	return map[string]any{
		"cohort":        cohortName,
		"spec":          cohort.Spec,
		"status":        cohort.Status,
		"clusterQueues": clusterQueues,
		"omittedPanels": omittedPanels,
	}, nil
}
