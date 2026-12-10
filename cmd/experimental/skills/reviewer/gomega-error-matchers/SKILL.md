---
name: gomega-error-matchers
description: Review that new or changed integration and e2e tests check API errors with the shared Gomega error matchers instead of apierrors checks or a separate message assertion.
license: Apache-2.0
metadata:
  copyright: The Kubernetes Authors
---

# Skill: Check API Errors with the Shared Gomega Matchers

Follow [Integration Test Assertions (Gomega)](../../../../../site/content/en/community/contribution_guidelines/coding_guidelines.md#integration-test-assertions-gomega).

**Flag:** In a Ginkgo spec that the diff adds or changes, an assertion that
checks the error type with an `apierrors` function:

```go
gomega.Expect(apierrors.IsInvalid(err)).To(gomega.BeTrue())
```

**Ask:** Use the matcher from `pkg/util/testing/`, such as `BeInvalidError()`,
`BeForbiddenError()` or `BeNotFoundError()`:

```go
gomega.Expect(err).To(utiltesting.BeInvalidError())
```

**Flag:** `BeInvalidError()` or `BeForbiddenError()` and a separate check of
the error message, as two assertions or combined with `gomega.And` or
`gomega.SatisfyAll`:

```go
gomega.Expect(err).To(utiltesting.BeInvalidError())
gomega.Expect(err.Error()).To(gomega.ContainSubstring("field is immutable"))

gomega.Expect(err).To(gomega.SatisfyAll(
	utiltesting.BeForbiddenError(),
	gomega.MatchError(gomega.ContainSubstring("field is immutable")),
))
```

**Ask:** Use `BeInvalidErrorWithMessage` or `BeForbiddenErrorWithMessage` from
`test/util/behavioral/integration/`:

```go
gomega.Expect(err).To(integration.BeInvalidErrorWithMessage("field is immutable"))
gomega.Expect(err).To(integration.BeForbiddenErrorWithMessage("field is immutable"))
```

Also ask to drop a `gomega.HaveOccurred()` assertion right before the matcher.
The matchers already fail on a nil error.

## Do not flag

- An assertion in a spec that the diff does not change. Do not ask to convert
  it in the same PR.
- A message check on a NotFound error. There is no shared matcher with a
  message for it.
- A check of more than one substring of the message. Each `*WithMessage`
  matcher checks one substring.
- An exact message check, for example `gomega.MatchError("...")` with the full
  text. `BeInvalidErrorWithMessage` and `BeForbiddenErrorWithMessage` check
  only a substring.
- Unit tests that compare errors with `cmp.Diff` and `cmpopts.EquateErrors()`.
