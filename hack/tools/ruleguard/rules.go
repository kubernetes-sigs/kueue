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

// asyncAssertionFunc reports Eventually and Consistently that poll a function
// literal other than func(g gomega.Gomega) { ... }, such as one that returns
// a bool, a value or an error. Assert with g.Expect inside the function
// instead, so the code base polls in one way and a failure shows the failed
// assertion and its values.
func asyncAssertionFunc(m dsl.Matcher) {
	// The receiver is the gomega package or the gomega.Gomega of an enclosing
	// function. Its type is not checked, as ruleguard loads these rules in
	// modules that do not import gomega.
	m.Match(
		`$_.Eventually($f, $*_)`,
		`$_.Consistently($f, $*_)`,
	).
		Where(m["f"].Node.Is("FuncLit") && !m["f"].Text.Matches(`^func\(\w+ gomega\.Gomega\) \{`)).
		Report(`poll with func(g gomega.Gomega) { ... } and assert with g.Expect`)
}

// quantityEqual reports resource.Quantity values compared by checking Cmp
// against 0. Use Equal, which says what the check is.
func quantityEqual(m dsl.Matcher) {
	m.Import("k8s.io/apimachinery/pkg/api/resource")
	m.Match(`$q.Cmp($r) == 0`, `0 == $q.Cmp($r)`).
		Where(m["q"].Type.Is("resource.Quantity") || m["q"].Type.Is("*resource.Quantity")).
		Suggest(`$q.Equal($r)`).
		Report(`use $q.Equal($r) instead of comparing Cmp with 0`)
	m.Match(`$q.Cmp($r) != 0`, `0 != $q.Cmp($r)`).
		Where(m["q"].Type.Is("resource.Quantity") || m["q"].Type.Is("*resource.Quantity")).
		Suggest(`!$q.Equal($r)`).
		Report(`use !$q.Equal($r) instead of comparing Cmp with 0`)
}

// errorMatcherWithMessage reports BeForbiddenError or BeInvalidError combined
// with a separate substring check of the error message. Use
// BeForbiddenErrorWithMessage or BeInvalidErrorWithMessage from
// test/util/behavioral/integration instead. To check more than one substring,
// combine the *WithMessage matcher with gomega.MatchError.
func errorMatcherWithMessage(m dsl.Matcher) {
	m.Match(
		`$_.SatisfyAll($*_, $_.BeForbiddenError(), $*_, $_.MatchError($_.ContainSubstring($_)), $*_)`,
		`$_.SatisfyAll($*_, $_.MatchError($_.ContainSubstring($_)), $*_, $_.BeForbiddenError(), $*_)`,
		`$_.And($*_, $_.BeForbiddenError(), $*_, $_.MatchError($_.ContainSubstring($_)), $*_)`,
		`$_.And($*_, $_.MatchError($_.ContainSubstring($_)), $*_, $_.BeForbiddenError(), $*_)`,
	).
		Where(!m.File().PkgPath.Matches(`test/util/behavioral/integration$`)).
		Report(`use BeForbiddenErrorWithMessage instead of combining BeForbiddenError with a message check`)
	m.Match(
		`$_.SatisfyAll($*_, $_.BeInvalidError(), $*_, $_.MatchError($_.ContainSubstring($_)), $*_)`,
		`$_.SatisfyAll($*_, $_.MatchError($_.ContainSubstring($_)), $*_, $_.BeInvalidError(), $*_)`,
		`$_.And($*_, $_.BeInvalidError(), $*_, $_.MatchError($_.ContainSubstring($_)), $*_)`,
		`$_.And($*_, $_.MatchError($_.ContainSubstring($_)), $*_, $_.BeInvalidError(), $*_)`,
	).
		Where(!m.File().PkgPath.Matches(`test/util/behavioral/integration$`)).
		Report(`use BeInvalidErrorWithMessage instead of combining BeInvalidError with a message check`)
	m.Match(
		`$g.Expect($err).To($_.BeForbiddenError()); $g.Expect($err.Error()).To($_.ContainSubstring($_))`,
		`$g.Expect($err).Should($_.BeForbiddenError()); $g.Expect($err.Error()).Should($_.ContainSubstring($_))`,
	).
		Report(`use BeForbiddenErrorWithMessage instead of a separate message check`)
	m.Match(
		`$g.Expect($err).To($_.BeInvalidError()); $g.Expect($err.Error()).To($_.ContainSubstring($_))`,
		`$g.Expect($err).Should($_.BeInvalidError()); $g.Expect($err.Error()).Should($_.ContainSubstring($_))`,
	).
		Report(`use BeInvalidErrorWithMessage instead of a separate message check`)
}

// flatTableCases reports grouping structs in table-driven test cases: a field
// named args, fields, want, req or resp whose type is an anonymous struct, or a
// struct type with one of these names declared in a test file. Move their
// fields into the case struct instead, and prefix expected values with want.
func flatTableCases(m dsl.Matcher) {
	m.Match(`struct{$*_; $name struct{$*_}; $*_}`).
		Where(m.File().Name.Matches(`_test\.go$`) && m["name"].Text.Matches(`^(args|fields|want|req|resp)$`)).
		Report(`move the fields of $name into the test case struct instead of nesting them`).
		At(m["name"])
	m.Match(`type $name struct{$*_}`).
		Where(m.File().Name.Matches(`_test\.go$`) && m["name"].Text.Matches(`^(args|fields|want|req|resp)$`)).
		Report(`move the fields of $name into the test case struct instead of declaring a grouping struct`)
}
