# I. PR, release note, review loop

### MR-I1 [simple] Release note and kind for users

Follow [kueue-release-notes][release-notes]. In addition, name the gate and its stage
in the note, and set `/kind` by user impact: a fix to an existing feature is `bug`. Add
ACTION REQUIRED with the concrete step when admins must act. This includes a change that
removes or renames log keys, or that moves log lines users probably watch to a higher
verbosity, since dashboards and log queries depend on them. A move of routine lines
under MR-E1 alone needs no ACTION REQUIRED.

### MR-I2 [simple] Describe the problem, the choice and the evidence

State the user-facing problem under "What this PR does / why we need it?". Put the
options you weighed, why you chose this one, and the evidence under "Useful notes for
your reviewer". Report how you verified it as
[Test intent in Useful notes][test-intent] says. An envtest integration test is enough
evidence for API-server behaviour. Add a run on a real cluster only when the behaviour
needs components that envtest does not run.

### MR-I3 [simple] Accurate title and issue links

Make the title match the final diff, with an area prefix. Write `Fixes #N` only when the
PR fully resolves the issue, otherwise `Part of #N`. Keep the PR template intact, since
release automation parses it.

### MR-I4 [simple] Clean commit messages and history

Follow the [AI Contribution Policy][ai-policy] for commit messages. PRs are squash-merged, so split concerns into
PRs, not commits; extra commits only help review. Squash when a maintainer asks (for
example when interim commits cause `needs-rebase`).

### MR-I5 Plan cherry-picks

A user-observable bug fix gets a release note and cherry-picks to the supported branches
it affects. Say in the PR whether it should be cherry-picked: new behaviour is no ban on a
pick, since `RELEASE.md` allows minor Alpha improvements, but API and stage changes stay
on main. For each branch, check that it has the PR that introduced the bug, what the
gate defaults to there, and that the tests compile; ship a new startup refusal there only
behind an off-by-default gate. Prepare picks with `hack/cherry_pick_pull.sh` when the bot
fails. A pick carries only the original change. Test-helper, flake and CI changes are
picked too, to the branches that have the files, so later picks apply cleanly.

### MR-I6 [simple] Classify a CI failure before retesting

Check whether the failure relates to your change. For a flake, link the matching
`kind/flake` issue (or open one with the prow log) in the comment that carries `/retest`.

### MR-I7 [simple] Close the review loop and stay rebased

Reply to every thread ("done" is enough for simple ones), resolve it after the fix is
pushed, and address all reviewers before asking again. Rebase when the PR conflicts or a
prerequisite merges, without waiting to be asked.

### MR-I8 Own the PR and its replies

Disclose AI use as the [AI Contribution Policy][ai-policy] says. Use AI for research,
then write the reply yourself. For a bug found by tooling, say whether a real workload hit it.

### MR-I9 Pin each dependency once, and keep the Go minimum

Pin each tool or runtime version once, in a file Dependabot bumps (`go.mod`,
`hack/tools/go.mod`, a Dockerfile in `.github/dependabot.yml`), and derive other uses from
it. Bump the `go` directive only when needed, at a minor release, never in a patch
release: it is the minimum for everyone who imports Kueue.

[release-notes]: ../../kueue-release-notes/SKILL.md
[test-intent]: ../../kueue-pr-issue-workflow/SKILL.md#test-intent-in-useful-notes
[ai-policy]: ../../../../../AGENTS.md#ai-contribution-policy
