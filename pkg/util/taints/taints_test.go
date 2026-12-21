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

package taints

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

func TestTaintKeyExists(t *testing.T) {
	testingTaints := []corev1.Taint{
		{
			Key:    "foo_1",
			Value:  "bar_1",
			Effect: corev1.TaintEffectNoExecute,
		},
		{
			Key:    "foo_2",
			Value:  "bar_2",
			Effect: corev1.TaintEffectNoSchedule,
		},
	}

	cases := map[string]struct {
		taintKeyToMatch string
		expectedResult  bool
	}{
		"taint key exists": {
			taintKeyToMatch: "foo_1",
			expectedResult:  true,
		},
		"taint key does not exist": {
			taintKeyToMatch: "foo_3",
			expectedResult:  false,
		},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			result := TaintKeyExists(testingTaints, c.taintKeyToMatch)

			if result != c.expectedResult {
				t.Errorf("[%s] unexpected results: %v", name, result)
			}
		})
	}
}

func TestFindUntoleratedSchedulingTaint(t *testing.T) {
	noSchedule := corev1.Taint{Key: "gpu", Value: "true", Effect: corev1.TaintEffectNoSchedule}
	noExecute := corev1.Taint{Key: "dedicated", Value: "batch", Effect: corev1.TaintEffectNoExecute}
	preferNoSchedule := corev1.Taint{Key: "soft", Value: "true", Effect: corev1.TaintEffectPreferNoSchedule}
	numericTaint := corev1.Taint{Key: "priority", Value: "10", Effect: corev1.TaintEffectNoSchedule}

	cases := map[string]struct {
		taints                    []corev1.Taint
		tolerations               []corev1.Toleration
		enableComparisonOperators bool
		wantTaint                 *corev1.Taint
	}{
		"empty taints": {},
		"ignores PreferNoSchedule taint": {
			taints: []corev1.Taint{preferNoSchedule},
		},
		"returns untolerated NoSchedule taint": {
			taints:    []corev1.Taint{preferNoSchedule, noSchedule},
			wantTaint: &noSchedule,
		},
		"returns untolerated NoExecute taint": {
			taints: []corev1.Taint{noSchedule, noExecute},
			tolerations: []corev1.Toleration{
				{Key: "gpu", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule},
			},
			wantTaint: &noExecute,
		},
		"all scheduling taints tolerated": {
			taints: []corev1.Taint{preferNoSchedule, noSchedule, noExecute},
			tolerations: []corev1.Toleration{
				{Key: "gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
				{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "batch", Effect: corev1.TaintEffectNoExecute},
			},
		},
		"comparison operator tolerated when enabled": {
			taints: []corev1.Taint{numericTaint},
			tolerations: []corev1.Toleration{
				{Key: "priority", Operator: corev1.TolerationOpGt, Value: "5", Effect: corev1.TaintEffectNoSchedule},
			},
			enableComparisonOperators: true,
		},
		"comparison operator not tolerated when disabled": {
			taints: []corev1.Taint{numericTaint},
			tolerations: []corev1.Toleration{
				{Key: "priority", Operator: corev1.TolerationOpGt, Value: "5", Effect: corev1.TaintEffectNoSchedule},
			},
			enableComparisonOperators: false,
			wantTaint:                 &numericTaint,
		},
	}

	logger := klog.Background()
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gotTaint := FindUntoleratedSchedulingTaint(logger, tc.taints, tc.tolerations, tc.enableComparisonOperators)
			if diff := cmp.Diff(tc.wantTaint, gotTaint); diff != "" {
				t.Errorf("unexpected taint (-want +got):\n%s", diff)
			}
		})
	}

	t.Run("zero allocations", func(t *testing.T) {
		taints := []corev1.Taint{preferNoSchedule, noSchedule, noExecute}
		tolerations := []corev1.Toleration{
			{Key: "gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
			{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "batch", Effect: corev1.TaintEffectNoExecute},
		}
		if allocs := testing.AllocsPerRun(100, func() {
			if taint := FindUntoleratedSchedulingTaint(logger, taints, tolerations, true); taint != nil {
				t.Fatalf("expected all taints to be tolerated, got %v", taint)
			}
		}); allocs != 0 {
			t.Errorf("expected 0 allocations when tolerated, got %v", allocs)
		}
		if allocs := testing.AllocsPerRun(100, func() {
			if taint := FindUntoleratedSchedulingTaint(logger, taints, tolerations[:1], true); taint == nil {
				t.Fatal("expected an untolerated taint")
			}
		}); allocs != 0 {
			t.Errorf("expected 0 allocations when untolerated, got %v", allocs)
		}
	})
}
