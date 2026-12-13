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

// AdmissionChecksWebSocketHandler streams all AdmissionChecks.
func (h *Handlers) AdmissionChecksWebSocketHandler() gin.HandlerFunc {
	return h.GenericWebSocketHandler(func(ctx context.Context) (any, error) {
		return h.fetchAdmissionChecks(ctx)
	}, AdmissionChecksGVK())
}

// AdmissionCheckDetailsWebSocketHandler streams details for a specific AdmissionCheck.
// The ClusterQueue informer follows cluster-wide watch permission.
func (h *Handlers) AdmissionCheckDetailsWebSocketHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		admissionCheckName := c.Param("admission_check_name")
		identity, _ := middleware.IdentityFromContext(c)
		gvks := h.gvksWithAuthorizedSecondaryWatches(c, identity, []schema.GroupVersionKind{AdmissionChecksGVK()},
			secondaryWatch{gvk: ClusterQueuesGVK(), gvr: ClusterQueuesGVR()},
		)
		h.GenericWebSocketHandler(func(ctx context.Context) (any, error) {
			return h.fetchAdmissionCheckDetails(ctx, admissionCheckName, identity)
		}, gvks...)(c)
	}
}

func (h *Handlers) fetchAdmissionChecks(ctx context.Context) (any, error) {
	list := &kueue.AdmissionCheckList{}
	if err := h.client.List(ctx, list); err != nil {
		return nil, fmt.Errorf("error fetching admission checks: %w", err)
	}

	type admissionCheckResult struct {
		kueue.AdmissionCheck

		Name string `json:"name"`
	}

	checks := make([]admissionCheckResult, 0, len(list.Items))
	for _, item := range list.Items {
		checks = append(checks, admissionCheckResult{
			AdmissionCheck: item,
			Name:           item.GetName(),
		})
	}
	return checks, nil
}

func (h *Handlers) fetchAdmissionCheckDetails(ctx context.Context, admissionCheckName string, identity middleware.Identity) (map[string]any, error) {
	ac := &kueue.AdmissionCheck{}
	if err := h.client.Get(ctx, ctrlclient.ObjectKey{Name: admissionCheckName}, ac); err != nil {
		return nil, fmt.Errorf("error fetching admission check %s: %w", admissionCheckName, err)
	}

	hasClusterQueuesAccess, err := h.canListClusterResource(ctx, identity, ClusterQueuesGVR())
	if err != nil {
		return nil, err
	}
	queuesUsingCheck := make([]map[string]any, 0)
	if hasClusterQueuesAccess {
		cql := &kueue.ClusterQueueList{}
		if err := h.client.List(ctx, cql); err != nil {
			return nil, fmt.Errorf("error fetching cluster queues for admission check %s: %w", admissionCheckName, err)
		}
		for _, cq := range cql.Items {
			if cq.Spec.AdmissionChecksStrategy == nil {
				continue
			}
			for _, rule := range cq.Spec.AdmissionChecksStrategy.AdmissionChecks {
				if string(rule.Name) == admissionCheckName {
					queuesUsingCheck = append(queuesUsingCheck, map[string]any{
						"name":      cq.GetName(),
						"onFlavors": rule.OnFlavors,
					})
					break
				}
			}
		}
	}

	omittedPanels := []string{}
	if !hasClusterQueuesAccess {
		omittedPanels = append(omittedPanels, "clusterQueues")
	}

	return map[string]any{
		"name":          ac.Name,
		"metadata":      ac.ObjectMeta,
		"spec":          ac.Spec,
		"status":        ac.Status,
		"clusterQueues": queuesUsingCheck,
		"omittedPanels": omittedPanels,
	}, nil
}
