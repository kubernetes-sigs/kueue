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

package checker

import (
	"flag"
	"fmt"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"sigs.k8s.io/yaml"

	"sigs.k8s.io/kueue/test/performance/scheduler/runner/recorder"
	"sigs.k8s.io/kueue/test/performance/scheduler/runner/stats"
)

var (
	summaryFile  = flag.String("summary", "", "the runner summary report")
	cmdStatsFile = flag.String("cmdStats", "", "command stats yaml file")
	rangeFile    = flag.String("range", "", "expectations range file")
)

type RangeSpec struct {
	Cmd struct {
		MaxWallMs int64 `json:"maxWallMs"`
	} `json:"cmd"`
	ClusterQueueClassesMinUsage      map[string]float64 `json:"clusterQueueClassesMinUsage"`
	WlClassesMaxAvgTimeToAdmissionMs map[string]int64   `json:"wlClassesMaxAvgTimeToAdmissionMs"`
}

func TestScalability(t *testing.T) {
	summaryBytes, err := os.ReadFile(*summaryFile)
	if err != nil {
		t.Fatalf("Unable to read summary: %s", err)
	}

	summary := recorder.Summary{}

	err = yaml.UnmarshalStrict(summaryBytes, &summary)
	if err != nil {
		t.Fatalf("Unable to unmarshal summary: %s", err)
	}

	cmdStatsBytes, err := os.ReadFile(*cmdStatsFile)
	if err != nil {
		t.Fatalf("Unable to read command stats: %s", err)
	}

	cmdStats := stats.CmdStats{}
	err = yaml.UnmarshalStrict(cmdStatsBytes, &cmdStats)
	if err != nil {
		t.Fatalf("Unable to unmarshal command stats: %s", err)
	}

	rangeBytes, err := os.ReadFile(*rangeFile)
	if err != nil {
		t.Fatalf("Unable to read range spec: %s", err)
	}

	rangeSpec := RangeSpec{}
	err = yaml.UnmarshalStrict(rangeBytes, &rangeSpec)
	if err != nil {
		t.Fatalf("Unable to unmarshal range spec: %s", err)
	}

	for _, failure := range validateSummary(summary, rangeSpec) {
		t.Error(failure)
	}

	t.Run("CommandStats", func(t *testing.T) {
		if cmdStats.WallMs > rangeSpec.Cmd.MaxWallMs {
			t.Errorf("Wall time %dms is greater than maximum expected %dms", cmdStats.WallMs, rangeSpec.Cmd.MaxWallMs)
		}
	})

	t.Run("ClusterQueueClasses", func(t *testing.T) {
		for c, cqcSummary := range summary.ClusterQueueClasses {
			t.Run(c, func(t *testing.T) {
				expected, found := rangeSpec.ClusterQueueClassesMinUsage[c]
				if !found {
					t.Fatalf("Unexpected class")
				}
				elapsedMs := cqcSummary.LastEventTime.Sub(cqcSummary.FirstEventTime).Milliseconds()
				if cqcSummary.NominalQuota == 0 || elapsedMs == 0 {
					t.Fatalf("Invalid data: NominalQuota=%d, elapsedMs=%d", cqcSummary.NominalQuota, elapsedMs)
				}
				actual := float64(cqcSummary.CPUUsed) * 100 / (float64(cqcSummary.NominalQuota) * float64(elapsedMs))
				if actual < expected {
					t.Errorf("Usage %.2f%% is less then expected %.2f%%", actual, expected)
				}
			})
		}
	})

	t.Run("WorkloadClasses", func(t *testing.T) {
		for c, wlcSummary := range summary.WorkloadClasses {
			t.Run(c, func(t *testing.T) {
				expected, found := rangeSpec.WlClassesMaxAvgTimeToAdmissionMs[c]
				if !found {
					t.Fatalf("Unexpected class")
				}
				if wlcSummary.AverageTimeToAdmissionMs > expected {
					t.Errorf("Average wait for admission %dms is more then expected %dms", wlcSummary.AverageTimeToAdmissionMs, expected)
				}
			})
		}
	})
}

// validateSummary lists what makes the summary an incomplete measurement. The class
// subtests only visit the classes in the summary, so a missing class passes them.
func validateSummary(summary recorder.Summary, rangeSpec RangeSpec) []string {
	var failures []string
	if summary.DroppedWLEvents > 0 {
		failures = append(failures, fmt.Sprintf("The recorder dropped %d workload events", summary.DroppedWLEvents))
	}
	for _, c := range slices.Sorted(maps.Keys(rangeSpec.ClusterQueueClassesMinUsage)) {
		if _, found := summary.ClusterQueueClasses[c]; !found {
			failures = append(failures, "Missing ClusterQueue class "+c)
		}
	}
	for _, c := range slices.Sorted(maps.Keys(rangeSpec.WlClassesMaxAvgTimeToAdmissionMs)) {
		if _, found := summary.WorkloadClasses[c]; !found {
			failures = append(failures, "Missing Workload class "+c)
		}
	}
	return failures
}

func TestValidateSummary(t *testing.T) {
	rangeSpec := RangeSpec{
		ClusterQueueClassesMinUsage:      map[string]float64{"cq": 50},
		WlClassesMaxAvgTimeToAdmissionMs: map[string]int64{"large": 1000, "small": 1000},
	}
	testCases := map[string]struct {
		summary recorder.Summary
		want    []string
	}{
		"a summary with every class passes": {
			summary: recorder.Summary{
				ClusterQueueClasses: map[string]*recorder.CQGroupSummary{"cq": {}},
				WorkloadClasses:     map[string]*recorder.WorkloadsClassSummary{"large": {}, "small": {}},
			},
		},
		"a summary without classes fails for each class": {
			want: []string{"Missing ClusterQueue class cq", "Missing Workload class large", "Missing Workload class small"},
		},
		"a missing ClusterQueue class fails": {
			summary: recorder.Summary{
				WorkloadClasses: map[string]*recorder.WorkloadsClassSummary{"large": {}, "small": {}},
			},
			want: []string{"Missing ClusterQueue class cq"},
		},
		"a missing Workload class fails": {
			summary: recorder.Summary{
				ClusterQueueClasses: map[string]*recorder.CQGroupSummary{"cq": {}},
				WorkloadClasses:     map[string]*recorder.WorkloadsClassSummary{"large": {}},
			},
			want: []string{"Missing Workload class small"},
		},
		"dropped workload events fail": {
			summary: recorder.Summary{
				ClusterQueueClasses: map[string]*recorder.CQGroupSummary{"cq": {}},
				WorkloadClasses:     map[string]*recorder.WorkloadsClassSummary{"large": {}, "small": {}},
				DroppedWLEvents:     3,
			},
			want: []string{"The recorder dropped 3 workload events"},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, validateSummary(tc.summary, rangeSpec)); diff != "" {
				t.Errorf("Unexpected failures (-want,+got):\n%s", diff)
			}
		})
	}
}
