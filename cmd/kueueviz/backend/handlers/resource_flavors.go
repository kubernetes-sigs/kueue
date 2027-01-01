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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"kueueviz/middleware"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

// ResourceFlavorsWebSocketHandler streams all resource flavors
func (h *Handlers) ResourceFlavorsWebSocketHandler() gin.HandlerFunc {
	return h.GenericWebSocketHandler(func(ctx context.Context) (any, error) {
		return h.fetchResourceFlavors(ctx)
	}, ResourceFlavorsGVK())
}

// ResourceFlavorDetailsWebSocketHandler streams details for a specific resource flavor.
// ClusterQueue and Node informers follow cluster-wide watch permission.
func (h *Handlers) ResourceFlavorDetailsWebSocketHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		flavorName := c.Param("flavor_name")
		identity, _ := middleware.IdentityFromContext(c)
		gvks := h.gvksWithAuthorizedSecondaryWatches(c, identity, []schema.GroupVersionKind{ResourceFlavorsGVK()},
			secondaryWatch{gvk: ClusterQueuesGVK(), gvr: ClusterQueuesGVR()},
			secondaryWatch{gvk: NodesGVK(), gvr: NodesGVR()},
		)

		h.GenericWebSocketHandler(func(ctx context.Context) (any, error) {
			return h.fetchResourceFlavorDetails(ctx, flavorName, identity)
		}, gvks...)(c)
	}
}

// Fetch all resource flavors
func (h *Handlers) fetchResourceFlavors(ctx context.Context) (any, error) {
	rfl := &kueue.ResourceFlavorList{}
	err := h.client.List(ctx, rfl)
	if err != nil {
		return nil, fmt.Errorf("error fetching resource flavors: %w", err)
	}

	type rfResult struct {
		kueue.ResourceFlavor

		Name    string `json:"name"`
		Details any    `json:"details"`
	}

	flavors := make([]rfResult, 0)
	for _, item := range rfl.Items {
		flavors = append(flavors, rfResult{
			ResourceFlavor: item,
			Name:           item.GetName(),
			Details:        item.Spec,
		})
	}
	return flavors, nil
}

// Fetch details for a specific Resource Flavor
func (h *Handlers) fetchResourceFlavorDetails(ctx context.Context, flavorName string, identity middleware.Identity) (map[string]any, error) {
	// Fetch the specified resource flavor details
	flavor := &kueue.ResourceFlavor{}
	err := h.client.Get(ctx, ctrlclient.ObjectKey{Name: flavorName}, flavor)
	if err != nil {
		return nil, fmt.Errorf("error fetching resource flavor %s: %w", flavorName, err)
	}

	hasClusterQueuesAccess := true
	if h.authorizer != nil {
		allowed, err := h.authorizer.Authorize(ctx, identity, middleware.ResourceAccess("list", ClusterQueuesGVR(), "", ""))
		if err != nil || !allowed {
			hasClusterQueuesAccess = false
		}
	}

	queuesUsingFlavor := []map[string]any{}
	if hasClusterQueuesAccess {
		// List all cluster queues
		cql := &kueue.ClusterQueueList{}
		err = h.client.List(ctx, cql)
		if err != nil {
			return nil, fmt.Errorf("error listing cluster queues: %w", err)
		}

		// Iterate through each cluster queue to find queues using the specified flavor
		for _, item := range cql.Items {
			queueName := item.GetName()
			resourceGroups := item.Spec.ResourceGroups

			for _, group := range resourceGroups {
				for _, fl := range group.Flavors {
					if string(fl.Name) == flavorName {
						// Collect resource and quota information
						quotaInfo := []map[string]any{}

						for _, res := range fl.Resources {
							resourceName := string(res.Name)
							nominalQuota := res.NominalQuota.String()

							quotaInfo = append(quotaInfo, map[string]any{
								"resource":     resourceName,
								"nominalQuota": nominalQuota,
							})
						}

						queuesUsingFlavor = append(queuesUsingFlavor, map[string]any{
							"queueName": queueName,
							"quota":     quotaInfo,
						})
						break
					}
				}
			}
		}
	}

	hasNodesAccess := true
	if h.authorizer != nil {
		allowed, err := h.authorizer.Authorize(ctx, identity, middleware.ResourceAccess("list", NodesGVR(), "", ""))
		if err != nil || !allowed {
			hasNodesAccess = false
		}
	}

	var matchingNodes []map[string]any
	if hasNodesAccess {
		// Retrieve matching nodes for the flavor
		matchingNodes, err = h.getNodesForFlavor(ctx, flavor.Spec.NodeLabels)
		if err != nil {
			return nil, fmt.Errorf("error fetching nodes for resource flavor %s: %w", flavorName, err)
		}
	}

	// Keys match the fields the ResourceFlavor detail page reads.
	details := map[string]any{
		"nodeLabels":  flavor.Spec.NodeLabels,
		"nodeTaints":  flavor.Spec.NodeTaints,
		"tolerations": flavor.Spec.Tolerations,
	}

	omittedPanels := []string{}
	if !hasClusterQueuesAccess {
		omittedPanels = append(omittedPanels, "queues")
	}
	if !hasNodesAccess {
		omittedPanels = append(omittedPanels, "nodes")
	}

	// Construct the result
	result := map[string]any{
		"name":          flavorName,
		"details":       details,
		"queues":        queuesUsingFlavor,
		"nodes":         matchingNodes,
		"omittedPanels": omittedPanels,
	}

	return result, nil
}

// getNodesForFlavor retrieves the nodes that have all the given flavor node labels.
func (h *Handlers) getNodesForFlavor(ctx context.Context, nodeLabels map[string]string) ([]map[string]any, error) {
	// List all nodes
	nl := &corev1.NodeList{}
	err := h.client.List(ctx, nl)
	if err != nil {
		return nil, fmt.Errorf("error fetching nodes: %w", err)
	}

	var matchingNodes []map[string]any

	// Iterate through each node to find matches for the flavor's nodeLabels
	for _, node := range nl.Items {
		nodeName := node.GetName()
		// Check if the node has all the labels specified in the flavor
		if hasMatchingLabels(node.Labels, nodeLabels) {
			taints := []map[string]any{}
			for _, taint := range node.Spec.Taints {
				taints = append(taints, map[string]any{
					"key":    taint.Key,
					"value":  taint.Value,
					"effect": string(taint.Effect),
				})
			}
			matchingNodes = append(matchingNodes, map[string]any{
				"name":        nodeName,
				"labels":      node.Labels,
				"taints":      taints,
				"tolerations": []corev1.Taint{},
			})
		}
	}
	return matchingNodes, nil
}

// hasMatchingLabels checks if a node's labels contain all the labels specified in flavorLabels.
// A required label matches only when the node has it, even if the required value is empty.
func hasMatchingLabels(nodeLabels map[string]string, flavorLabels map[string]string) bool {
	for key, value := range flavorLabels {
		if nodeValue, ok := nodeLabels[key]; !ok || nodeValue != value {
			return false
		}
	}
	return true
}
