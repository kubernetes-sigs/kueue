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
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"kueueviz/middleware"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
)

// dashboardPreemption keeps notifications independent of the visible page without
// attaching off-page Workloads or pods to the response.
type dashboardPreemption struct {
	UID                types.UID   `json:"uid"`
	Name               string      `json:"name"`
	Namespace          string      `json:"namespace"`
	Reason             string      `json:"reason"`
	LastTransitionTime metav1.Time `json:"lastTransitionTime"`
}

// WorkloadsDashboardWebSocketHandler streams workloads along with attached pod details.
// Pod, ClusterQueue, LocalQueue, and ResourceFlavor informers follow cluster-wide watch permission.
func (h *Handlers) WorkloadsDashboardWebSocketHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Authentication/authorization failures must reach the WebSocket close handler.
		if _, exists := c.Get(middleware.ContextKeyWSError); exists {
			h.GenericWebSocketHandler(nil)(c)
			return
		}
		pagination, err := parseDashboardPagination(c.Request.URL.Query())
		if err != nil {
			middleware.AbortWithWebSocketAwareStatus(c, http.StatusBadRequest, err.Error(), middleware.WSCloseBadRequest)
			if !c.IsAborted() {
				h.GenericWebSocketHandler(nil)(c)
			}
			return
		}
		// Extract namespace query parameter if provided
		namespace := c.Query("namespace")

		identity, _ := middleware.IdentityFromContext(c)
		// Create a closure that captures the namespace parameter and identity
		dataFetcher := func(ctx context.Context) (any, error) {
			return h.fetchDashboardData(ctx, namespace, identity, pagination)
		}

		gvks := h.gvksWithAuthorizedSecondaryWatches(c, identity, []schema.GroupVersionKind{WorkloadsGVK()},
			secondaryWatch{gvk: PodsGVK(), gvr: PodsGVR()},
			secondaryWatch{gvk: ClusterQueuesGVK(), gvr: ClusterQueuesGVR()},
			secondaryWatch{gvk: LocalQueuesGVK(), gvr: LocalQueuesGVR()},
			secondaryWatch{gvk: ResourceFlavorsGVK(), gvr: ResourceFlavorsGVR()},
		)
		h.GenericWebSocketHandler(dataFetcher, gvks...)(c)
	}
}

func (h *Handlers) fetchDashboardData(ctx context.Context, namespace string, identity middleware.Identity, pagination *dashboardPagination) (map[string]any, error) {
	var resourceFlavors any = []any{}
	var clusterQueues any = []any{}
	var localQueues any = []any{}
	omittedPanels := []string{}

	hasClusterQueuesAccess := true
	hasResourceFlavorsAccess := true
	hasLocalQueuesAccess := true

	if h.authorizer != nil {
		allowed, _ := h.authorizer.Authorize(ctx, identity, middleware.ResourceAccess("list", ClusterQueuesGVR(), "", ""))
		if !allowed {
			hasClusterQueuesAccess = false
			omittedPanels = append(omittedPanels, "clusterQueues")
		}

		allowed, _ = h.authorizer.Authorize(ctx, identity, middleware.ResourceAccess("list", ResourceFlavorsGVR(), "", ""))
		if !allowed {
			hasResourceFlavorsAccess = false
			omittedPanels = append(omittedPanels, "flavors")
		}

		allowed, _ = h.authorizer.Authorize(ctx, identity, middleware.ResourceAccess("list", LocalQueuesGVR(), namespace, ""))
		if !allowed {
			hasLocalQueuesAccess = false
			omittedPanels = append(omittedPanels, "queues")
		}
	}

	var err error
	if hasResourceFlavorsAccess {
		resourceFlavors, err = h.fetchResourceFlavors(ctx)
		if err != nil {
			return nil, err
		}
	}

	if hasClusterQueuesAccess {
		clusterQueues, err = h.fetchClusterQueues(ctx)
		if err != nil {
			return nil, err
		}
	}

	if hasLocalQueuesAccess {
		localQueues, err = h.fetchLocalQueues(ctx, namespace, identity)
		if err != nil {
			return nil, err
		}
	}

	workloads, podsOmitted, err := h.fetchWorkloadsDashboardData(ctx, namespace, identity, pagination)
	if err != nil {
		return nil, err
	}

	if podsOmitted {
		omittedPanels = append(omittedPanels, "pods")
	}

	result := map[string]any{
		"flavors":       resourceFlavors,
		"clusterQueues": clusterQueues,
		"queues":        localQueues,
		"workloads":     workloads,
		"omittedPanels": omittedPanels,
	}
	return result, nil
}

