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

package workload

import (
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"k8s.io/component-base/featuregate"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestParsePartialScaleUpMinStartCount(t *testing.T) {
	testCases := map[string]struct {
		annotations map[string]string
		want        *int32
		wantErr     error
	}{
		"annotation absent": {
			annotations: map[string]string{"other": "1"},
		},
		"zero": {
			annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "0"},
			want:        new(int32(0)),
		},
		"positive value": {
			annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "3"},
			want:        new(int32(3)),
		},
		"negative value": {
			annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "-1"},
			wantErr:     errInvalidPartialScaleUpMinStartCount,
		},
		"not an integer": {
			annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "abc"},
			wantErr:     errInvalidPartialScaleUpMinStartCount,
		},
		"empty value": {
			annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: ""},
			wantErr:     errInvalidPartialScaleUpMinStartCount,
		},
		"outside the int32 range": {
			annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "2147483648"},
			wantErr:     errInvalidPartialScaleUpMinStartCount,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			got, err := ParsePartialScaleUpMinStartCount(tc.annotations)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("ParsePartialScaleUpMinStartCount() error mismatch (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("ParsePartialScaleUpMinStartCount() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestPartialScaleUpMinStartCount(t *testing.T) {
	testCases := map[string]struct {
		podSet        *kueue.PodSet
		want          int32
		wantErrorLogs int
	}{
		"annotation absent": {
			podSet: utiltestingapi.MakePodSet("workers", 5).Obj(),
			want:   5,
		},
		"below count": {
			podSet: utiltestingapi.MakePodSet("workers", 5).
				Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "2"}).
				Obj(),
			want: 2,
		},
		"above count": {
			podSet: utiltestingapi.MakePodSet("workers", 5).
				Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "8"}).
				Obj(),
			want: 5,
		},
		"zero": {
			podSet: utiltestingapi.MakePodSet("workers", 5).
				Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "0"}).
				Obj(),
			want: 0,
		},
		"malformed": {
			podSet: utiltestingapi.MakePodSet("workers", 5).
				Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "abc"}).
				Obj(),
			want:          5,
			wantErrorLogs: 1,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			var errorLogs int
			log := funcr.New(func(_, args string) {
				if strings.Contains(args, "Failed to parse partial scale-up min-start-count annotation") {
					errorLogs++
				}
			}, funcr.Options{})
			wl := utiltestingapi.MakeWorkload("wl", "ns").PodSets(*tc.podSet).Obj()
			got := PartialScaleUpMinStartCount(log, wl, &wl.Spec.PodSets[0])
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("PartialScaleUpMinStartCount() mismatch (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantErrorLogs, errorLogs); diff != "" {
				t.Errorf("Unexpected number of error logs (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestIsElasticPartialScaleUp(t *testing.T) {
	testCases := map[string]struct {
		workload     *kueue.Workload
		featureGates map[featuregate.Feature]bool
		want         bool
	}{
		"partial strategy": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Annotation(constants.ElasticJobAnnotation, "true").
				Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
				Obj(),
			want: true,
		},
		"partial strategy with the feature gate disabled": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Annotation(constants.ElasticJobAnnotation, "true").
				Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: false},
		},
		"partial strategy on a non-elastic workload": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
				Obj(),
		},
		"atomic strategy": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Annotation(constants.ElasticJobAnnotation, "true").
				Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyAtomic).
				Obj(),
		},
		"elastic workload with a minimum count and no strategy": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Annotation(constants.ElasticJobAnnotation, "true").
				PodSets(*utiltestingapi.MakePodSet("workers", 5).SetMinimumCount(2).Obj()).
				Obj(),
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp, true)
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			if diff := cmp.Diff(tc.want, IsElasticPartialScaleUp(tc.workload)); diff != "" {
				t.Errorf("IsElasticPartialScaleUp() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}
