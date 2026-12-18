---
name: flat-table-cases
description: Review that new or changed table-driven unit tests keep inputs and expected values in one flat case struct, with the expected error in wantErr.
license: Apache-2.0
metadata:
  copyright: The Kubernetes Authors
---

# Skill: Flat Table-Driven Test Cases

Follow [Table-Driven Unit Tests](../../../../../site/content/en/community/contribution_guidelines/coding_guidelines.md#table-driven-unit-tests).

**Flag:** A case struct that the diff adds or changes in a table-driven test,
where inputs or expected values are grouped in a nested struct, for example:

```go
type args struct {
    wl *kueue.Workload
}
type want struct {
    wl  *kueue.Workload
    err error
}
cases := map[string]struct {
    args args
    want want
}{...}

for name, tc := range cases {
    t.Run(name, func(t *testing.T) {
        got, err := finish(tc.args.wl)
        ...
        if diff := cmp.Diff(tc.want.wl, got); diff != "" {...}
    })
}
```

This includes anonymous structs (`args struct{...}`), types declared outside
the test function, and any name that groups values, such as `args`, `fields`,
`want`, `req`, `resp`, `in`, `input` or `expected`.

**Ask:** Move the fields into the case struct, prefix expected values with
`want`, and name the expected error `wantErr`, compared with
`cmpopts.EquateErrors()`:

```go
cases := map[string]struct {
    wl      *kueue.Workload
    wantWl  *kueue.Workload
    wantErr error
}{...}

for name, tc := range cases {
    t.Run(name, func(t *testing.T) {
        got, err := finish(tc.wl)
        if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {...}
        if diff := cmp.Diff(tc.wantWl, got); diff != "" {...}
    })
}
```

Also flag a new expected-error field with another name or type, for example
`wantError error`, `expectErr bool` or `wantErrMsg string`, in a table that
the diff adds.

## Do not flag

- A struct type that is one compared value or a list of steps, for example
  `wantWorkload *kueue.Workload`, `wantEvents []utiltesting.EventRecord` or
  `steps []switchStep`.
- A nested struct in a case struct that the diff does not change, or an
  existing `wantError` field. Do not ask to flatten or rename it only for the
  name.
- Ginkgo `DescribeTable` entries.
