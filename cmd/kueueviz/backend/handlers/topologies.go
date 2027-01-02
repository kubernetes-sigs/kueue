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

	"github.com/gin-gonic/gin"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"kueueviz/middleware"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

// TopologiesWebSocketHandler streams all Topologies.
func (h *Handlers) TopologiesWebSocketHandler() gin.HandlerFunc {
	return h.GenericWebSocketHandler(func(ctx context.Context) (any, error) {
		return h.fetchTopologies(ctx)
	}, TopologiesGVK())
}

// TopologyDetailsWebSocketHandler streams details for a specific Topology.
// The ResourceFlavor informer follows cluster-wide watch permission.
func (h *Handlers) TopologyDetailsWebSocketHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		topologyName := c.Param("topology_name")
		identity, _ := middleware.IdentityFromContext(c)
		gvks := h.gvksWithAuthorizedSecondaryWatches(c, identity, []schema.GroupVersionKind{TopologiesGVK()},
			secondaryWatch{gvk: ResourceFlavorsGVK(), gvr: ResourceFlavorsGVR()},
		)
		h.GenericWebSocketHandler(func(ctx context.Context) (any, error) {
			return h.fetchTopologyDetails(ctx, topologyName, identity)
		}, gvks...)(c)
	}
}

func (h *Handlers) fetchTopologies(ctx context.Context) (any, error) {
	list := &kueue.TopologyList{}
	if err := h.client.List(ctx, list); err != nil {
		return nil, fmt.Errorf("error fetching topologies: %w", err)
	}

	type topologyResult struct {
		kueue.Topology

		Name string `json:"name"`
	}

	topologies := make([]topologyResult, 0, len(list.Items))
	for _, item := range list.Items {
		topologies = append(topologies, topologyResult{
			Topology: item,
			Name:     item.GetName(),
		})
	}
	return topologies, nil
}

func (h *Handlers) fetchTopologyDetails(ctx context.Context, topologyName string, identity middleware.Identity) (map[string]any, error) {
	topology := &kueue.Topology{}
	if err := h.client.Get(ctx, ctrlclient.ObjectKey{Name: topologyName}, topology); err != nil {
		return nil, fmt.Errorf("error fetching topology %s: %w", topologyName, err)
	}

	hasFlavorsAccess, err := h.canListClusterResource(ctx, identity, ResourceFlavorsGVR())
	if err != nil {
		return nil, err
	}
	flavorsUsingTopology := make([]map[string]any, 0)
	if hasFlavorsAccess {
		rfl := &kueue.ResourceFlavorList{}
		if err := h.client.List(ctx, rfl); err != nil {
			return nil, fmt.Errorf("error fetching resource flavors for topology %s: %w", topologyName, err)
		}
		for _, rf := range rfl.Items {
			if rf.Spec.TopologyName != nil && string(*rf.Spec.TopologyName) == topologyName {
				flavorsUsingTopology = append(flavorsUsingTopology, map[string]any{
					"name":       rf.GetName(),
					"nodeLabels": rf.Spec.NodeLabels,
				})
			}
		}
	}

	omittedPanels := []string{}
	if !hasFlavorsAccess {
		omittedPanels = append(omittedPanels, "flavors")
	}

	return map[string]any{
		"name":          topology.Name,
		"metadata":      topology.ObjectMeta,
		"spec":          topology.Spec,
		"flavors":       flavorsUsingTopology,
		"omittedPanels": omittedPanels,
	}, nil
}
