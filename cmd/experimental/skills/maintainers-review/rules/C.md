# C. Naming and Go style

### MR-C1 [simple] Names say exactly what the thing is or does

Follow [imprecise-names][imprecise-names]. In addition, rename a function when your change
alters what it does.

### MR-C2 [simple] Follow the local naming conventions

Follow [convention-drift][convention-drift]. The Kueue conventions: name getters after
their field, without `Get`, and use `find` or `resolve` for functions that compute or
search. Write wrapper setters without `Set`. Leave the type and the surrounding context
out of a name (`wls`, not `workloadList`). Give exported and long-lived names full words.

### MR-C3 Use Kueue's vocabulary

Follow [terminology-semantics][terminology]. In addition, reuse the term Kueue already
has for a concept (all-or-nothing, not "gang"; `AdmissionCheck`, not "Checks"; `reclaim`
for taking back borrowed quota), one term per concept. Write Kueue kinds in PascalCase
(`ClusterQueue`, `Workload`), and spell names out in user-facing text (`MultiKueue`, not
MK).

### MR-C4 [simple] Use the Go and Kubernetes idioms the codebase uses

Treat nil and empty slices the same and test them with `len()`. Read optional pointers
with `ptr.Deref(p, default)`, default with `cmp.Or`, and compare with
`Quantity.Equal`. Reuse the import alias the codebase already has; add one only on a
collision, and then alias the non-stdlib package.

[imprecise-names]: ../../reviewer/code-style/imprecise-names/SKILL.md
[convention-drift]: ../../reviewer/code-style/convention-drift/SKILL.md
[terminology]: ../../reviewer/terminology-semantics/SKILL.md
