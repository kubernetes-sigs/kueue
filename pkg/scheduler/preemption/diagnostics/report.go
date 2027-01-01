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
	"slices"
	"strings"
)

// PreemptionDiagnosticReport collects user-facing PreemptionDiagnostics,
// merging entries of the same Kind and formatting them in a deterministic order.
type PreemptionDiagnosticReport struct {
	byKind map[Kind]PreemptionDiagnostic
}

// Add records a diagnostic, merging it with any existing diagnostic of the same Kind.
func (r *PreemptionDiagnosticReport) Add(d PreemptionDiagnostic) {
	if d == nil {
		return
	}
	if r.byKind == nil {
		r.byKind = map[Kind]PreemptionDiagnostic{}
	}
	kind := d.Kind()
	if existing, ok := r.byKind[kind]; ok {
		r.byKind[kind] = existing.Merge(d)
	} else {
		r.byKind[kind] = d
	}
}

// Merge adds all diagnostics from other into r.
func (r *PreemptionDiagnosticReport) Merge(other PreemptionDiagnosticReport) {
	for _, d := range other.byKind {
		r.Add(d)
	}
}

// Len returns the number of distinct diagnostic kinds recorded.
func (r PreemptionDiagnosticReport) Len() int {
	return len(r.byKind)
}

// Message formats all recorded diagnostics into a deterministic, human-readable
// string suitable for Workload status conditions and Warning Events.
func (r PreemptionDiagnosticReport) Message() string {
	if len(r.byKind) == 0 {
		return ""
	}
	kinds := make([]Kind, 0, len(r.byKind))
	for kind := range r.byKind {
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)

	parts := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		if msg := r.byKind[kind].Message(); msg != "" {
			parts = append(parts, msg)
		}
	}
	return strings.Join(parts, "; ")
}
