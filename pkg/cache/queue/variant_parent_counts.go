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
	"slices"
	"sync"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workload/concurrentadmission"
)

// variantParentCounts keeps incremental per-status counts of the pending
// ConcurrentAdmission Variants of each Parent. The Parent is not queued, while
// each of its Variants is, so the pending counts subtract the Variants and add
// their Parents back once.
//
// Like schedulingHashCounts, the struct carries its own lock.
// Workload mutations are additionally serialized by their callers holding ClusterQueue.rwm for writing; refreshParent relies on its own lock only.
type variantParentCounts struct {
	rwm sync.RWMutex
	// active counts the Variants in the heap, per Parent.
	active map[workload.Reference]int
	// inadmissible counts the Variants in inadmissibleWorkloads, per Parent.
	inadmissible map[workload.Reference]int
	// inflight counts the Variants in PendingWorkloads.inflight, per Parent.
	inflight map[workload.Reference]int

	// parentCounts counts each Parent once per Workload custom label values, so the pending breakdown is a copy rather than a walk over the Parents.
	// It counts the inflight Variants as active.
	parentCounts *parentCounts
}

// newVariantParentCounts returns empty counts, whose Parents count under the label values in parents, which may be nil.
func newVariantParentCounts(cl *metrics.CustomLabels, parents *parentLabels) *variantParentCounts {
	return &variantParentCounts{
		active:       make(map[workload.Reference]int),
		inadmissible: make(map[workload.Reference]int),
		inflight:     make(map[workload.Reference]int),
		parentCounts: newParentCounts(cl, parents),
	}
}

// variantParentKey returns the key of wInfo's Parent, or an empty key when
// wInfo is not a ConcurrentAdmission Variant. A Variant is in the namespace of
// its Parent.
func variantParentKey(wInfo *workload.Info) workload.Reference {
	if !features.Enabled(features.ConcurrentAdmission) {
		return ""
	}
	name := concurrentadmission.GetParentWorkloadName(wInfo.Obj)
	if name == "" {
		return ""
	}
	return workload.NewReference(wInfo.Obj.Namespace, name)
}

func addVariant(counts map[workload.Reference]int, wInfo *workload.Info) {
	if key := variantParentKey(wInfo); key != "" {
		counts[key]++
	}
}

func removeVariant(counts map[workload.Reference]int, wInfo *workload.Info) {
	key := variantParentKey(wInfo)
	if key == "" {
		return
	}
	counts[key]--
	if counts[key] <= 0 {
		delete(counts, key)
	}
}

// track counts wInfo in counts, and in parentCounts as active, inflight included, when active is true.
// Must be called with rwm held for writing.
func (s *variantParentCounts) track(counts map[workload.Reference]int, active bool, wInfo *workload.Info) {
	addVariant(counts, wInfo)
	s.parentCounts.track(active, wInfo)
}

// untrack reverts track.
// Must be called with rwm held for writing.
func (s *variantParentCounts) untrack(counts map[workload.Reference]int, active bool, wInfo *workload.Info) {
	removeVariant(counts, wInfo)
	s.parentCounts.untrack(active, wInfo)
}

// refreshParent recounts the Parent key after its label values changed.
func (s *variantParentCounts) refreshParent(key workload.Reference) {
	s.rwm.Lock()
	defer s.rwm.Unlock()
	s.parentCounts.refresh(key)
}

func (s *variantParentCounts) addActive(wInfo *workload.Info) {
	s.rwm.Lock()
	defer s.rwm.Unlock()
	s.track(s.active, true, wInfo)
}

func (s *variantParentCounts) removeActive(wInfo *workload.Info) {
	s.rwm.Lock()
	defer s.rwm.Unlock()
	s.untrack(s.active, true, wInfo)
}

func (s *variantParentCounts) addInadmissible(wInfo *workload.Info) {
	s.rwm.Lock()
	defer s.rwm.Unlock()
	s.track(s.inadmissible, false, wInfo)
}

func (s *variantParentCounts) removeInadmissible(wInfo *workload.Info) {
	s.rwm.Lock()
	defer s.rwm.Unlock()
	s.untrack(s.inadmissible, false, wInfo)
}

