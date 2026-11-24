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

package metrics

import (
	"iter"
	"maps"
	"slices"
	"sync"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utilmaps "sigs.k8s.io/kueue/pkg/util/maps"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
)

const MaxCustomLabelsForSourceKind = 6

// CustomLabels holds mutable state for custom metric labels.
type CustomLabels struct {
	m map[configapi.SourceKind]*SourceKindLabelStore
}

// Stores metadata and values for a set of custom labels defined for a source kind.
type SourceKindLabelStore struct {
	labelNames []string
	labelSpecs []configapi.ControllerMetricsCustomLabel
	values     *utilmaps.SyncMap[string, []string]
}

func WorkloadCustomLabelSources(entries []configapi.ControllerMetricsCustomLabel) (labels, annotations sets.Set[string]) {
	labels, annotations = sets.New[string](), sets.New[string]()
	for _, entry := range entries {
		if ptr.Deref(entry.SourceKind, configapi.DefaultCustomMetricLabelSourceKind) != configapi.SourceKindWorkload {
			continue
		}
		switch {
		case entry.SourceAnnotationKey != "":
			annotations.Insert(entry.SourceAnnotationKey)
		case entry.SourceLabelKey != "":
			labels.Insert(entry.SourceLabelKey)
		default:
			labels.Insert(entry.Name)
		}
	}
	return
}

func NewCustomLabels(entries []configapi.ControllerMetricsCustomLabel) *CustomLabels {
	if !features.Enabled(features.CustomMetricLabels) || len(entries) == 0 {
		return nil
	}

	requestedKinds := sets.New[configapi.SourceKind]()
	for _, entry := range entries {
		requestedKinds.Insert(ptr.Deref(entry.SourceKind, configapi.DefaultCustomMetricLabelSourceKind))
	}

	cl := &CustomLabels{m: make(map[configapi.SourceKind]*SourceKindLabelStore)}
	for kind := range requestedKinds {
		cl.m[kind] = newSourceKindLabelStore(kind, entries)
	}

	InitMetricVectors(cl)
	return cl
}

// LabelNames returns the computed metric label names (e.g. "custom_team")
// for the requested set of sources.
// The labels are ordered by source kind then by the order of definition in the config.
func (cl *CustomLabels) LabelNames(srcs ...configapi.SourceKind) []string {
	if !cl.enabled() || len(srcs) == 0 {
		return nil
	}

	labels := make([]string, 0)
	for store := range cl.labelStoreIter(srcs) {
		labels = append(labels, store.labelNames...)
	}

	if len(labels) == 0 {
		return nil
	}
	return labels
}

func (cl *CustomLabels) KindConfigured(kind configapi.SourceKind) (isConfigured bool) {
	if !cl.enabled() {
		return
	}
	_, isConfigured = cl.m[kind]
	return
}

// AllLabelsHaveTrackedValues reports whether kind has custom labels and every
// one of them has a non-empty trackedValues list, which bounds the values its
// series can carry. It returns false when CustomMetricLabels is disabled.
// Callers do not need to check Workload labels, because validation requires
// trackedValues for them.
func (cl *CustomLabels) AllLabelsHaveTrackedValues(kind configapi.SourceKind) bool {
	if !cl.enabled() || cl.m[kind] == nil {
		return false
	}
	for _, spec := range cl.m[kind].labelSpecs {
		if len(spec.TrackedValues) == 0 {
			return false
		}
	}
	return true
}

func (cl *CustomLabels) MakeValsSet(kind configapi.SourceKind, labels, annotations map[string]string) (ls labelValsSet) {
	if !cl.enabled() || cl.m[kind] == nil {
		return EmptyValsSet()
	}
	vals := cl.m[kind].extractValues(labels, annotations)
	ls.size = copy(ls.vals[:], vals)
	return
}

// CombineLabelValues returns a combined list of label values from the provided map,
// appended in SourceKind order.
func (cl *CustomLabels) CombineLabelValues(valuesPerSrc map[configapi.SourceKind][]string) (combined []string) {
	if !cl.enabled() || len(valuesPerSrc) == 0 {
		return
	}

	for _, kind := range cl.labelStoreIter(sets.KeySet(valuesPerSrc).UnsortedList()) {
		combined = append(combined, valuesPerSrc[kind]...)
	}
	return
}

// WithWorkloadValues returns combined label values for kind and Workload in SourceKind order.
func (cl *CustomLabels) WithWorkloadValues(kind configapi.SourceKind, values []string, wl labelValsSet) []string {
	return cl.CombineLabelValues(map[configapi.SourceKind][]string{
		kind:                         values,
		configapi.SourceKindWorkload: wl.OrderedList(),
	})
}

