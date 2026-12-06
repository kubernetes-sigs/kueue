// Copyright The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package integration

import (
	"github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
)

// BeInvalidErrorWithMessage matches an API invalid error whose message contains the given substring.
func BeInvalidErrorWithMessage(message string) types.GomegaMatcher {
	return gomega.SatisfyAll(utiltesting.BeInvalidError(), gomega.MatchError(gomega.ContainSubstring(message)))
}

// BeForbiddenErrorWithMessage matches an API forbidden error whose message contains the given substring.
func BeForbiddenErrorWithMessage(message string) types.GomegaMatcher {
	return gomega.SatisfyAll(utiltesting.BeForbiddenError(), gomega.MatchError(gomega.ContainSubstring(message)))
}