func (s *variantParentCounts) updateActive(oldInfo, newInfo *workload.Info) {
	s.rwm.Lock()
	defer s.rwm.Unlock()
	if oldInfo != nil {
		s.untrack(s.active, true, oldInfo)
	}
	s.track(s.active, true, newInfo)
}

func (s *variantParentCounts) updateInadmissible(oldInfo, newInfo *workload.Info) {
	s.rwm.Lock()
	defer s.rwm.Unlock()
	s.untrack(s.inadmissible, false, oldInfo)
	s.track(s.inadmissible, false, newInfo)
}

func (s *variantParentCounts) moveToActive(wInfo *workload.Info) {
	s.rwm.Lock()
	defer s.rwm.Unlock()
	s.untrack(s.inadmissible, false, wInfo)
	s.track(s.active, true, wInfo)
}

func (s *variantParentCounts) moveToInadmissible(wInfo *workload.Info) {
	s.rwm.Lock()
	defer s.rwm.Unlock()
	s.untrack(s.active, true, wInfo)
	s.track(s.inadmissible, false, wInfo)
}

// moveActiveToInflight moves wInfo from the active to the inflight Variant counts.
// parentCounts counts the inflight Variants as active, so it is left as it is.
func (s *variantParentCounts) moveActiveToInflight(wInfo *workload.Info) {
	s.rwm.Lock()
	defer s.rwm.Unlock()
	removeVariant(s.active, wInfo)
	addVariant(s.inflight, wInfo)
}

func (s *variantParentCounts) removeInflight(wInfo *workload.Info) {
	s.rwm.Lock()
	defer s.rwm.Unlock()
	s.untrack(s.inflight, true, wInfo)
}

// hasParent returns whether any pending Variant of the Parent key is active, inadmissible or inflight.
func (s *variantParentCounts) hasParent(key workload.Reference) bool {
	s.rwm.RLock()
	defer s.rwm.RUnlock()
	return s.active[key] > 0 || s.inadmissible[key] > 0 || s.inflight[key] > 0
}

// excess returns how many active and inadmissible pending workloads are
// Variants beyond the first one of each Parent. A Parent counts as active when
// any of its Variants is active or inflight, and as inadmissible otherwise.
func (s *variantParentCounts) excess() (int, int) {
	s.rwm.RLock()
	defer s.rwm.RUnlock()
	return variantExcess(s.active, s.inadmissible, s.inflight)
}

// replaceVariants counts each Parent once in the active and inadmissible trackers, keyed by Workload custom label values, like excess does for the totals.
// parentCounts keeps a zero count for every label set a Parent has counted under, so the series of a label set no Parent counts under any more are cleared.
func (s *variantParentCounts) replaceVariants(active, inadmissible *metrics.LabelValsTracker) {
	s.rwm.RLock()
	defer s.rwm.RUnlock()
	s.parentCounts.replaceVariants(active, inadmissible)
}

// variantExcess returns how many Variants in the active, inflight and
// inadmissible per-Parent counts are beyond the first one of each Parent. A
// Parent counts as active when any of its Variants is active or inflight, and
// as inadmissible otherwise. A nil map counts as empty.
func variantExcess(active, inadmissible, inflight map[workload.Reference]int) (int, int) {
	var activeVariants, inadmissibleVariants int
	activeParents := len(active)
	for _, n := range active {
		activeVariants += n
	}
	for key, n := range inflight {
		activeVariants += n
		if active[key] == 0 {
			activeParents++
		}
	}
	inadmissibleParents := 0
	for key, n := range inadmissible {
		inadmissibleVariants += n
		if active[key] == 0 && inflight[key] == 0 {
			inadmissibleParents++
		}
	}
	return activeVariants - activeParents, inadmissibleVariants - inadmissibleParents
}

// subtractCounts subtracts the counts of variants from tracker.
func subtractCounts(tracker, variants *metrics.LabelValsTracker) {
	if variants == nil {
		return
	}
	for labelVals, n := range variants.Iter() {
		tracker.Add(labelVals, -n)
	}
}