func (cl *CustomLabels) UpdateRequired(kind configapi.SourceKind, ref string, labels, annotations map[string]string) bool {
	if !cl.enabled() {
		return false
	}
	store, supported := cl.m[kind]
	if !supported {
		return false
	}
	return !slices.Equal(
		store.get(ref),
		store.extractValues(labels, annotations),
	)
}

// ValuesChanged returns true if the extracted custom label values differ between old and new labels/annotations.
func (cl *CustomLabels) ValuesChanged(kind configapi.SourceKind, oldLabels, oldAnnotations, newLabels, newAnnotations map[string]string) bool {
	if !cl.enabled() {
		return false
	}
	store, supported := cl.m[kind]
	if !supported || store == nil {
		return false
	}
	return !slices.Equal(
		store.extractValues(oldLabels, oldAnnotations),
		store.extractValues(newLabels, newAnnotations),
	)
}

func (cl *CustomLabels) Store(kind configapi.SourceKind, ref string, labels, annotations map[string]string) bool {
	if !cl.enabled() || cl.m[kind] == nil {
		return false
	}
	_, changed := cl.m[kind].store(ref, labels, annotations)
	return changed
}

// Swap stores the values for ref like Store, and also returns the values it
// replaced, keyed by their metric label names (e.g. "custom_team"). Labels
// with no previous value map to "". Reading and storing happen in one step,
// so no other store can come between them.
func (cl *CustomLabels) Swap(kind configapi.SourceKind, ref string, labels, annotations map[string]string) (old map[string]string, changed bool) {
	if !cl.enabled() || cl.m[kind] == nil {
		return nil, false
	}
	store := cl.m[kind]
	oldVals, changed := store.store(ref, labels, annotations)
	old = make(map[string]string, len(store.labelNames))
	for i, name := range store.labelNames {
		old[name] = oldVals[i]
	}
	return old, changed
}

func (cl *CustomLabels) Get(kind configapi.SourceKind, ref string) []string {
	if !cl.enabled() {
		return nil
	}
	return cl.GetFor(map[configapi.SourceKind]string{kind: ref})
}

// GetFor returns a list of label values, ordered by source kind then by the order of definition in the config.
func (cl *CustomLabels) GetFor(sourceMap map[configapi.SourceKind]string) []string {
	if !cl.enabled() || len(sourceMap) == 0 {
		return nil
	}

	vals := make([]string, 0)
	srcs := sets.KeySet(sourceMap).UnsortedList()
	for store, kind := range cl.labelStoreIter(srcs) {
		vals = append(vals, store.get(sourceMap[kind])...)
	}
	if len(vals) == 0 {
		return nil
	}
	return vals
}

func (cl *CustomLabels) Delete(kind configapi.SourceKind, ref string) {
	if !cl.enabled() || cl.m[kind] == nil {
		return
	}
	cl.m[kind].delete(ref)
}

// StoredRefsForTest returns the object references currently held in the
// in-memory label value cache for kind, in unspecified order. Exported only
// for testing, so that packages driving the caches and controllers can assert
// that cached label values are dropped once the source object is deleted.
func (cl *CustomLabels) StoredRefsForTest(kind configapi.SourceKind) []string {
	if !cl.enabled() || cl.m[kind] == nil {
		return nil
	}
	return cl.m[kind].values.Keys()
}

func (cl *CustomLabels) enabled() bool {
	return cl != nil && features.Enabled(features.CustomMetricLabels)
}

func (cl *CustomLabels) labelStoreIter(srcs []configapi.SourceKind) iter.Seq2[*SourceKindLabelStore, configapi.SourceKind] {
	orderedSrcs := slices.Clone(srcs)
	slices.Sort(orderedSrcs)
	orderedSrcs = slices.Compact(orderedSrcs)
	return func(yield func(*SourceKindLabelStore, configapi.SourceKind) bool) {
		for _, kind := range orderedSrcs {
			if store, ok := cl.m[kind]; ok {
				if !yield(store, kind) {
					return
				}
			}
		}
	}
}

func newSourceKindLabelStore(sourceKind configapi.SourceKind, labelSpecs []configapi.ControllerMetricsCustomLabel) *SourceKindLabelStore {
	names, specs := parseLabels(sourceKind, labelSpecs)
	return &SourceKindLabelStore{
		labelNames: names,
		labelSpecs: specs,
		values:     utilmaps.NewSyncMap[string, []string](0),
	}
}

