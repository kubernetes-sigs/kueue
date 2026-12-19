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

package jobframework_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/featuregate"

	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
)

var (
	templateMetaPath  = field.NewPath("spec", "template", "metadata")
	minStartCountPath = templateMetaPath.Child("annotations").Key(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation)
)

func TestValidatePartialScaleUpMinStartCount(t *testing.T) {
	testCases := map[string]struct {
		annotations  map[string]string
		featureGates map[featuregate.Feature]bool
		wantErr      field.ErrorList
	}{
		"annotation absent": {
			annotations:  map[string]string{"other": "x"},
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
		},
		"zero is valid": {
			annotations:  map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "0"},
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
		},
		"a value of any size is valid": {
			annotations:  map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "1000"},
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
		},
		"negative value is rejected": {
			annotations:  map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "-1"},
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			wantErr:      field.ErrorList{field.Invalid(minStartCountPath, "-1", "must be a non-negative integer")},
		},
		"empty value is rejected": {
			annotations:  map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: ""},
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			wantErr:      field.ErrorList{field.Invalid(minStartCountPath, "", "must be a non-negative integer")},
		},
		"invalid value is ignored with the partial scale-up gate disabled": {
			annotations: map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "-1"},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			gotErr := jobframework.ValidatePartialScaleUpMinStartCount(tc.annotations, templateMetaPath)
			if diff := cmp.Diff(tc.wantErr, gotErr); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestForbidPartialScaleUpMinStartCount(t *testing.T) {
	testCases := map[string]struct {
		annotations  map[string]string
		featureGates map[featuregate.Feature]bool
		wantErr      field.ErrorList
	}{
		"annotation absent": {
			annotations:  map[string]string{"other": "x"},
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
		},
		"valid value is forbidden": {
			annotations:  map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "1"},
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			wantErr:      field.ErrorList{field.Forbidden(minStartCountPath, "not supported for the head")},
		},
		"empty value is forbidden": {
			annotations:  map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: ""},
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			wantErr:      field.ErrorList{field.Forbidden(minStartCountPath, "not supported for the head")},
		},
		"annotation is allowed with the partial scale-up gate disabled": {
			annotations: map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "1"},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			gotErr := jobframework.ForbidPartialScaleUpMinStartCount(tc.annotations, templateMetaPath, "not supported for the head")
			if diff := cmp.Diff(tc.wantErr, gotErr); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestPartialScaleUpMinStartCountChanged(t *testing.T) {
	testCases := map[string]struct {
		oldAnnotations map[string]string
		newAnnotations map[string]string
		want           bool
	}{
		"unchanged value": {
			oldAnnotations: map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "2"},
			newAnnotations: map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "2"},
		},
		"other annotation changed": {
			oldAnnotations: map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "2"},
			newAnnotations: map[string]string{
				kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "2",
				"kueue.x-k8s.io/workload":                                  "wl",
			},
		},
		"value changed": {
			oldAnnotations: map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "2"},
			newAnnotations: map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "3"},
			want:           true,
		},
		"annotation added": {
			newAnnotations: map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "2"},
			want:           true,
		},
		"empty value added": {
			newAnnotations: map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: ""},
			want:           true,
		},
		"annotation removed": {
			oldAnnotations: map[string]string{kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "2"},
			newAnnotations: map[string]string{"other": "x"},
			want:           true,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if got := jobframework.PartialScaleUpMinStartCountChanged(tc.oldAnnotations, tc.newAnnotations); got != tc.want {
				t.Errorf("PartialScaleUpMinStartCountChanged() = %v, want %v", got, tc.want)
			}
		})
	}
}