// parentCounts counts each Parent with pending Variants once, in one status and under one label set, like variantExcess counts it in the totals.
// It recounts a Parent whenever its Variants or its label values change, so a read is a copy rather than a walk over the Parents.
// It counts nothing unless Workload custom labels are configured.
type parentCounts struct {
	customLabels *metrics.CustomLabels
	// parentLabels holds the label values of the Parent Workloads, and may be nil.
	parentLabels *parentLabels
	// noLabelVals are the label values of a Workload that carries none of the custom labels.
	// A Parent counts under them until its Parent Workload is known, which is only briefly after a restart or a deletion.
	// Picking among the label values of its Variants instead would need their label counts per Parent, which cost more than the brief vagueness.
	noLabelVals []string
	// parents holds an entry for every Parent with pending Variants.
	parents map[workload.Reference]parentEntry
	// activeParents and inadmissibleParents count the Parents per label set.
	// They keep a zero count for every label set a Parent has counted under.
	activeParents, inadmissibleParents *metrics.LabelValsTracker
	// activeVariants and inadmissibleVariants count the Variants of all Parents per label set.
	// The active Variants include the inflight ones.
	activeVariants, inadmissibleVariants *metrics.LabelValsTracker
}

// parentEntry is the pending Variant counts of a Parent, and the status and the label values it counts under.
type parentEntry struct {
	// variants counts the pending Variants per status, the inadmissible ones at 0 and the active and inflight ones at 1.
	variants [2]int32
	// active is the status the Parent counts in.
	active bool
	// labelVals are the label values the Parent counts under.
	// They are shared with parentLabels or noLabelVals, which never modify them, so an entry holds no copy.
	labelVals []string
}

// newParentCounts returns empty counts, whose Parents count under the label values in parents, which may be nil.
func newParentCounts(cl *metrics.CustomLabels, parents *parentLabels) *parentCounts {
	noLabels := cl.MakeValsSet(config.SourceKindWorkload, nil, nil)
	return &parentCounts{
		customLabels:         cl,
		parentLabels:         parents,
		noLabelVals:          slices.Clone(noLabels.OrderedList()),
		parents:              make(map[workload.Reference]parentEntry),
		activeParents:        metrics.NewLabelValsTracker(),
		inadmissibleParents:  metrics.NewLabelValsTracker(),
		activeVariants:       metrics.NewLabelValsTracker(),
		inadmissibleVariants: metrics.NewLabelValsTracker(),
	}
}

func (t *parentCounts) parentTracker(active bool) *metrics.LabelValsTracker {
	if active {
		return t.activeParents
	}
	return t.inadmissibleParents
}

func (t *parentCounts) variantTracker(active bool) *metrics.LabelValsTracker {
	if active {
		return t.activeVariants
	}
	return t.inadmissibleVariants
}

func statusIndex(active bool) int {
	if active {
		return 1
	}
	return 0
}

// track counts the pending Variant wInfo, which is active or inflight when active is true, and recounts its Parent.
// It ignores wInfo when it is not a ConcurrentAdmission Variant or Workload custom labels are not configured.
func (t *parentCounts) track(active bool, wInfo *workload.Info) {
	t.add(active, wInfo, 1)
}

// untrack reverts track.
func (t *parentCounts) untrack(active bool, wInfo *workload.Info) {
	t.add(active, wInfo, -1)
}

// add changes the count of pending Variants like wInfo by delta, and recounts their Parent.
// A count does not drop below zero, like in LabelValsTracker, so an untrack without its track does not leave the Parent counted.
func (t *parentCounts) add(active bool, wInfo *workload.Info, delta int32) {
	key := variantParentKey(wInfo)
	if key == "" || !t.customLabels.KindConfigured(config.SourceKindWorkload) {
		return
	}
	vals := t.customLabels.MakeValsSet(config.SourceKindWorkload, wInfo.Obj.Labels, wInfo.Obj.Annotations)
	t.variantTracker(active).Add(vals, int(delta))
	entry, counted := t.parents[key]
	i := statusIndex(active)
	entry.variants[i] = max(0, entry.variants[i]+delta)
	t.recount(key, entry, counted)
}

// refresh recounts the Parent key after its label values changed.
func (t *parentCounts) refresh(key workload.Reference) {
	if entry, counted := t.parents[key]; counted {
		t.recount(key, entry, true)
	}
}

