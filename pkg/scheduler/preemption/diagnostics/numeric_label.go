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

package diagnostics

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
)

const (
	KindMissingPreemptorNumericLabel Kind = "MissingPreemptorNumericLabel"
	KindInvalidPreemptorNumericLabel Kind = "InvalidPreemptorNumericLabel"
)

// NumericLabel records preemptor numeric label keys that prevented a numeric
// label constraint from matching any candidates.
type NumericLabel struct {
	kind Kind
	keys sets.Set[string]
}

// NewMissingPreemptorNumericLabel creates a diagnostic for a missing numeric
// label key on the preemptor.
func NewMissingPreemptorNumericLabel(key string) *NumericLabel {
	return &NumericLabel{
		kind: KindMissingPreemptorNumericLabel,
		keys: sets.New(key),
	}
}

// NewInvalidPreemptorNumericLabel creates a diagnostic for a non-numeric label
// key on the preemptor.
func NewInvalidPreemptorNumericLabel(key string) *NumericLabel {
	return &NumericLabel{
		kind: KindInvalidPreemptorNumericLabel,
		keys: sets.New(key),
	}
}

func (d *NumericLabel) Kind() Kind {
	return d.kind
}

func (d *NumericLabel) Merge(other PreemptionDiagnostic) PreemptionDiagnostic {
	otherNumeric, ok := other.(*NumericLabel)
	if !ok || otherNumeric.kind != d.kind {
		return d
	}
	return &NumericLabel{
		kind: d.kind,
		keys: d.keys.Union(otherNumeric.keys),
	}
}

func (d *NumericLabel) Message() string {
	if d.keys.Len() == 0 {
		return ""
	}
	keys := strings.Join(sets.List(d.keys), ", ")
	switch d.kind {
	case KindMissingPreemptorNumericLabel:
		return fmt.Sprintf("preemption candidates skipped due to missing numeric label(s) on preemptor: %s", keys)
	case KindInvalidPreemptorNumericLabel:
		return fmt.Sprintf("preemption candidates skipped due to invalid numeric label(s) on preemptor: %s", keys)
	default:
		return ""
	}
}
