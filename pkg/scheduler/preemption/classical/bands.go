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

package classical

import (
	"iter"

	"github.com/go-logr/logr"

	"sigs.k8s.io/kueue/pkg/util/priority"
	"sigs.k8s.io/kueue/pkg/workload"
)

// Band is a group of consecutive candidates that partial preemption may shrink
// together. It is narrower than a segment: the candidates must also have the
// same effective priority, so that a shrink cannot make the strategy reorder
// them.
type Band struct {
	// Candidates walks the candidates of the band, restarting at its head on
	// every call.
	Candidates iter.Seq2[*workload.Info, string]
}

// bandMember is a candidate as the cursor returns it.
type bandMember struct {
	wl *workload.Info
	// reason is the preemption reason of the candidate.
	reason string
	// segment is the segment of the candidate.
	segment int
}

// segmentCursor is what iterBands needs from a candidate iterator: a position
// that it can rewind to, so that a band can be walked more than once without
// materializing it.
type segmentCursor interface {
	Reset()
	// save returns a function restoring the position the cursor had when save
	// was called.
	save() func()
	// top returns the candidate at the cursor without consuming it. Candidates
	// that cannot be returned are skipped.
	top(borrow bool) (bandMember, bool)
	// next consumes the candidate that top returned.
	next(borrow bool)
}

// bandMatcher decides which candidates belong to the band whose head it was
// built from.
type bandMatcher struct {
	log     logr.Logger
	segment int
	// priority is the effective priority of the band head.
	priority int64
}

func newBandMatcher(log logr.Logger, first bandMember) bandMatcher {
	return bandMatcher{
		log:      log,
		segment:  first.segment,
		priority: priority.EffectivePriority(log, first.wl.Obj),
	}
}

func (b bandMatcher) admit(m bandMember) bool {
	return m.segment == b.segment && priority.EffectivePriority(b.log, m.wl.Obj) == b.priority
}

// iterBands splits the candidates of the cursor into bands, in the order in
// which the cursor returns them.
func iterBands(cursor segmentCursor, log logr.Logger, borrow bool) iter.Seq[Band] {
	return func(yield func(Band) bool) {
		cursor.Reset()
		for {
			head, ok := cursor.top(borrow)
			if !ok {
				return
			}
			restoreBandStart := cursor.save()
			matcher := newBandMatcher(log, head)
			walk := func(yieldCandidate func(*workload.Info, string) bool) {
				for {
					m, ok := cursor.top(borrow)
					if !ok || !matcher.admit(m) {
						return
					}
					cursor.next(borrow)
					if yieldCandidate != nil && !yieldCandidate(m.wl, m.reason) {
						return
					}
				}
			}
			band := Band{
				Candidates: func(yieldCandidate func(*workload.Info, string) bool) {
					restoreBandStart()
					walk(yieldCandidate)
				},
			}
			if !yield(band) {
				return
			}
			// Consume the rest of the band, whether the consumer walked it or not.
			walk(nil)
		}
	}
}
