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

package jobframework

import (
	"k8s.io/apimachinery/pkg/util/validation/field"

	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/workload"
)

// validatePartialScaleUpMinStartCountEnabled reports whether the
// kueue.x-k8s.io/partial-scale-up-podset-min-start-count annotation is validated. When it is
// not, the annotation is allowed and ignored.
func validatePartialScaleUpMinStartCountEnabled() bool {
	return features.Enabled(features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp)
}

// ValidatePartialScaleUpMinStartCount validates the
// kueue.x-k8s.io/partial-scale-up-podset-min-start-count annotation of a pod template that Kueue
// can start partially. It is not compared with the PodSet count, which changes on every resize.
// metaPath is the path of the template metadata.
func ValidatePartialScaleUpMinStartCount(annotations map[string]string, metaPath *field.Path) field.ErrorList {
	if !validatePartialScaleUpMinStartCountEnabled() {
		return nil
	}
	if _, err := workload.ParsePartialScaleUpMinStartCount(annotations); err != nil {
		return field.ErrorList{field.Invalid(minStartCountPath(metaPath),
			annotations[constants.PodSetPartialScaleUpMinStartCountAnnotation], err.Error())}
	}
	return nil
}

// ForbidPartialScaleUpMinStartCount rejects the
// kueue.x-k8s.io/partial-scale-up-podset-min-start-count annotation on a pod template that
// Kueue never starts partially, such as a Ray head. detail names that template.
func ForbidPartialScaleUpMinStartCount(annotations map[string]string, metaPath *field.Path, detail string) field.ErrorList {
	if !validatePartialScaleUpMinStartCountEnabled() {
		return nil
	}
	if _, found := annotations[constants.PodSetPartialScaleUpMinStartCountAnnotation]; found {
		return field.ErrorList{field.Forbidden(minStartCountPath(metaPath), detail)}
	}
	return nil
}

// PartialScaleUpMinStartCountChanged reports whether an update adds, removes or changes the
// kueue.x-k8s.io/partial-scale-up-podset-min-start-count annotation. An empty value counts as set.
func PartialScaleUpMinStartCountChanged(oldAnnotations, newAnnotations map[string]string) bool {
	oldValue, oldFound := oldAnnotations[constants.PodSetPartialScaleUpMinStartCountAnnotation]
	newValue, newFound := newAnnotations[constants.PodSetPartialScaleUpMinStartCountAnnotation]
	return oldFound != newFound || oldValue != newValue
}

func minStartCountPath(metaPath *field.Path) *field.Path {
	return metaPath.Child("annotations").Key(constants.PodSetPartialScaleUpMinStartCountAnnotation)
}
