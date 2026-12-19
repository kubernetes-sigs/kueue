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

package main

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"sigs.k8s.io/kueue/test/performance/multikueue/report"
)

func TestReconnectTracker(t *testing.T) {
	origin := time.Date(2026, time.November, 17, 12, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return origin.Add(time.Duration(ms) * time.Millisecond) }
	sample := func(ms, clusterReconciles, workloadReconciles int, depth map[string]int) queueSample {
		return queueSample{at: at(ms), depth: depth, clusterReconciles: clusterReconciles, workloadReconciles: workloadReconciles}
	}

	testCases := map[string]struct {
		samples     []queueSample
		wantWindows []reconnectWindow
		wantOpen    bool
	}{
		"reconnects before the first sample are ignored": {
			samples: []queueSample{
				sample(0, 7, 100, map[string]int{"-100": 20}),
				sample(100, 7, 110, map[string]int{"-100": 0}),
			},
		},
		"window waits for the batched resync and closes when the queue is empty": {
			samples: []queueSample{
				sample(0, 3, 100, map[string]int{"0": 0}),
				sample(100, 4, 100, map[string]int{"0": 0}),
				// The queue is still empty before the events batch period elapses.
				sample(500, 4, 101, map[string]int{"0": 0}),
				sample(1200, 4, 120, map[string]int{"0": 1, "-100": 300}),
				sample(2500, 4, 400, map[string]int{"0": 0, "-100": 0}),
			},
			wantWindows: []reconnectWindow{{start: at(0), end: at(2500)}},
		},
		"empty queue after a reconnect without backlog": {
			samples: []queueSample{
				sample(0, 3, 100, nil),
				sample(100, 4, 100, nil),
				sample(2000, 4, 101, nil),
				sample(2100, 4, 102, nil),
			},
			wantWindows: []reconnectWindow{{start: at(0), end: at(2100)}},
		},
		"overlapping reconnects merge and extend the window": {
			samples: []queueSample{
				sample(0, 3, 0, nil),
				sample(100, 4, 0, map[string]int{"-100": 0}),
				sample(1500, 5, 50, map[string]int{"-100": 200}),
				sample(2600, 5, 250, map[string]int{"-100": 0}),
				sample(3500, 5, 260, map[string]int{"-100": 0}),
			},
			wantWindows: []reconnectWindow{{start: at(0), end: at(3500)}},
		},
		"window is still open while the queue drains": {
			samples: []queueSample{
				sample(0, 3, 0, nil),
				sample(100, 4, 0, nil),
				sample(5000, 4, 10, map[string]int{"0": 900}),
			},
			wantOpen: true,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			tracker := newReconnectTracker(2 * time.Second)
			for _, s := range tc.samples {
				tracker.add(s)
			}
			if diff := cmp.Diff(tc.wantWindows, tracker.closed, cmp.AllowUnexported(reconnectWindow{})); diff != "" {
				t.Errorf("closed windows (-want,+got):\n%s", diff)
			}
			if got := tracker.inWindow(); got != tc.wantOpen {
				t.Errorf("inWindow() = %t, want %t", got, tc.wantOpen)
			}
		})
	}
}

func TestClassifyProbes(t *testing.T) {
	origin := time.Date(2026, time.November, 17, 12, 0, 0, 0, time.UTC)
	at := func(s float64) time.Time { return origin.Add(time.Duration(s * float64(time.Second))) }
	probe := func(created, admitted float64) probeTiming {
		return probeTiming{createdAt: at(created), admittedAt: at(admitted)}
	}

	testCases := map[string]struct {
		probes  []probeTiming
		windows []reconnectWindow
		want    report.ProbeLatencies
	}{
		"before, during and after reconnects": {
			probes: []probeTiming{
				probe(1, 2),
				probe(5, 6),
				// Created before the window, but still pending when it starts.
				probe(9, 11),
				probe(12, 20),
				probe(20, 21),
				probe(41, 47),
				probe(50, 51.5),
			},
			windows: []reconnectWindow{
				{start: at(10), end: at(15)},
				{start: at(40), end: at(42)},
			},
			want: report.ProbeLatencies{
				BeforeReconnect: report.SummarizeDurations([]time.Duration{time.Second, time.Second}),
				DuringReconnect: report.SummarizeDurations([]time.Duration{2 * time.Second, 8 * time.Second, 6 * time.Second}),
				AfterReconnect:  report.SummarizeDurations([]time.Duration{time.Second, 1500 * time.Millisecond}),
			},
		},
		"without reconnects": {
			probes: []probeTiming{probe(1, 2)},
			want: report.ProbeLatencies{
				BeforeReconnect: report.SummarizeDurations([]time.Duration{time.Second}),
				DuringReconnect: report.SummarizeDurations(nil),
				AfterReconnect:  report.SummarizeDurations(nil),
			},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			got := classifyProbes(tc.probes, tc.windows)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("classifyProbes() (-want,+got):\n%s", diff)
			}
		})
	}
}
