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

// Kind identifies a category of user-facing preemption diagnostic.
// Diagnostics sharing the same Kind are merged together and formatted in
// deterministic Kind order.
type Kind string

// PreemptionDiagnostic represents a user-facing diagnostic explaining why
// preemption candidates were skipped. Implementations must only expose
// information safe for Workload status conditions and Warning Events (do not
// include admin-only details such as PreemptionConfig names or internal filter
// names).
type PreemptionDiagnostic interface {
	Kind() Kind
	// Merge returns a new PreemptionDiagnostic combining this diagnostic with
	// other when both share the same Kind, without mutating either input.
	Merge(other PreemptionDiagnostic) PreemptionDiagnostic
	Message() string
}
