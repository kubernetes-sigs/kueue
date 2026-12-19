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

package queue

import (
	"sync"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	"sigs.k8s.io/kueue/pkg/metrics"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/workload"
)

// localQueueCounts tracks the pending workloads per LocalQueue, so the
// LocalQueue metrics don't scan every pending workload of the ClusterQueue.
// Like the ClusterQueue trackers in PendingWorkloads, each LocalQueue has a
// LabelValsTracker per status, keyed by the Workload custom label values, and
// its Total is the plain count. The calls sit next to the schedulingHashCounts
// calls in the PendingWorkloads helpers.
//
// Like schedulingHashCounts, the struct carries its own lock so it stays
// consistent without relying on the callers' locks, and the metric read path
// doesn't take the ClusterQueue-wide lock.
type localQueueCounts struct {
	rwm          sync.RWMutex
	customLabels *metrics.CustomLabels
	// active tracks workloads in the heap and inflight workloads, matching
	// the active pending status of the LocalQueue metrics.
	active map[utilqueue.LocalQueueReference]*metrics.LabelValsTracker
	// inadmissible tracks workloads in inadmissibleWorkloads.
	inadmissible map[utilqueue.LocalQueueReference]*metrics.LabelValsTracker
	// activeVariants and inadmissibleVariants count the pending Variants per
	// LocalQueue and Parent, with the same statuses as active and
	// inadmissible.
	activeVariants       map[utilqueue.LocalQueueReference]map[workload.Reference]int
	inadmissibleVariants map[utilqueue.LocalQueueReference]map[workload.Reference]int
	// parentLabels holds the label values of the Parent Workloads, and may be nil.
	parentLabels *parentLabels
	// parentCounts count each Parent once per LocalQueue, so the pending breakdown is a copy rather than a walk over the Parents.
	// A LocalQueue has Parent counts only while it holds pending Variants and Workload custom labels are configured.
	parentCounts map[utilqueue.LocalQueueReference]*parentCounts
}

// newLocalQueueCounts returns empty counts, whose Parents count under the label values in parents, which may be nil.
func newLocalQueueCounts(cl *metrics.CustomLabels, parents *parentLabels) *localQueueCounts {
	return &localQueueCounts{
		customLabels: cl,
		active:       make(map[utilqueue.LocalQueueReference]*metrics.LabelValsTracker),
		inadmissible: make(map[utilqueue.LocalQueueReference]*metrics.LabelValsTracker),

		activeVariants:       make(map[utilqueue.LocalQueueReference]map[workload.Reference]int),
		inadmissibleVariants: make(map[utilqueue.LocalQueueReference]map[workload.Reference]int),

		parentLabels: parents,
		parentCounts: make(map[utilqueue.LocalQueueReference]*parentCounts),
	}
}

// counts returns the trackers and the per-Parent Variant counts of the active status when active is true, and of the inadmissible status otherwise.
func (c *localQueueCounts) counts(active bool) (
	map[utilqueue.LocalQueueReference]*metrics.LabelValsTracker,
	map[utilqueue.LocalQueueReference]map[workload.Reference]int,
) {
	if active {
		return c.active, c.activeVariants
	}
	return c.inadmissible, c.inadmissibleVariants
}

func (c *localQueueCounts) track(active bool, wInfo *workload.Info) {
	trackers, variants := c.counts(active)
	lqRef := utilqueue.KeyFromWorkload(wInfo.Obj)
	tracker, ok := trackers[lqRef]
	if !ok {
		tracker = metrics.NewLabelValsTracker()
		trackers[lqRef] = tracker
	}
	metrics.TrackWorkload(c.customLabels, tracker, wInfo.Obj)
	key := variantParentKey(wInfo)
	if key == "" {
		return
	}
	if variants[lqRef] == nil {
		variants[lqRef] = make(map[workload.Reference]int)
	}
	variants[lqRef][key]++
	// The Parent counts would count nothing without Workload custom labels, so the LocalQueue gets none.
	if !c.customLabels.KindConfigured(config.SourceKindWorkload) {
		return
	}
	counts := c.parentCounts[lqRef]
	if counts == nil {
		counts = newParentCounts(c.customLabels, c.parentLabels)
		c.parentCounts[lqRef] = counts
	}
	counts.track(key, active, wInfo)
}

func (c *localQueueCounts) untrack(active bool, wInfo *workload.Info) {
	trackers, variants := c.counts(active)
	lqRef := utilqueue.KeyFromWorkload(wInfo.Obj)
	tracker, ok := trackers[lqRef]
	if !ok {
		return
	}
	metrics.UntrackWorkload(c.customLabels, tracker, wInfo.Obj)
	if tracker.Total() == 0 {
		delete(trackers, lqRef)
	}
	key := variantParentKey(wInfo)
	if key == "" {
		return
	}
	if lqVariants, ok := variants[lqRef]; ok {
		lqVariants[key]--
		if lqVariants[key] <= 0 {
			delete(lqVariants, key)
		}
		if len(lqVariants) == 0 {
			delete(variants, lqRef)
		}
	}
	if counts := c.parentCounts[lqRef]; counts != nil {
		counts.untrack(key, active, wInfo)
		if len(counts.parents) == 0 {
			delete(c.parentCounts, lqRef)
		}
	}
}