func parseLabels(targetKind configapi.SourceKind, labelSpecs []configapi.ControllerMetricsCustomLabel) (names []string, specs []configapi.ControllerMetricsCustomLabel) {
	names = make([]string, 0)
	specs = make([]configapi.ControllerMetricsCustomLabel, 0)
	for _, spec := range labelSpecs {
		if spec.SourceKind == nil {
			spec.SourceKind = new(configapi.DefaultCustomMetricLabelSourceKind)
		}
		if *spec.SourceKind == targetKind {
			names = append(names, "custom_"+spec.Name)
			specs = append(specs, spec)
		}
	}
	return
}

func (s *SourceKindLabelStore) extractValues(labels, annotations map[string]string) []string {
	if s == nil {
		return nil
	}
	vals := make([]string, 0, len(s.labelNames))
	for _, l := range s.labelSpecs {
		var value string
		switch {
		case l.SourceAnnotationKey != "":
			value = annotations[l.SourceAnnotationKey]
		case l.SourceLabelKey != "":
			value = labels[l.SourceLabelKey]
		default:
			value = labels[l.Name]
		}
		if len(l.TrackedValues) == 0 || slices.Contains(l.TrackedValues, value) {
			vals = append(vals, value)
		} else {
			vals = append(vals, configapi.UntrackedCustomLabelValue)
		}
	}
	return vals
}

func (s *SourceKindLabelStore) store(key string, labels, annotations map[string]string) (old []string, changed bool) {
	newVals := s.extractValues(labels, annotations)
	old, existed := s.values.Swap(key, newVals)
	if !existed {
		return make([]string, len(s.labelNames)), false
	}
	return old, !slices.Equal(old, newVals)
}

func (s *SourceKindLabelStore) get(key string) []string {
	vals, recorded := s.values.Get(key)
	if recorded {
		return vals
	}
	return make([]string, len(s.labelNames))
}

func (s *SourceKindLabelStore) delete(key ...string) {
	for _, k := range key {
		s.values.Delete(k)
	}
}

func (cl *CustomLabels) CQStore(key kueue.ClusterQueueReference, labels, annotations map[string]string) bool {
	return cl.Store(configapi.SourceKindClusterQueue, string(key), labels, annotations)
}

func (cl *CustomLabels) CQGet(key kueue.ClusterQueueReference) []string {
	return cl.Get(configapi.SourceKindClusterQueue, string(key))
}

func (cl *CustomLabels) CQDelete(key kueue.ClusterQueueReference) {
	cl.Delete(configapi.SourceKindClusterQueue, string(key))
}

func (cl *CustomLabels) CQValuesChanged(oldLabels, oldAnnotations, newLabels, newAnnotations map[string]string) bool {
	return cl.ValuesChanged(configapi.SourceKindClusterQueue, oldLabels, oldAnnotations, newLabels, newAnnotations)
}

func (cl *CustomLabels) LQStore(key utilqueue.LocalQueueReference, labels, annotations map[string]string) bool {
	return cl.Store(configapi.SourceKindLocalQueue, string(key), labels, annotations)
}

func (cl *CustomLabels) LQGet(key utilqueue.LocalQueueReference) []string {
	return cl.Get(configapi.SourceKindLocalQueue, string(key))
}

func (cl *CustomLabels) LQDelete(key utilqueue.LocalQueueReference) {
	cl.Delete(configapi.SourceKindLocalQueue, string(key))
}

func (cl *CustomLabels) LQValuesChanged(oldLabels, oldAnnotations, newLabels, newAnnotations map[string]string) bool {
	return cl.ValuesChanged(configapi.SourceKindLocalQueue, oldLabels, oldAnnotations, newLabels, newAnnotations)
}

func (cl *CustomLabels) CohortStore(key kueue.CohortReference, labels, annotations map[string]string) bool {
	return cl.Store(configapi.SourceKindCohort, string(key), labels, annotations)
}

func (cl *CustomLabels) CohortGet(key kueue.CohortReference) []string {
	return cl.Get(configapi.SourceKindCohort, string(key))
}

func (cl *CustomLabels) CohortDelete(key kueue.CohortReference) {
	cl.Delete(configapi.SourceKindCohort, string(key))
}

// LabelValsTracker counts workloads per custom label values set.
type LabelValsTracker = valsTracker[labelValsSet]

// CQWorkloadValsTracker counts workloads per ClusterQueue and Workload custom
// label values.
type CQWorkloadValsTracker = valsTracker[CQWorkloadVals]

type valsTracker[K comparable] struct {
	sync.RWMutex
	counts map[K]int
	total  int
}

