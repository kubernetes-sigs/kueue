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
	"slices"
	"testing"

	"github.com/go-logr/logr"

	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
)

// fakeCursor is a segmentCursor over a fixed list of members.
type fakeCursor struct {
	members []bandMember
	pos     int
}

func (c *fakeCursor) Reset() {
	c.pos = 0
}

func (c *fakeCursor) save() func() {
	pos := c.pos
	return func() { c.pos = pos }
}

func (c *fakeCursor) top(bool) (bandMember, bool) {
	if c.pos >= len(c.members) {
		return bandMember{}, false
	}
	return c.members[c.pos], true
}

func (c *fakeCursor) next(bool) {
	c.pos++
}

// member returns a bandMember for a workload of the given ClusterQueue, priority
// and segment.
func member(t *testing.T, name, clusterQueue string, priority int32, segment int) bandMember {
	t.Helper()
	info := candidateInfo(t, name, clusterQueue, priority)
	return bandMember{wl: info, reason: "test", segment: segment}
}

// collectBands walks the bands, reading every candidate of each band, and
// returns their names.
func collectBands(cursor segmentCursor, log logr.Logger, borrow bool) [][]string {
	var bands [][]string
	for band := range iterBands(cursor, log, borrow) {
		var names []string
		for wl, _ := range band.Candidates {
			names = append(names, wl.Obj.Name)
		}
		bands = append(bands, names)
	}
	return bands
}

func TestIterBands(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)

	cases := map[string]struct {
		members []bandMember
		want    [][]string
	}{
		"no candidates": {
			members: nil,
			want:    nil,
		},
		"candidates that match stay in one band": {
			members: []bandMember{
				member(t, "a", preemptorCQName, 1, 0),
				member(t, "b", preemptorCQName, 1, 0),
				member(t, "c", preemptorCQName, 1, 0),
			},
			want: [][]string{{"a", "b", "c"}},
		},
		"a segment change starts a new band": {
			members: []bandMember{
				member(t, "a", preemptorCQName, 1, 0),
				member(t, "b", preemptorCQName, 1, 1),
				member(t, "c", preemptorCQName, 1, 1),
			},
			want: [][]string{{"a"}, {"b", "c"}},
		},
		"a priority change starts a new band": {
			members: []bandMember{
				member(t, "a", preemptorCQName, 1, 0),
				member(t, "b", preemptorCQName, 2, 0),
				member(t, "c", preemptorCQName, 1, 0),
			},
			want: [][]string{{"a"}, {"b"}, {"c"}},
		},
		"a segment change and a priority change start a new band": {
			members: []bandMember{
				member(t, "a", preemptorCQName, 1, 0),
				member(t, "b", preemptorCQName, 1, 0),
				member(t, "c", preemptorCQName, 1, 3),
				member(t, "d", preemptorCQName, 2, 3),
			},
			want: [][]string{{"a", "b"}, {"c"}, {"d"}},
		},
		"the ClusterQueue does not split a band": {
			members: []bandMember{
				member(t, "a", preemptorCQName, 1, 0),
				member(t, "b", otherCQName, 1, 0),
				member(t, "c", preemptorCQName, 1, 0),
			},
			want: [][]string{{"a", "b", "c"}},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := collectBands(&fakeCursor{members: tc.members}, log, false)
			if !slices.EqualFunc(got, tc.want, slices.Equal) {
				t.Errorf("bands = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestIterBandsWalk covers how the consumer's interaction with Band.Candidates
// affects the outer iteration: a band may be walked fully, partially, several
// times, or not at all, and stopping early must end the outer iteration.
func TestIterBandsWalk(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)

	// Three bands: [a, b] (segment 0, priority 1), [c] (segment 0, priority 2)
	// and [d, e] (segment 1, priority 2).
	members := []bandMember{
		member(t, "a", preemptorCQName, 1, 0),
		member(t, "b", preemptorCQName, 1, 0),
		member(t, "c", preemptorCQName, 2, 0),
		member(t, "d", preemptorCQName, 2, 1),
		member(t, "e", preemptorCQName, 2, 1),
	}

	cases := map[string]struct {
		// walks is how many times the consumer walks each band, in band order.
		walks []int
		// limits is how many candidates each walk takes, in walk order. Zero
		// takes the whole band.
		limits []int
		// stopAfter is the number of bands the consumer reads; zero reads all.
		stopAfter int
		want      [][]string
	}{
		"every band walked in full": {
			walks: []int{1, 1, 1},
			want:  [][]string{{"a", "b"}, {"c"}, {"d", "e"}},
		},
		"a band walked twice restarts at its head": {
			walks: []int{2, 1, 1},
			want:  [][]string{{"a", "b"}, {"a", "b"}, {"c"}, {"d", "e"}},
		},
		"the last band walked twice restarts at its head": {
			walks: []int{1, 1, 2},
			want:  [][]string{{"a", "b"}, {"c"}, {"d", "e"}, {"d", "e"}},
		},
		"a walk that stops at the head leaves the rest to the next band": {
			walks:  []int{1, 1, 1},
			limits: []int{1, 0, 0},
			want:   [][]string{{"a"}, {"c"}, {"d", "e"}},
		},
		"a band skipped without walking does not shift the next band": {
			walks: []int{0, 1, 1},
			want:  [][]string{{"c"}, {"d", "e"}},
		},
		"a second walk restarts at the head after a partial one": {
			walks:  []int{2, 1, 1},
			limits: []int{1, 0, 0, 0},
			want:   [][]string{{"a"}, {"a", "b"}, {"c"}, {"d", "e"}},
		},
		"stopping after the first band yields no later bands": {
			walks:     []int{1, 1, 1},
			stopAfter: 1,
			want:      [][]string{{"a", "b"}},
		},
		"stopping after the second band yields no later bands": {
			walks:     []int{1, 1, 1},
			stopAfter: 2,
			want:      [][]string{{"a", "b"}, {"c"}},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var got [][]string
			bands, walkIdx := 0, 0
			for band := range iterBands(&fakeCursor{members: members}, log, false) {
				walks := 0
				if bands < len(tc.walks) {
					walks = tc.walks[bands]
				}
				for range walks {
					limit := 0
					if walkIdx < len(tc.limits) {
						limit = tc.limits[walkIdx]
					}
					walkIdx++
					var names []string
					for wl, _ := range band.Candidates {
						if limit > 0 && len(names) == limit {
							break
						}
						names = append(names, wl.Obj.Name)
					}
					got = append(got, names)
				}
				bands++
				if tc.stopAfter > 0 && bands == tc.stopAfter {
					break
				}
			}
			if !slices.EqualFunc(got, tc.want, slices.Equal) {
				t.Errorf("walked candidates = %v, want %v", got, tc.want)
			}
			if tc.stopAfter > 0 && bands != tc.stopAfter {
				t.Errorf("bands read = %d, want %d", bands, tc.stopAfter)
			}
		})
	}
}
