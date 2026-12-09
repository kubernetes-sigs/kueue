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

// variantLabelCounts counts the pending Variants of each Parent per Workload custom label values.
type variantLabelCounts map[workload.Reference]*metrics.LabelValsTracker

// add counts the Variant wInfo under its Parent key.
func (v variantLabelCounts) add(cl *metrics.CustomLabels, key workload.Reference, wInfo *workload.Info) {
	metrics.TrackWorkload(cl, v.trackerOf(key), wInfo.Obj)
}

// trackerOf returns the label counts of the Parent key, and creates them when they are missing.
func (v variantLabelCounts) trackerOf(key workload.Reference) *metrics.LabelValsTracker {
	tracker, ok := v[key]
	if !ok {
		tracker = metrics.NewLabelValsTracker()
		v[key] = tracker
	}
	return tracker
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

// parentLabelVals returns the label values that the Parent key counts under, which are those of the Parent Workload.
// When the Parent Workload is unknown, they are the smallest label set of its Variants, so the choice does not depend on map order.
func parentLabelVals(parents *parentLabels, key workload.Reference, variants *metrics.LabelValsTracker) []string {
	if vals, known := parents.get(key); known {
		return vals
	}
	chosen, found := metrics.EmptyValsSet(), false
	for labelVals, n := range variants.Iter() {
		if n > 0 && (!found || slices.Compare(labelVals.OrderedList(), chosen.OrderedList()) < 0) {
			chosen, found = labelVals, true
		}
	}
	return slices.Clone(chosen.OrderedList())
}

// parentCounts counts each Parent with pending Variants once, in one status and under one label set, like variantExcess counts it in the totals.
// It keeps the label counts of the pending Variants of each Parent.
// It recounts a Parent whenever they or its label values change, so a read is a copy rather than a walk over the Parents.
// It counts nothing unless Workload custom labels are configured.
type parentCounts struct {
	customLabels *metrics.CustomLabels
	// parentLabels holds the label values of the Parent Workloads, and may be nil.
	parentLabels *parentLabels
	// activeLabels and inadmissibleLabels count the pending Variants of each Parent per label set.
	// The active Variants include the inflight ones.
	activeLabels, inadmissibleLabels variantLabelCounts
	// counted keeps the status and the label values that each Parent counts under.
	counted map[workload.Reference]countedParent
	// activeParents and inadmissibleParents count the Parents per label set.
	// They keep a zero count for every label set a Parent has counted under.
	activeParents, inadmissibleParents *metrics.LabelValsTracker
	// activeVariants and inadmissibleVariants count the Variants of all Parents per label set.
	// The active Variants include the inflight ones.
	activeVariants, inadmissibleVariants *metrics.LabelValsTracker
}

// countedParent is the status and the label values that a Parent counts under.
type countedParent struct {
	active    bool
	labelVals []string
}

// newParentCounts returns empty counts, whose Parents count under the label values in parents, which may be nil.
func newParentCounts(cl *metrics.CustomLabels, parents *parentLabels) *parentCounts {
	return &parentCounts{
		customLabels:         cl,
		parentLabels:         parents,
		activeLabels:         make(variantLabelCounts),
		inadmissibleLabels:   make(variantLabelCounts),
		counted:              make(map[workload.Reference]countedParent),
		activeParents:        metrics.NewLabelValsTracker(),
		inadmissibleParents:  metrics.NewLabelValsTracker(),
		activeVariants:       metrics.NewLabelValsTracker(),
		inadmissibleVariants: metrics.NewLabelValsTracker(),
	}
}

func (t *parentCounts) labels(active bool) variantLabelCounts {
	if active {
		return t.activeLabels
	}
	return t.inadmissibleLabels
}

func (t *parentCounts) parents(active bool) *metrics.LabelValsTracker {
	if active {
		return t.activeParents
	}
	return t.inadmissibleParents
}

func (t *parentCounts) variants(active bool) *metrics.LabelValsTracker {
	if active {
		return t.activeVariants
	}
	return t.inadmissibleVariants
}

// track counts the pending Variant wInfo, which is active or inflight when active is true, and recounts its Parent.
// It ignores wInfo when it is not a ConcurrentAdmission Variant or Workload custom labels are not configured.
func (t *parentCounts) track(active bool, wInfo *workload.Info) {
	if key := t.countVariant(active, wInfo); key != "" {
		t.refresh(key)
	}
}

// countVariant counts the pending Variant wInfo like track, but leaves its Parent to be recounted by the caller.
// It returns the key of the Parent, or an empty key when it ignored wInfo.
func (t *parentCounts) countVariant(active bool, wInfo *workload.Info) workload.Reference {
	key := variantParentKey(wInfo)
	if key == "" || !t.customLabels.KindConfigured(config.SourceKindWorkload) {
		return ""
	}
	// Extracting the label values allocates, so they are extracted once for both counts.
	vals := t.customLabels.MakeValsSet(config.SourceKindWorkload, wInfo.Obj.Labels, wInfo.Obj.Annotations)
	t.labels(active).trackerOf(key).Incr(vals)
	t.variants(active).Incr(vals)
	return key
}

// refreshAll recounts every Parent with pending Variants, after they were counted by countVariant.
// A Parent with both active and inadmissible Variants is recounted twice, with the same result.
func (t *parentCounts) refreshAll() {
	for key := range t.activeLabels {
		t.refresh(key)
	}
	for key := range t.inadmissibleLabels {
		t.refresh(key)
	}
}

// untrack reverts track.
func (t *parentCounts) untrack(active bool, wInfo *workload.Info) {
	key := variantParentKey(wInfo)
	if key == "" || !t.customLabels.KindConfigured(config.SourceKindWorkload) {
		return
	}
	vals := t.customLabels.MakeValsSet(config.SourceKindWorkload, wInfo.Obj.Labels, wInfo.Obj.Annotations)
	labels := t.labels(active)
	if tracker, ok := labels[key]; ok {
		tracker.Decr(vals)
		// The Parent key is forgotten once none of its Variants is counted.
		if tracker.Total() == 0 {
			delete(labels, key)
		}
	}
	t.variants(active).Decr(vals)
	t.refresh(key)
}

// refresh recounts the Parent key from the label values of its Parent Workload and the label counts of its pending Variants.
// The Parent is active when any of its Variants is active or inflight, inadmissible when only inadmissible ones are pending, and not counted otherwise.
func (t *parentCounts) refresh(key workload.Reference) {
	if old, ok := t.counted[key]; ok {
		t.parents(old.active).Add(metrics.ValsSetFrom(old.labelVals), -1)
		delete(t.counted, key)
	}
	isActive, variants := true, t.activeLabels[key]
	if variants == nil {
		isActive, variants = false, t.inadmissibleLabels[key]
		if variants == nil {
			return
		}
	}
	labelVals := parentLabelVals(t.parentLabels, key, variants)
	t.counted[key] = countedParent{active: isActive, labelVals: labelVals}
	t.parents(isActive).Add(metrics.ValsSetFrom(labelVals), 1)
}

// replaceVariants replaces, in the active and inadmissible trackers, the counted Variants with their Parents.
// The trackers must count the same Variants, so no count drops below zero.
func (t *parentCounts) replaceVariants(active, inadmissible *metrics.LabelValsTracker) {
	subtractCounts(active, t.activeVariants)
	subtractCounts(inadmissible, t.inadmissibleVariants)
	active.Merge(t.activeParents)
	inadmissible.Merge(t.inadmissibleParents)
}

// parentLabels keeps the Workload custom label values of the ConcurrentAdmission Parents that the queue manager has seen.
type parentLabels struct {
	sync.RWMutex
	// byParent holds the label values of each Parent in the order of the custom label definitions.
	// A stored slice is replaced and never modified, so get returns it without a copy.
	byParent map[workload.Reference][]string
}

func newParentLabels() *parentLabels {
	return &parentLabels{byParent: make(map[workload.Reference][]string)}
}

// store records the label values of the Parent wl and returns whether they changed.
func (p *parentLabels) store(cl *metrics.CustomLabels, wl *kueue.Workload) bool {
	vals := cl.MakeValsSet(config.SourceKindWorkload, wl.Labels, wl.Annotations)
	// OrderedList points into vals, so the stored values are a copy.
	labelVals := slices.Clone(vals.OrderedList())
	key := workload.Key(wl)
	p.Lock()
	defer p.Unlock()
	old, known := p.byParent[key]
	p.byParent[key] = labelVals
	return !known || !slices.Equal(old, labelVals)
}

// delete forgets the label values of the Parent key and returns whether they were known.
func (p *parentLabels) delete(key workload.Reference) bool {
	p.Lock()
	defer p.Unlock()
	_, ok := p.byParent[key]
	delete(p.byParent, key)
	return ok
}

// get returns the label values of the Parent key and whether the Parent is known.
func (p *parentLabels) get(key workload.Reference) ([]string, bool) {
	if p == nil {
		return nil, false
	}
	p.RLock()
	defer p.RUnlock()
	vals, known := p.byParent[key]
	return vals, known
}
