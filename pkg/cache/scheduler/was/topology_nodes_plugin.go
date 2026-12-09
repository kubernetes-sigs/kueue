//go:build !exclude_scheduler_library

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

package was

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fwk "k8s.io/kube-scheduler/framework"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"

	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
)

const (
	tasTopologyNodesPluginName = "TASTopologyNodes"
	errReasonOutsideTopology   = "node is outside the flavor topology"
)

// tasTopologyNodesPlugin rejects nodes that are absent from the PodSet's
// flavor topology. The pod spec is not changed.
type tasTopologyNodesPlugin struct{}

var (
	_ fwk.PreFilterPlugin = tasTopologyNodesPlugin{}
	_ fwk.FilterPlugin    = tasTopologyNodesPlugin{}
)

type topologyNodesContextKey struct{}

func withTopologyNodes(ctx context.Context, nodes simulator.TopologyNodes) context.Context {
	if len(nodes) == 0 {
		return ctx
	}
	return context.WithValue(ctx, topologyNodesContextKey{}, nodes)
}

func topologyNodesFrom(ctx context.Context) simulator.TopologyNodes {
	nodes, _ := ctx.Value(topologyNodesContextKey{}).(simulator.TopologyNodes)
	return nodes
}

// allowedTopologyNodes reports the nodes this pod may use. ok is false when
// this scheduling call does not limit the pod's PodSet.
func allowedTopologyNodes(ctx context.Context, pod *corev1.Pod) (map[string]utiltas.TopologyDomainID, bool) {
	nodes := topologyNodesFrom(ctx)
	if len(nodes) == 0 {
		return nil, false
	}
	domainByNode, ok := nodes[utilpod.PodSetName(pod)]
	return domainByNode, ok
}

func (tasTopologyNodesPlugin) Name() string { return tasTopologyNodesPluginName }

func (tasTopologyNodesPlugin) PreFilter(ctx context.Context, _ fwk.CycleState, pod *corev1.Pod, _ []fwk.NodeInfo) (*fwk.PreFilterResult, *fwk.Status) {
	domainByNode, ok := allowedTopologyNodes(ctx, pod)
	if !ok || len(domainByNode) > 0 {
		return nil, nil
	}
	// An empty map matches no node. Say so here, before Filter visits each node.
	return nil, fwk.NewStatus(fwk.UnschedulableAndUnresolvable, errReasonOutsideTopology)
}

func (tasTopologyNodesPlugin) PreFilterExtensions() fwk.PreFilterExtensions { return nil }

func (tasTopologyNodesPlugin) Filter(ctx context.Context, _ fwk.CycleState, pod *corev1.Pod, nodeInfo fwk.NodeInfo) *fwk.Status {
	domainByNode, ok := allowedTopologyNodes(ctx, pod)
	if !ok {
		return nil
	}
	if nodeInfo == nil || nodeInfo.Node() == nil {
		return fwk.NewStatus(fwk.UnschedulableAndUnresolvable, errReasonOutsideTopology)
	}
	if _, found := domainByNode[nodeInfo.Node().Name]; !found {
		return fwk.NewStatus(fwk.UnschedulableAndUnresolvable, errReasonOutsideTopology)
	}
	return nil
}

func topologyNodeRegistry(extra frameworkruntime.Registry) (frameworkruntime.Registry, error) {
	registry := frameworkruntime.Registry{
		tasTopologyNodesPluginName: func(context.Context, runtime.Object, fwk.Handle) (fwk.Plugin, error) {
			return tasTopologyNodesPlugin{}, nil
		},
	}
	if err := registry.Merge(extra); err != nil {
		return nil, fmt.Errorf("merging out-of-tree scheduler plugins: %w", err)
	}
	return registry, nil
}
