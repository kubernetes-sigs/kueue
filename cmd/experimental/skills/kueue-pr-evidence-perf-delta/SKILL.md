---
name: kueue-pr-evidence-perf-delta
description: Scheduler performance for a PR. Use only for pkg/scheduler/, pkg/cache/, pkg/resources/, pkg/workload/, pkg/controller/core/, or test/performance/scheduler/. Performance claims alone do not qualify.
license: Apache-2.0
metadata:
  copyright: The Kubernetes Authors
---

# Skill: Scheduler performance delta for a PR

The PR author's coding agent compares scheduler performance on two sides
and writes a short table. Human reviewers read it. The harness and its
thresholds stay unchanged.

Publishing follows
[kueue-pr-evidence-common](../kueue-pr-evidence-common/SKILL.md).

## When to use

Use this when the diff touches the scheduler hot path. A performance claim
alone (`perf(...)` in the title, or a claim that the change is faster or
allocates less) does not qualify: without a hot-path change, stop. The
verdict is `not applicable`; publish nothing to the PR.

Hot path: `pkg/scheduler/`, `pkg/cache/`, `pkg/resources/`,
`pkg/workload/`, `pkg/controller/core/`, and `test/performance/scheduler/`.
TAS, DRA, and admission fair sharing (AFS) logic in those paths qualifies.

For a docs-only, API-only, webhook, integration, or test-only PR, stop.
The verdict is `not applicable`; publish nothing to the PR. Any change under
`test/performance/scheduler/` is hot path, not test-only.

## Which config

Pick a baseline, TAS, or DRA config from the diff. Confirm its target in
`hack/make/test.mk`.
Judge TAS, DRA, and AFS from the changed lines, not only the directory.

| What the diff touches | Make target | Prow presubmit |
|---|---|---|
| DRA, with or without TAS | `run-tas-dra-performance-scheduler` | none; run locally. Periodic: `periodic-kueue-test-tas-dra-scheduling-perf-main` |
| TAS, including TAS lines in a generic file | `run-tas-performance-scheduler` | `pull-kueue-test-tas-scheduling-perf-main` |
| Other hot-path code | `run-performance-scheduler` | `pull-kueue-test-scheduling-perf-main` |

Only `run-tas-dra-performance-scheduler` enables DRA; it also enables TAS.

For AFS changes, including `pkg/util/admissionfairsharing/` referenced by
changed hot-path code, `scheduler_afs` files, or changed lines involving
`AdmissionFairSharing` or `UsageBasedAdmissionFairSharing`, also run
`run-afs-performance-scheduler` locally. Its recipe uses
`--enableAdmissionFairSharing=true`. Report AFS results in a separate table
inside this skill's single evidence block, counted within its 25 visible-line
budget. Preserve the selected baseline, TAS, or DRA comparison. If the merge
base lacks the AFS target or flag, run AFS on head only: show head values
without a base column or delta, state that comparison is unavailable, and
draw no better/worse verdict from head-only data. Keep the selected harness
comparison when its base and head are comparable. If both sides have the
AFS target and flag, compare them under the same workload rules below.

A large-scale harness change uses `run-large-scale-performance-scheduler`
and `pull-kueue-test-large-scale-scheduling-perf-main`. If DRA hot-path
code also changes, keep the local DRA comparison. Give each config its
own table in the same evidence block.

Both sides must run the same workload: the same contents of the
generator file named by the target's `SCALABILITY_*GENERATOR_CONFIG`
variable, and the same recipe flags (`--enableTAS`, `--enableDRA`, `--enableAdmissionFairSharing`,
`--timeout`) in each tree's `hack/make/test.mk`, except as below. A
matching job or target name is not enough, because main periodics use
main's files. Check both before comparing.

- The PR changes only the harness or its configs: the workload change is
  what to measure. Compare each side's own config, CI or local, and write
  `workload changed: <file>` in the provenance line.
- Otherwise, when only the generator differs: run locally, point both
  sides at the head's generator file through the target's
  `SCALABILITY_*GENERATOR_CONFIG` variable, and name that file in the
  provenance line. Publish no CI delta.
