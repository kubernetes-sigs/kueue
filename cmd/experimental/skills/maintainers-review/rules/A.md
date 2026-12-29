# A. Diff and scope

### MR-A1 [simple] Change only the lines the fix needs

Keep formatting, blank lines and names as they are unless the change needs them. A
small diff is faster to review and cherry-picks to release branches with fewer conflicts.
Move code unchanged, in its own PR.

### MR-A2 One concern per PR

Follow [scope-creep][scope-creep]. In addition, land mechanical prerequisites (new
helpers, renames, moves) first, in a small preparatory PR with no behaviour change. Tide
squash-merges PRs, so split work into PRs, not commits. A focused bug fix can be
cherry-picked on its own.

### MR-A3 [simple] Add code with its first user, and keep the exported surface small

Add API fields, constants, options and code paths in the PR that uses them, and delete
the ones your change leaves without a caller. Unexport what only its own package uses, as
[visibility-exports][visibility-exports] says. External integrations build against
`jobframework`, so change its exported functions only when the change needs it.

### MR-A4 Agree on the design before the code

Take API changes and new scheduling mechanisms through a KEP (or a KEP update) first,
then implement what the KEP says. Update the KEP in the same release when the
implementation departs from it.

### MR-A5 Change only the case the issue names

List the inputs that reach the code you change, and check that every case outside the
target behaves as on `main`: the same scheduling result, the same held capacity, the same
events. Any other difference is a bug, or a declared change with a release note, gated when
MR-G1 asks for it. Add test cases that pin the unchanged behaviour.

[scope-creep]: ../../reviewer/architectural-decisions/scope-creep/SKILL.md
[visibility-exports]: ../../reviewer/visibility-exports/SKILL.md