// refreshParent recounts the Parent key in the LocalQueue lqRef after its label values changed.
// A refresh keeps a Parent counted while it has pending Variants, so the LocalQueue does not lose all its Parents here.
func (c *localQueueCounts) refreshParent(key workload.Reference, lqRef utilqueue.LocalQueueReference) {
	c.rwm.Lock()
	defer c.rwm.Unlock()
	if counts := c.parentCounts[lqRef]; counts != nil {
		counts.refresh(key)
	}
}

func (c *localQueueCounts) addActive(wInfo *workload.Info) {
	c.rwm.Lock()
	defer c.rwm.Unlock()
	c.track(true, wInfo)
}

func (c *localQueueCounts) removeActive(wInfo *workload.Info) {
	c.rwm.Lock()
	defer c.rwm.Unlock()
	c.untrack(true, wInfo)
}

func (c *localQueueCounts) addInadmissible(wInfo *workload.Info) {
	c.rwm.Lock()
	defer c.rwm.Unlock()
	c.track(false, wInfo)
}

func (c *localQueueCounts) removeInadmissible(wInfo *workload.Info) {
	c.rwm.Lock()
	defer c.rwm.Unlock()
	c.untrack(false, wInfo)
}

// updateActive replaces oldInfo with newInfo in the active counts; oldInfo may
// be nil when there was no previous heap copy. The LocalQueue and the custom
// label values of the two copies can differ.
func (c *localQueueCounts) updateActive(oldInfo, newInfo *workload.Info) {
	c.rwm.Lock()
	defer c.rwm.Unlock()
	if oldInfo != nil {
		c.untrack(true, oldInfo)
	}
	c.track(true, newInfo)
}

// updateInadmissible replaces oldInfo with newInfo in the inadmissible counts.
func (c *localQueueCounts) updateInadmissible(oldInfo, newInfo *workload.Info) {
	c.rwm.Lock()
	defer c.rwm.Unlock()
	c.untrack(false, oldInfo)
	c.track(false, newInfo)
}

func (c *localQueueCounts) moveToActive(wInfo *workload.Info) {
	c.rwm.Lock()
	defer c.rwm.Unlock()
	c.untrack(false, wInfo)
	c.track(true, wInfo)
}

func (c *localQueueCounts) moveToInadmissible(wInfo *workload.Info) {
	c.rwm.Lock()
	defer c.rwm.Unlock()
	c.untrack(true, wInfo)
	c.track(false, wInfo)
}

// pendingInLocalQueue returns the number of active and inadmissible pending
// workloads in the LocalQueue, counting each Parent once. Active includes
// inflight workloads.
func (c *localQueueCounts) pendingInLocalQueue(lqRef utilqueue.LocalQueueReference) (int, int) {
	c.rwm.RLock()
	defer c.rwm.RUnlock()
	var active, inadmissible int
	if tracker, ok := c.active[lqRef]; ok {
		active = tracker.Total()
	}
	if tracker, ok := c.inadmissible[lqRef]; ok {
		inadmissible = tracker.Total()
	}
	// The active counts already include the inflight Variants.
	activeExcess, inadmissibleExcess := variantExcess(c.activeVariants[lqRef], c.inadmissibleVariants[lqRef], nil)
	return active - activeExcess, inadmissible - inadmissibleExcess
}

// pendingBreakdownInLocalQueue returns copies of the active and inadmissible
// trackers of the LocalQueue, counting each Parent once with Workload custom labels.
// Active includes inflight workloads.
func (c *localQueueCounts) pendingBreakdownInLocalQueue(lqRef utilqueue.LocalQueueReference) (*metrics.LabelValsTracker, *metrics.LabelValsTracker) {
	c.rwm.RLock()
	defer c.rwm.RUnlock()
	counts := c.parentCounts[lqRef]
	if counts == nil {
		// Without Workload custom labels or without Variants there is nothing to replace, so one copy is enough.
		return copyNonZero(c.active[lqRef]), copyNonZero(c.inadmissible[lqRef])
	}
	active, inadmissible := metrics.Copy(c.active[lqRef]), metrics.Copy(c.inadmissible[lqRef])
	// The active counts already include the inflight Variants.
	// The LocalQueue metric clears all its series before reporting, so the zero counts of removed label sets don't matter.
	counts.replaceVariants(active, inadmissible)
	return copyNonZero(active), copyNonZero(inadmissible)
}

// copyNonZero copies the tracker without the label values whose count dropped
// to zero, so the result matches a fresh count of the pending workloads.
func copyNonZero(tracker *metrics.LabelValsTracker) *metrics.LabelValsTracker {
	result := metrics.NewLabelValsTracker()
	if tracker == nil {
		return result
	}
	for labelVals, count := range tracker.Iter() {
		if count > 0 {
			result.Add(labelVals, count)
		}
	}
	return result
}
