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
	"testing"

	corev1 "k8s.io/api/core/v1"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework"

	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/constants"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
)

func TestTopologyNodesPluginFilter(t *testing.T) {
	pod := &corev1.Pod{
		Name:      "p",
		Namespace: "ns",
		Labels:    map[string]string{constants.PodSetLabel: "main"},
	}
	inNode := nodeInfo("in")
	outNode := nodeInfo("out")
	plugin := tasTopologyNodesPlugin{}
	ctx := withTopologyNodes(t.Context(), simulator.TopologyNodes{
		"main": domainByNode("in"),
	})

	if status := plugin.Filter(ctx, nil, pod, inNode); status != nil {
		t.Fatalf("Filter(in) = %v, want success", status)
	}
	status := plugin.Filter(ctx, nil, pod, outNode)
	if status == nil || status.Code() != fwk.UnschedulableAndUnresolvable || status.Message() != errReasonOutsideTopology {
		t.Fatalf("Filter(out) = %v, want %s", status, errReasonOutsideTopology)
	}

	missing := pod.DeepCopy()
	missing.Labels[constants.PodSetLabel] = "other"
	if status := plugin.Filter(ctx, nil, missing, outNode); status != nil {
		t.Fatalf("Filter(PodSet missing from TopologyNodes) = %v, want success", status)
	}

	empty := withTopologyNodes(t.Context(), simulator.TopologyNodes{
		"main": map[string]utiltas.TopologyDomainID{},
	})
	preResult, preStatus := plugin.PreFilter(empty, nil, pod, nil)
	if preResult != nil || preStatus == nil || preStatus.Message() != errReasonOutsideTopology {
		t.Fatalf("PreFilter(empty) = (%v, %v), want the topology reason and no node list", preResult, preStatus)
	}
	listed, listedStatus := plugin.PreFilter(ctx, nil, pod, nil)
	if listed != nil || listedStatus != nil {
		t.Fatalf("PreFilter(non-empty) = (%v, %v), want no node list", listed, listedStatus)
	}
}

func nodeInfo(name string) fwk.NodeInfo {
	info := framework.NewNodeInfo()
	info.SetNode(&corev1.Node{Name: name})
	return info
}
