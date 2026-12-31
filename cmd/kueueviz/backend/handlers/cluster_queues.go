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
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"kueueviz/middleware"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

// ClusterQueuesWebSocketHandler streams all cluster queues
func (h *Handlers) ClusterQueuesWebSocketHandler() gin.HandlerFunc {
	return h.GenericWebSocketHandler(func(ctx context.Context) (any, error) {
		return h.fetchClusterQueues(ctx)
	}, ClusterQueuesGVK())
}

// ClusterQueueDetailsWebSocketHandler streams details for a specific cluster queue.
// Secondary informers are optional; placement reads require only get on the named flavor.
func (h *Handlers) ClusterQueueDetailsWebSocketHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		clusterQueueName := c.Param("cluster_queue_name")
		identity, _ := middleware.IdentityFromContext(c)
		gvks := h.gvksWithAuthorizedSecondaryWatches(c, identity, []schema.GroupVersionKind{ClusterQueuesGVK()},
			secondaryWatch{gvk: LocalQueuesGVK(), gvr: LocalQueuesGVR()},
			secondaryWatch{gvk: ResourceFlavorsGVK(), gvr: ResourceFlavorsGVR()},
		)

		// Without watch permission, refresh named reads periodically while the queue is idle.
		var refreshInterval time.Duration
		if !slices.Contains(gvks, ResourceFlavorsGVK()) {
			refreshInterval = h.flavorRefreshInterval
		}
		h.webSocketHandler(func(ctx context.Context) (any, error) {
			return h.fetchClusterQueueDetails(ctx, clusterQueueName, identity)
		}, refreshInterval, gvks...)(c)
	}
}

// Fetch all cluster queues
func (h *Handlers) fetchClusterQueues(ctx context.Context) ([]map[string]any, error) {
	// Fetch the list of ClusterQueue objects
	cql := &kueue.ClusterQueueList{}
	err := h.client.List(ctx, cql)
	if err != nil {
		return nil, fmt.Errorf("error fetching cluster queues: %w", err)
	}

	// Process the ClusterQueue objects
	result := make([]map[string]any, 0)
	for _, item := range cql.Items {
		// Extract relevant fields
		name := item.GetName()

		cohort := string(item.Spec.CohortName)
		admittedWorkloads := item.Status.AdmittedWorkloads
		pendingWorkloads := item.Status.PendingWorkloads
		reservingWorkloads := item.Status.ReservingWorkloads

		// Extract flavors from resourceGroups
		var flavors []string
		for _, rg := range item.Spec.ResourceGroups {
			for _, flavor := range rg.Flavors {
				flavors = append(flavors, string(flavor.Name))
			}
		}

		// Add the cluster queue to the result list
		result = append(result, map[string]any{
			"name":               name,
			"cohort":             cohort,
			"resourceGroups":     convertResourceGroups(item.Spec.ResourceGroups),
			"admittedWorkloads":  admittedWorkloads,
			"pendingWorkloads":   pendingWorkloads,
			"reservingWorkloads": reservingWorkloads,
			"flavors":            flavors,
			"flavorsUsage":       convertFlavorsUsage(item.Status.FlavorsUsage),
			"flavorsReservation": convertFlavorsUsage(item.Status.FlavorsReservation),
		})
	}

	return result, nil
}

