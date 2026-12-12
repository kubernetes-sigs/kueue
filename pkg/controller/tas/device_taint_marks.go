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

package tas

import (
	"sync"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

// deviceTaintMarks remembers, per Node and workload, the Pods that the device
// taint eviction controller evicted.
type deviceTaintMarks struct {
	mu    sync.Mutex
	marks map[deviceTaintKey]*deviceTaintMark
}

type deviceTaintKey struct {
	hostname string
	wlKey    types.NamespacedName
}

type deviceTaintMark struct {
	wlUID types.UID
	// unreportedEvictedPods holds UIDs of evicted Pods whose Node has not yet been added to unhealthyNodes.
	unreportedEvictedPods sets.Set[types.UID]
	// reportedEvictedPods holds UIDs of evicted Pods that have already triggered adding the Node to unhealthyNodes.
	reportedEvictedPods sets.Set[types.UID]
	// seenInUnhealthyNodes and nodeReplaced track the Node's lifecycle in unhealthyNodes
	// after markNodeReported() to tolerate informer cache lag:
	// - seenInUnhealthyNodes becomes true once the Node appears in unhealthyNodes.
	// - nodeReplaced becomes true once it is subsequently removed by the scheduler
	//   (or a workload Pod is progressing on the Node).
	seenInUnhealthyNodes, nodeReplaced bool
}

// recordEvictedPod records a Pod of the workload that the device taint
// eviction controller evicted on the Node.
func (m *deviceTaintMarks) recordEvictedPod(hostname string, wl *kueue.Workload, podUID types.UID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := deviceTaintKey{hostname: hostname, wlKey: client.ObjectKeyFromObject(wl)}
	mark := m.marks[key]
	if mark == nil || mark.wlUID != wl.UID {
		mark = &deviceTaintMark{wlUID: wl.UID, unreportedEvictedPods: sets.New[types.UID](), reportedEvictedPods: sets.New[types.UID]()}
		if m.marks == nil {
			m.marks = make(map[deviceTaintKey]*deviceTaintMark)
		}
		m.marks[key] = mark
	}
	if !mark.reportedEvictedPods.Has(podUID) {
		mark.unreportedEvictedPods.Insert(podUID)
	}
}

// markNodeReported records that the Node is in the workload's unhealthyNodes,
// which covers the unreported evicted Pods.
func (m *deviceTaintMarks) markNodeReported(hostname string, wlKey types.NamespacedName) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mark := m.marks[deviceTaintKey{hostname: hostname, wlKey: wlKey}]
	if mark == nil || mark.unreportedEvictedPods.Len() == 0 {
		return
	}
	mark.reportedEvictedPods = mark.reportedEvictedPods.Union(mark.unreportedEvictedPods)
	mark.unreportedEvictedPods = sets.New[types.UID]()
	mark.seenInUnhealthyNodes, mark.nodeReplaced = false, false
}

// checkNodeStatus tells whether the Node is unhealthy for the workload: an
// evicted Pod is not reported yet, or the Node was reported and the scheduler
// has not replaced it yet. The Node counts as replaced only once it was seen in
// unhealthyNodes and then gone, because the cached workload can lag behind the
// report. Until then, a Node missing from unhealthyNodes is left alone.
func (m *deviceTaintMarks) checkNodeStatus(hostname string, wl *kueue.Workload) workloadStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := deviceTaintKey{hostname: hostname, wlKey: client.ObjectKeyFromObject(wl)}
	mark := m.marks[key]
	if mark == nil {
		return workloadHealthy
	}
	if mark.wlUID != wl.UID {
		delete(m.marks, key)
		return workloadHealthy
	}
	listed := workload.HasUnhealthyNode(wl, hostname)
	switch {
	case mark.nodeReplaced:
	case listed:
		mark.seenInUnhealthyNodes = true
	case mark.seenInUnhealthyNodes:
		mark.nodeReplaced = true
	}
	switch {
	case mark.unreportedEvictedPods.Len() > 0:
		return workloadUnhealthy
	case mark.reportedEvictedPods.Len() == 0 || mark.nodeReplaced:
		return workloadHealthy
	case listed:
		return workloadUnhealthy
	default:
		return workloadHealthUnknown
	}
}

// markNodeReplaced records that a Pod of the workload progresses on the Node.
// A reported Node then counts as replaced, and the reported Pods are kept, so
// that one of them that is still terminating does not mark the Node again once
// the Pods there finish. The unreported evicted Pods are kept too, so that the
// Node is marked once no Pod of the workload progresses there, even if a
// replacement Pod ran there on a healthy device in the meantime.
func (m *deviceTaintMarks) markNodeReplaced(hostname string, wl *kueue.Workload) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := deviceTaintKey{hostname: hostname, wlKey: client.ObjectKeyFromObject(wl)}
	mark := m.marks[key]
	if mark == nil {
		return
	}
	if mark.wlUID != wl.UID {
		delete(m.marks, key)
		return
	}
	if mark.reportedEvictedPods.Len() > 0 {
		mark.nodeReplaced = true
	}
}

func (m *deviceTaintMarks) removeWorkload(hostname string, wlKey types.NamespacedName) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.marks, deviceTaintKey{hostname: hostname, wlKey: wlKey})
}

// retainWorkloads forgets the marks on the hostname for workloads that are not in wlKeys.
func (m *deviceTaintMarks) retainWorkloads(hostname string, wlKeys sets.Set[types.NamespacedName]) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key := range m.marks {
		if key.hostname == hostname && !wlKeys.Has(key.wlKey) {
			delete(m.marks, key)
		}
	}
}