// recount stores entry for the Parent key, and moves the count of the Parent when its status or label values changed.
// The Parent is active when any of its Variants is active or inflight, inadmissible when only inadmissible ones are pending, and forgotten otherwise.
// counted tells whether the Parent is counted under the status and the label values of entry.
func (t *parentCounts) recount(key workload.Reference, entry parentEntry, counted bool) {
	if entry.variants == [2]int32{} {
		if counted {
			t.parentTracker(entry.active).Add(metrics.ValsSetFrom(entry.labelVals), -1)
		}
		delete(t.parents, key)
		return
	}
	isActive := entry.variants[statusIndex(true)] > 0
	labelVals, known := t.parentLabels.get(key)
	if !known {
		labelVals = t.noLabelVals
	}
	if !counted || entry.active != isActive || !slices.Equal(entry.labelVals, labelVals) {
		if counted {
			t.parentTracker(entry.active).Add(metrics.ValsSetFrom(entry.labelVals), -1)
		}
		t.parentTracker(isActive).Add(metrics.ValsSetFrom(labelVals), 1)
		entry.active, entry.labelVals = isActive, labelVals
	}
	t.parents[key] = entry
}

// replaceVariants replaces, in the active and inadmissible trackers, the counted Variants with their Parents.
// The trackers must count the same Variants, so no count drops below zero.
func (t *parentCounts) replaceVariants(active, inadmissible *metrics.LabelValsTracker) {
	subtractCounts(active, t.activeVariants)
	subtractCounts(inadmissible, t.inadmissibleVariants)
	active.Merge(t.activeParents)
	inadmissible.Merge(t.inadmissibleParents)
}

// parentLabels keeps the Workload custom label values of the ConcurrentAdmission Parents that the queue manager has seen, and the LocalQueues they were seen in.
type parentLabels struct {
	sync.RWMutex
	byParent map[workload.Reference]parentInfo
}

// parentInfo is what the queue manager knows about a Parent.
// store replaces labelVals and only appends to queues, so a slice it returned earlier is never modified and needs no copy.
type parentInfo struct {
	// labelVals are the label values of the Parent in the order of the custom label definitions.
	labelVals []string
	// queues are the LocalQueues the Parent has been seen in.
	// The Variants are created in the LocalQueue of their Parent and keep it, so they can stay in a LocalQueue the Parent has left.
	// Variants in a LocalQueue the Parent left before Kueue saw it are not recounted here, and keep the values they counted under until they are requeued or updated.
	queues []utilqueue.LocalQueueReference
}

func newParentLabels() *parentLabels {
	return &parentLabels{byParent: make(map[workload.Reference]parentInfo)}
}

// store records the label values and the LocalQueue of the Parent wl.
// It returns whether the label values changed, and the LocalQueues that can hold Variants of the Parent.
func (p *parentLabels) store(cl *metrics.CustomLabels, wl *kueue.Workload) (bool, []utilqueue.LocalQueueReference) {
	vals := cl.MakeValsSet(config.SourceKindWorkload, wl.Labels, wl.Annotations)
	labelVals := vals.OrderedList()
	key := workload.Key(wl)
	lqRef := utilqueue.KeyFromWorkload(wl)
	p.Lock()
	defer p.Unlock()
	info, known := p.byParent[key]
	changed := !known || !slices.Equal(info.labelVals, labelVals)
	if changed {
		// OrderedList points into vals, so the stored values are a copy.
		info.labelVals = slices.Clone(labelVals)
	}
	if !slices.Contains(info.queues, lqRef) {
		info.queues = append(info.queues, lqRef)
	}
	p.byParent[key] = info
	return changed, info.queues
}

// delete forgets the Parent key, and returns the LocalQueues it was seen in and whether it was known.
func (p *parentLabels) delete(key workload.Reference) ([]utilqueue.LocalQueueReference, bool) {
	p.Lock()
	defer p.Unlock()
	info, ok := p.byParent[key]
	delete(p.byParent, key)
	return info.queues, ok
}

// get returns the label values of the Parent key and whether the Parent is known.
func (p *parentLabels) get(key workload.Reference) ([]string, bool) {
	if p == nil {
		return nil, false
	}
	p.RLock()
	defer p.RUnlock()
	info, known := p.byParent[key]
	return info.labelVals, known
}
