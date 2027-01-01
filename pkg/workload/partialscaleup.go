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

	"sigs.k8s.io/kueue/pkg/constants"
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