- Otherwise, when the recipe flags differ: that variable cannot align
  them. Publish no delta, and say why.

## Which source

One table, one source. When both exist and Which config allows a CI
delta, the visible table is the CI source and the local numbers get their
own table in `<details>`. Prefer CI: it uses no local CPU.

### CI (Prow)

Head side: every successful presubmit for that config whose `prowjob.json`
`spec.refs.pulls[].sha` equals the PR head. Base side: the 3 most recent
successful periodics for the same config
(`periodic-kueue-test-scheduling-perf-main`,
`periodic-kueue-test-tas-scheduling-perf-main`, or
`periodic-kueue-test-large-scale-scheduling-perf-main` for the large-scale
config) with a build id lower than those presubmits. Say in the block
that this base is recent main periodics, not the merge base. Inspect failed
head-SHA presubmits and failed same-config periodics in the scanned period
too; list their build IDs under Failures and exclude them from medians.

Artifacts are in the public bucket `kubernetes-ci-logs`: presubmits at
`pr-logs/pull/kubernetes-sigs_kueue/<pr>/<job>/<build>/`, periodics at
`logs/<periodic-job>/<build>/`. List with
`https://storage.googleapis.com/storage/v1/b/kubernetes-ci-logs/o?prefix=...&delimiter=/`
and download with `https://storage.googleapis.com/kubernetes-ci-logs/...`.
Read `finished.json` (`result` `SUCCESS`) and `prowjob.json` for the SHA.
The test target retries a failed attempt and moves its artifacts to
`artifacts/<test-target>-fail-<n>/` (`hack/testing/performance-test.sh`),
so a `SUCCESS` job can hide failed attempts. List each one under Failures
as `<build> attempt <n>`; read numbers only from
`artifacts/<test-target>/<run-target>/`.
The measured files are `summary.yaml`, `minimalkueue.stats.yaml`, and
`metricsDump.tgz` under `artifacts/<test-target>/<run-target>/`.

When the config has a presubmit and none finished for this head, ask the
user to comment `/test <presubmit>`. Leave that comment for the user. Run
the local source when the user wants numbers before CI finishes. For a
config with no presubmit, run the local source directly.

### Local

Resolve the merge base and the base worktree as in
[kueue-pr-evidence-common](../kueue-pr-evidence-common/SKILL.md). Run the
head only in a clean detached worktree at the exact PR head SHA
(`git worktree add --detach`). Do not checkout, reset, stash, or switch
branches in the user's checkout. Stop unless `git status --porcelain` is
empty and `git rev-parse HEAD` is that SHA. Remove the worktree after the runs.

Prebuild `envtest`, `performance-scheduler-runner`, and `minimalkueue`
once per tree
(`make -C <tree> envtest performance-scheduler-runner minimalkueue`).
For head-only AFS, prebuild and run only the head.

Default 3 runs per side, interleaved `B H H B B H`, on one machine. Each
run is GNU Make
`make -C <tree> -o envtest -o performance-scheduler-runner -o minimalkueue <target>`
with its own absolute `ARTIFACTS=` under
`${XDG_CACHE_HOME:-$HOME/.cache}/kueue-pr-evidence/pr-<n>/`.
`-o` reuses those prerequisites and keeps the target recipe, including
generator overrides and flags.
Label a reviewer-requested kind or in-cluster run in its own table.

## Metrics

The visible table carries minimalkueue wall, user CPU, sys CPU, and max
RSS, plus the metrics the PR claims to change and the metrics the diff
can move. Put every other row in `<details>`.

| File | Rows |
|---|---|
| `minimalkueue.stats.yaml` | `wallMs`, `userMs`, `sysMs`, `maxrss` (bytes on darwin, KiB on linux; report MiB) |
| `summary.yaml` | CQ usage `cpuAverageUsage / nominalQuota`, `averageTimeToAdmissionMs` per class, sum of `totalEvictions` |
| `metricsDump.tgz` | newest `*.prometheus` scrape: sum of `kueue_admission_attempts_total`, mean `kueue_admission_attempt_duration_seconds` (sum/count), sum of `kueue_preempted_workloads_total` |