func (h *Handlers) fetchWorkloadsDashboardData(ctx context.Context, namespace string, identity middleware.Identity, pagination *dashboardPagination) (any, bool, error) {
	wql := &kueue.WorkloadList{}
	err := h.client.List(ctx, wql, ctrlclient.InNamespace(namespace))

	if err != nil {
		return nil, false, fmt.Errorf("error fetching workloads in namespace %s: %w", namespace, err)
	}

	items := wql.Items
	finishedCount := 0
	preemptions := make([]dashboardPreemption, 0)
	var pageInfo *dashboardPagination
	if pagination != nil {
		for i := range items {
			if condition := apimeta.FindStatusCondition(items[i].Status.Conditions, kueue.WorkloadPreempted); condition != nil && condition.Status == metav1.ConditionTrue {
				preemptions = append(preemptions, dashboardPreemption{
					UID: items[i].UID, Name: items[i].Name, Namespace: items[i].Namespace,
					Reason: condition.Reason, LastTransitionTime: condition.LastTransitionTime,
				})
			}
			if apimeta.IsStatusConditionTrue(items[i].Status.Conditions, kueue.WorkloadFinished) {
				finishedCount++
			}
		}
		slices.SortFunc(items, func(a, b kueue.Workload) int {
			if order := cmp.Compare(a.Namespace, b.Namespace); order != 0 {
				return order
			}
			return cmp.Compare(a.Name, b.Name)
		})
		items, pageInfo = pagination.selectPage(items)
	}

	workloadsByUID := dashboardWorkloadLinks(wql.Items, items, pagination != nil)
	processedWorkloads := make([]workloadResult, 0, len(items))

	podIndex, podsOmitted, err := h.buildWorkloadPodsIndex(ctx, identity, items)
	if err != nil {
		return nil, false, err
	}

	for _, workload := range items {
		workloadPods := podIndex.podsFor(&workload)

		cond := apimeta.FindStatusCondition(workload.Status.Conditions, kueue.WorkloadPreempted)

		preemption := map[string]any{"preempted": false, "reason": ""}
		if cond != nil && cond.Status == metav1.ConditionTrue {
			preemption["preempted"] = true
			preemption["reason"] = cond.Reason
		}

		processedWorkloads = append(processedWorkloads, workloadResult{
			Workload:   &workload,
			Preemption: preemption,
			Pods:       workloadPods,
		})
	}
	workloads := map[string]any{
		"items":            processedWorkloads,
		"workloads_by_uid": workloadsByUID,
	}

	if pageInfo != nil {
		workloads["pagination"] = pageInfo
		workloads["finishedCount"] = finishedCount
		workloads["preemptions"] = preemptions
	}
	return workloads, podsOmitted, nil
}

// Match the same preemptor UID format as the dashboard tooltip.
var dashboardPreemptorUIDPattern = regexp.MustCompile(`\(UID: ([0-9a-fA-F-]+)`)

func dashboardWorkloadLinks(all, visible []kueue.Workload, paginated bool) map[types.UID]string {
	needed := make(map[types.UID]struct{})
	if paginated {
		for i := range visible {
			needed[visible[i].UID] = struct{}{}
			for _, condition := range visible[i].Status.Conditions {
				if condition.Reason != "Preempted" || condition.Status != metav1.ConditionTrue {
					continue
				}
				for _, match := range dashboardPreemptorUIDPattern.FindAllStringSubmatch(condition.Message, -1) {
					needed[types.UID(match[1])] = struct{}{}
				}
			}
		}
	}
	links := make(map[types.UID]string)
	for i := range all {
		if _, wanted := needed[all[i].UID]; paginated && !wanted {
			continue
		}
		links[all[i].UID] = ctrlclient.ObjectKeyFromObject(&all[i]).String()
	}
	return links
}

// workloadPodsIndex stores dashboard pod details by namespace.
// The namespace key preserves the All namespaces dashboard view semantics.
type workloadPodsIndex struct {
	podsByNamespace map[string]namespacePods
}