// Wrapper for a list representing values of a custom labels set.
type labelValsSet struct {
	vals [MaxCustomLabelsForSourceKind]string
	size int
}

// cqVals holds the ClusterQueue custom label values of a series. It is its own
// type so ClusterQueue values never go into a labelValsSet.
type cqVals struct {
	vals [MaxCustomLabelsForSourceKind]string
	size int
}

func cqValsFrom(vals []string) cqVals {
	var v cqVals
	v.size = copy(v.vals[:], vals)
	return v
}

// CQWorkloadVals holds the ClusterQueue and Workload custom label values of a
// series side by side.
type CQWorkloadVals struct {
	cq cqVals
	wl labelValsSet
}

// NewCQWorkloadVals pairs ClusterQueue label values with Workload label values
// from MakeValsSet.
func NewCQWorkloadVals(cq []string, wl labelValsSet) CQWorkloadVals {
	return CQWorkloadVals{cq: cqValsFrom(cq), wl: wl}
}

// WithCQ returns v with its ClusterQueue values replaced by cq.
func (v CQWorkloadVals) WithCQ(cq []string) CQWorkloadVals {
	v.cq = cqValsFrom(cq)
	return v
}

// CQ returns the ClusterQueue values of v.
func (v CQWorkloadVals) CQ() []string {
	return v.cq.vals[:v.cq.size]
}

// CQWorkloadLabelValues returns the values of v in the order of
// LabelNames(SourceKindClusterQueue, SourceKindWorkload).
func (cl *CustomLabels) CQWorkloadLabelValues(v CQWorkloadVals) []string {
	return cl.CombineLabelValues(map[configapi.SourceKind][]string{
		configapi.SourceKindClusterQueue: v.CQ(),
		configapi.SourceKindWorkload:     v.wl.OrderedList(),
	})
}

func NewLabelValsTracker() *LabelValsTracker {
	return newValsTracker[labelValsSet]()
}

func NewCQWorkloadValsTracker() *CQWorkloadValsTracker {
	return newValsTracker[CQWorkloadVals]()
}

func newValsTracker[K comparable]() *valsTracker[K] {
	return &valsTracker[K]{
		counts: make(map[K]int, 0),
		total:  0,
	}
}

func MergedTracker(a, b *LabelValsTracker) *LabelValsTracker {
	return NewLabelValsTracker().Merge(a).Merge(b)
}

func Copy[K comparable](t *valsTracker[K]) *valsTracker[K] {
	return newValsTracker[K]().Merge(t)
}

func (c *valsTracker[K]) Incr(ls K) {
	c.Add(ls, 1)
}

func (c *valsTracker[K]) Decr(ls K) {
	c.Add(ls, -1)
}

func (c *valsTracker[K]) Add(ls K, incr int) {
	c.Lock()
	defer c.Unlock()
	oldCount := c.counts[ls]
	newCount := max(0, oldCount+incr)
	c.counts[ls] = newCount
	c.total += newCount - oldCount
}

// Count returns the number of workloads tracked for the label values set ls.
func (c *valsTracker[K]) Count(ls K) int {
	c.RLock()
	defer c.RUnlock()
	return c.counts[ls]
}

func (c *valsTracker[K]) Iter() iter.Seq2[K, int] {
	return func(yield func(K, int) bool) {
		c.RLock()
		defer c.RUnlock()
		for ls, count := range c.counts {
			if !yield(ls, count) {
				return
			}
		}
	}
}

func (c *valsTracker[K]) Total() int {
	c.RLock()
	defer c.RUnlock()
	return c.total
}

// DropZeros removes the entries whose count is 0.
func (c *valsTracker[K]) DropZeros() {
	c.Lock()
	defer c.Unlock()
	maps.DeleteFunc(c.counts, func(_ K, count int) bool { return count == 0 })
}

// Merge adds the counts of other into c in place and returns c.
func (c *valsTracker[K]) Merge(other *valsTracker[K]) *valsTracker[K] {
	c.Lock()
	defer c.Unlock()

	if other == nil {
		return c
	}
	other.RLock()
	defer other.RUnlock()

	for k, v := range other.counts {
		c.counts[k] += v
	}
	c.total += other.total
	return c
}

func EmptyValsSet() labelValsSet {
	return labelValsSet{}
}

// valsSetFrom wraps a custom-label value list as a comparable set.
func valsSetFrom(vals []string) labelValsSet {
	var ls labelValsSet
	ls.size = copy(ls.vals[:], vals)
	return ls
}

func (s *labelValsSet) OrderedList() []string {
	return s.vals[:s.size]
}