Wall, CPU, and time to admission are seconds. Mean attempt duration is milliseconds.

## Statistics

Median per side, written `median (min–max)` when that side has more than
one run. Delta is the head median against the base median, as a percent.

- `~` when the absolute percent is under 5, or when a count (evictions,
  admission attempts, preempted workloads) moves by fewer than 10.
- When the base median is 0 and the change is not `~`, write the absolute
  change instead of a percent, for example `+12 (base 0) worse`.
- A trailing `?` marks a weak delta: the min–max ranges overlap, or a
  side has one run. Ranges that do not overlap are a clear delta.
- CQ usage higher is better. Every other metric here lower is better.
  Write the signed percent, then `better` or `worse` from that direction:
  `−6.2% better` for wall, `+5.8% better` for CQ usage, `+5.4% worse`
  for user CPU.

The verdict names only clear changes, largest first. With none, write
`no clear change` and name the largest weak deltas. On a local run, when
minimalkueue wall `(max-min)/median` exceeds 15% within one side, add
`Noisy machine`. Evictions and time to admission are timing-sensitive.
Quote `rangespec.yaml` only in `<details>`: it is the CI check, and a
laptop result uses a different scale.

## Failures

List every failed, timed-out, or incomplete run in the block (build id or
local run name) and leave it out of the medians. Keep its directory. A
failed base run stays in that list. When the head side has no successful
run, show the failure list in the preview and stop. Publish nothing, as in
[kueue-pr-evidence-common](../kueue-pr-evidence-common/SKILL.md).
When the base side has no successful run, publish the block with the
verdict `comparison unavailable: no successful base run`, the provenance
line without `median (min–max)`, and the failure list in place of the
metric table. Write no delta. A failing base run is evidence, as in
[kueue-pr-evidence-common](../kueue-pr-evidence-common/SKILL.md).

## Block shape

One block, inside the 25 visible-line budget from the common skill:
verdict, then a provenance line (`CI (Prow)` or `Local`, config, runs per
side, the machine on a local run, `median (min–max)`, and the shared
generator file or `workload changed: <file>` when Which config asks for
it; the CI line says the base is recent main periodics, not the merge
base), then the metric table (the failure list instead when the
comparison is unavailable, as in Failures), then one `<details>` line
whose body holds every metric, the per-run values, and the build links.
For head-only AFS, use a head-only table and provenance, and label its verdict
`comparison unavailable: AFS harness absent at merge base`; omit the base,
delta, and better/worse labels for that table. Keep the selected harness
comparison's verdict separate.

## Example

Shape only. Choose the rows for the PR in front of you.

```markdown
<!-- pr-evidence:kueue-pr-evidence-perf-delta:start -->
**kueue-pr-evidence-perf-delta** base 602de8f1b432 -> head e691e542aa87

Verdict: no clear change (largest weak: minimalkueue wall −6.2% better?). 4 ~ (±5%), 1 weak.

CI (Prow) · tas · head: pull-kueue-test-tas-scheduling-perf-main ×1 · base: periodic-kueue-test-tas-scheduling-perf-main ×3 (recent main periodics, not the merge base) · median (min–max)

| Metric | Base | Head | Δ |
|---|---:|---:|---|
| minimalkueue wall (s) | 412 (405–420) | 386 | −6.2% better? |
| minimalkueue user CPU (s) | 80 (78–82) | 81 | ~ |
| minimalkueue sys CPU (s) | 10 (9–11) | 10 | ~ |
| max RSS (MiB) | 740 (730–755) | 738 | ~ |
| CQ usage (%) | 60 (59–61) | 61 | ~ |

<details><summary>All metrics, per-run values, build links</summary>

Per-run wall, CPU, RSS, and the build links.

</details>
<!-- pr-evidence:kueue-pr-evidence-perf-delta:end -->
```

## Publish

Follow [kueue-pr-evidence-common](../kueue-pr-evidence-common/SKILL.md). The
skill name in the markers is `kueue-pr-evidence-perf-delta`. Fetch the PR
body, show the diff, and run `gh pr edit` only after the user explicitly
approves.
