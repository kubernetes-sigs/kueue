//go:build ruleguard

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

// Package gorules holds the gocritic ruleguard rules that .golangci.yaml loads.
// golangci-lint does not invalidate its cache when this file changes, so run
// "golangci-lint cache clean" before you check a changed rule locally.
//
// ruleguard type-checks this file against every module that "make ci-lint"
// lints, so each of those modules needs a ruleguard-tagged import of
// github.com/quasilyte/go-ruleguard/dsl, as in hack/ruleguard/dsl.go.
// Without it, lint of that module fails to import the DSL.
package gorules

import "github.com/quasilyte/go-ruleguard/dsl"

// discardedContext reports contexts silenced instead of used or propagated.
func discardedContext(m dsl.Matcher) {
	// Match individual declaration specs, including those inside var groups.
	// Require an omitted type so interface implementation assertions stay valid.
	m.Match(`_ = $ctx`, `_ $*_ = $ctx`).
		Where(!m["$$"].Contains(`_ $_ = $_`) && m["ctx"].Type.Implements("context.Context")).
		Report(`do not discard context.Context; use or propagate $ctx, or name an unused context parameter _`)
}

// mapTableTests reports table-driven tests that range over a slice and name
// subtests with a field of the case. Use a map keyed by the case name instead,
// with cases that do not depend on each other.
func mapTableTests(m dsl.Matcher) {
	m.Match(`for $_, $tc := range $cases { $*body }`).
		Where(m["cases"].Type.Underlying().Is(`[]$_`) &&
			(m["body"].Contains(`$t.Run($tc.$_, $*_)`) ||
				m["body"].Contains(`$t.Run($tc.$_.$_, $*_)`) ||
				m["body"].Contains(`$t.Run(fmt.Sprintf($*_, $tc.$_, $*_), $*_)`) ||
				m["body"].Contains(`$t.Run(fmt.Sprintf($*_, $tc.$_.$_, $*_), $*_)`))).
		Report(`use a map-based table keyed by the test case name instead of ranging over a slice and naming subtests with a field of $tc`)
}

// asyncBoolAssertion reports Eventually and Consistently that poll a function
// literal returning a bool. On failure it reports only "Expected <bool>: false
// to be true". Take a gomega.Gomega argument and assert with g.Expect instead,
// so the failure shows the assertion and its values.
func asyncBoolAssertion(m dsl.Matcher) {
	m.Import("github.com/onsi/gomega")
	m.Match(
		`gomega.Eventually(func() bool { $*_ }, $*_)`,
		`gomega.Consistently(func() bool { $*_ }, $*_)`,
	).
		Report(`poll with func(g gomega.Gomega) and assert with g.Expect instead of returning a bool`)
}