// Fetch details for a specific cluster queue
func (h *Handlers) fetchClusterQueueDetails(ctx context.Context, name string, identity middleware.Identity) (any, error) {
	// Fetch the specific ClusterQueue
	cq := &kueue.ClusterQueue{}
	err := h.client.Get(ctx, ctrlclient.ObjectKey{Name: name}, cq)
	if err != nil {
		return nil, fmt.Errorf("error fetching cluster queue %s: %w", name, err)
	}

	var queuesUsingClusterQueue []map[string]any

	// Retrieve all LocalQueues
	lql := &kueue.LocalQueueList{}
	err = h.client.List(ctx, lql)
	if err != nil {
		return nil, fmt.Errorf("error fetching local queues: %w", err)
	}

	authCache := make(map[string]bool)
	queuesOmitted := false

	// Filter LocalQueues based on the ClusterQueue name
	for _, item := range lql.Items {
		if name != string(item.Spec.ClusterQueue) {
			continue
		}
		ns := item.GetNamespace()

		allowed, ok := authCache[ns]
		if !ok {
			if h.authorizer != nil {
				authRes, err := h.authorizer.Authorize(ctx, identity, middleware.ResourceAccess("list", LocalQueuesGVR(), ns, ""))
				allowed = authRes && err == nil
			} else {
				allowed = true
			}
			authCache[ns] = allowed
		}

		if !allowed {
			queuesOmitted = true
			continue
		}

		queuesUsingClusterQueue = append(queuesUsingClusterQueue, map[string]any{
			"namespace":   ns,
			"name":        item.GetName(),
			"reservation": convertLocalQueueFlavorsUsage(item.Status.FlavorsReservation),
			"usage":       convertLocalQueueFlavorsUsage(item.Status.FlavorsUsage),
		})
	}

	if queuesUsingClusterQueue == nil {
		queuesUsingClusterQueue = []map[string]any{}
	}

	omittedPanels := []string{}
	if queuesOmitted {
		omittedPanels = append(omittedPanels, "queues")
	}

	placement, omitted := h.referencedFlavorPlacement(ctx, cq, identity)
	if omitted {
		omittedPanels = append(omittedPanels, "flavorPlacement")
	}

	// Build result with converted numeric resource values
	result := map[string]any{
		"metadata": cq.ObjectMeta,
		"spec": map[string]any{
			"cohortName":        string(cq.Spec.CohortName),
			"resourceGroups":    convertResourceGroups(cq.Spec.ResourceGroups),
			"preemption":        cq.Spec.Preemption,
			"flavorFungibility": cq.Spec.FlavorFungibility,
			"queueingStrategy":  cq.Spec.QueueingStrategy,
		},
		"status": map[string]any{
			"admittedWorkloads":  cq.Status.AdmittedWorkloads,
			"reservingWorkloads": cq.Status.ReservingWorkloads,
			"pendingWorkloads":   cq.Status.PendingWorkloads,
			"conditions":         cq.Status.Conditions,
			"flavorsUsage":       convertFlavorsUsage(cq.Status.FlavorsUsage),
			"flavorsReservation": convertFlavorsUsage(cq.Status.FlavorsReservation),
			"fairSharing":        cq.Status.FairSharing,
		},
		"queues":          queuesUsingClusterQueue,
		"flavorPlacement": placement,
		"omittedPanels":   omittedPanels,
	}

	return result, nil
}

type flavorPlacement struct {
	NodeLabels map[string]string `json:"nodeLabels,omitempty"`
	NodeTaints []corev1.Taint    `json:"nodeTaints,omitempty"`
}

func (h *Handlers) referencedFlavorPlacement(ctx context.Context, cq *kueue.ClusterQueue, identity middleware.Identity) (map[string]flavorPlacement, bool) {
	placement := make(map[string]flavorPlacement)
	seen := sets.New[string]()
	omitted := false
	for _, group := range cq.Spec.ResourceGroups {
		for _, ref := range group.Flavors {
			name := string(ref.Name)
			if seen.Has(name) {
				continue
			}
			seen.Insert(name)
			if h.authorizer != nil {
				allowed, err := h.authorizer.Authorize(ctx, identity, middleware.ResourceAccess("get", ResourceFlavorsGVR(), "", name))
				if err != nil || !allowed {
					omitted = true
					continue
				}
			}
			flavor := &kueue.ResourceFlavor{}
			// A cached Get could start a cluster-wide ResourceFlavor informer.
			if err := h.client.GetAPIReader().Get(ctx, ctrlclient.ObjectKey{Name: name}, flavor); err != nil {
				omitted = true
				continue
			}
			placement[name] = flavorPlacement{NodeLabels: flavor.Spec.NodeLabels, NodeTaints: flavor.Spec.NodeTaints}
		}
	}
	return placement, omitted
}