// namespacePods stores the pod details of one namespace by controller UID and
// by the name of the Workload that the Pod belongs to.
type namespacePods struct {
	byControllerUID map[string][]map[string]any
	byWorkloadName  map[string][]map[string]any
}

// buildWorkloadPodsIndex lists pods once per workload namespace and indexes them
// for lookup by each workload's job UID or name, but respects RBAC.
func (h *Handlers) buildWorkloadPodsIndex(ctx context.Context, identity middleware.Identity, workloads []kueue.Workload) (workloadPodsIndex, bool, error) {
	workloadNamespaces := make(map[string]struct{})
	for i := range workloads {
		workloadNamespaces[workloads[i].Namespace] = struct{}{}
	}

	index := workloadPodsIndex{
		podsByNamespace: make(map[string]namespacePods, len(workloadNamespaces)),
	}
	podsOmitted := false
	for namespace := range workloadNamespaces {
		if h.authorizer != nil {
			allowed, err := h.authorizer.Authorize(ctx, identity, middleware.ResourceAccess("list", PodsGVR(), namespace, ""))
			if err != nil || !allowed {
				podsOmitted = true
				continue
			}
		}

		pl := &corev1.PodList{}
		if err := h.client.List(ctx, pl, ctrlclient.InNamespace(namespace)); err != nil {
			return workloadPodsIndex{}, false, fmt.Errorf("error fetching pods in namespace %s: %w", namespace, err)
		}

		pods := namespacePods{
			byControllerUID: make(map[string][]map[string]any),
			byWorkloadName:  make(map[string][]map[string]any),
		}
		for _, pod := range pl.Items {
			controllerUID := pod.GetLabels()["controller-uid"]
			workloadName := podWorkloadName(&pod)
			if controllerUID == "" && workloadName == "" {
				continue
			}
			podDetails := map[string]any{
				"name":   pod.GetName(),
				"status": pod.Status,
			}
			// Empty keys are skipped: they would match every Workload without a job UID.
			if controllerUID != "" {
				pods.byControllerUID[controllerUID] = append(pods.byControllerUID[controllerUID], podDetails)
			}
			if workloadName != "" {
				pods.byWorkloadName[workloadName] = append(pods.byWorkloadName[workloadName], podDetails)
			}
		}
		index.podsByNamespace[namespace] = pods
	}
	return index, podsOmitted, nil
}

// podsFor returns the pod details of the workload. Pods created by a batch Job
// match the workload's job UID. Pod group Pods, including those of StatefulSets
// and LeaderWorkerSets, have no controller UID, and JobSet Pods have the UID of
// their child Job instead, so they are matched by the workload name.
func (i workloadPodsIndex) podsFor(wl *kueue.Workload) []map[string]any {
	pods := i.podsByNamespace[wl.Namespace]
	if jobPods := pods.byControllerUID[wl.Labels[controllerconstants.JobUIDLabel]]; len(jobPods) != 0 {
		return jobPods
	}
	return pods.byWorkloadName[wl.Name]
}

// podWorkloadName returns the name of the Workload that the pod belongs to. Like
// the Kueue pod controller, it prefers the prebuilt Workload name to the pod
// group name. StatefulSet and LeaderWorkerSet Pods set both to the same name.
func podWorkloadName(pod *corev1.Pod) string {
	if name := pod.GetAnnotations()[controllerconstants.PrebuiltWorkloadAnnotation]; name != "" {
		return name
	}
	if name := pod.GetLabels()[controllerconstants.PrebuiltWorkloadLabel]; name != "" {
		return name
	}
	if name := podGroupName(pod); name != "" {
		return name
	}
	// Checked last so that a stale annotation cannot override the names above.
	return pod.GetAnnotations()[kueue.WorkloadAnnotation]
}

// podGroupName returns the pod group name of the pod. Kueue writes it to the
// annotation by default and to the label when the WorkloadIdentifierAnnotations
// feature gate is disabled.
func podGroupName(pod *corev1.Pod) string {
	if name := pod.GetAnnotations()[podconstants.GroupNameAnnotation]; name != "" {
		return name
	}
	return pod.GetLabels()[podconstants.GroupNameLabel]
}
