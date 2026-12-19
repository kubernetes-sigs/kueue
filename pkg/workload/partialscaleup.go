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
	"errors"
	"strconv"

	"github.com/go-logr/logr"
	"k8s.io/klog/v2"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
)

var errInvalidPartialScaleUpMinStartCount = errors.New("must be a non-negative integer")

// ParsePartialScaleUpMinStartCount returns the minimum start count set by the
// kueue.x-k8s.io/partial-scale-up-podset-min-start-count annotation, or nil if the annotation is
// absent. It returns an error if the value is not a non-negative 32-bit integer.
func ParsePartialScaleUpMinStartCount(annotations map[string]string) (*int32, error) {
	value, found := annotations[constants.PodSetPartialScaleUpMinStartCountAnnotation]
	if !found {
		return nil, nil
	}
	minStartCount, err := strconv.ParseInt(value, 10, 32)
	if err != nil || minStartCount < 0 {
		return nil, errInvalidPartialScaleUpMinStartCount
	}
	return new(int32(minStartCount)), nil
}

// IsElasticPartialScaleUp reports whether the elastic Workload opted into partial scale-up through
// the "partial" scale-up strategy annotation, which Kueue copies from the job.
func IsElasticPartialScaleUp(wl *kueue.Workload) bool {
	return features.Enabled(features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp) &&
		IsElasticWorkload(wl) &&
		wl.Annotations[constants.ElasticJobScaleUpStrategyAnnotationKey] == constants.ElasticJobScaleUpStrategyPartial
}

// PartialScaleUpMinStartCount returns the number of Pods the PodSet may start with: the minimum
// start count from its template annotation capped at its count, or its count when the annotation
// is absent or malformed.
func PartialScaleUpMinStartCount(log logr.Logger, wl *kueue.Workload, ps *kueue.PodSet) int32 {
	val, err := ParsePartialScaleUpMinStartCount(ps.Template.Annotations)
	if err != nil {
		log.Error(err, "Failed to parse partial scale-up min-start-count annotation, ignoring",
			"workload", klog.KObj(wl), "podSet", ps.Name)
		return ps.Count
	}
	if val == nil {
		return ps.Count
	}
	return min(ps.Count, *val)
}
