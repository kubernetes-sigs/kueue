# G. Feature gates, API, upgrades

### MR-G1 Gate new and risky behaviour, and check the gate first

Follow [feature-gated-code][feature-gated-code] and
[feature-gate-interaction-bugs][gate-interaction]. In addition, put new Alpha logic and
disruptive fixes (including fixes that will be cherry-picked) behind a feature gate.
Check the gate first, so the gate-off path runs today's code unchanged and does no extra
work. Check it where main and sibling code already check, with an explicit
`features.Enabled(...)`, so a search for the gate finds every path. Gate the registration of a new controller, index or watch. With the gate
on, workloads that don't opt in keep today's behaviour through the same code path, not a
parallel copy that drifts. A change needs its own gate when it changes the outcome for
objects already in the cluster; a fix that only makes an invalid or disabled state fail
safe, with admitted usage untouched, needs none (say so in the PR, with ACTION REQUIRED
if pending Workloads can change); for new rejections see MR-G5. Don't add sub-gates
inside an Alpha feature, unless the KEP gives the sub-feature its own lifecycle, for
example because it follows a Kubernetes feature that graduates separately. Then declare
the dependency in `defaultFeatureGateDependencies`.

### MR-G2 Standard gate stages and entries

Alpha is off by default, Beta is on. A bug-fix gate is often Beta, on by default, but a
risky fix can stay Alpha, off, also on main (for example `PrioritizePreemptorWorkloads`).
A cherry-pick can switch the gate to Alpha, off, on the release branches. Agree on the
stage for each branch with the reviewer and in the cherry-pick plan (MR-I5). In `pkg/features/kube_features.go`, add one versioned line
with the next unreleased minor version, `// owner:` and `// kep:` (or `// issue:`)
comments, and name the gate
after its real scope with the area prefix (`TAS…`, `MultiKueue…`).

### MR-G3 Add the smallest API that a user story needs

A field cannot be removed without a new API version. Reuse an existing field, condition
or lifecycle first, then prefer the lightest option (hard-coded behaviour behind the
gate, an alpha annotation). Extend an existing metric with a label before adding one.
Support each user story through one mechanism: if an existing feature (TAS, flavors,
taints, cohorts) already serves it, extend that feature in place of adding a second path.

### MR-G4 Follow the Kubernetes API conventions

Object references end in `Ref`, sibling suffixes match (`…State`), state goes into
`status.conditions`, and Kueue-computed values go into `status`. Use an enum `mode` in
place of a bool, mark every field `+optional` or `+required` (`make lint-api` checks
both on CRD APIs, not on the Configuration API), and prefix new Go type names with the
parent kind. Represent each Workload state once: extend the reasons of an existing
condition in place of a feature-specific condition type or a parallel flag. Group
mutually exclusive fields under one parent struct, so a later option fits without a new
API version.

### MR-G5 Validate new fields strictly, with markers, and test it

Add bounds (`MinItems=1`, `Minimum=1`) and small caps from the first release: relaxing
later is compatible, tightening is breaking. When you start rejecting objects or configs
that were accepted and worked before, put the rejection behind a Beta gate
whose off state restores the old check exactly, and add ACTION REQUIRED with the user's
step and the gate to disable, so objects created before the upgrade can still be
updated. CRD markers and CEL cannot read a gate, so for a CRD object such a rejection
goes in the webhook. Kueue validates its configuration file at startup, before the
webhook server runs, so a gated rejection of a config goes in the startup validation
(`pkg/config`). Otherwise, on CRD APIs use validation markers and CEL, and run
`make lint-api`; the Configuration API is not a CRD and takes no markers. Test markers
and CEL in integration tests. To raise a cap later, bring scale evidence or document the
performance caveat; benchmarks are not a hard prerequisite.

### MR-G6 Keep existing users working across upgrades, downgrades and gate changes

Follow [deleted-backwards-compatibility-code][compat-code]. In addition, set the bar by
stage, as the [Kubernetes deprecation policy][k8s-deprecation] does: Alpha features and APIs
may change with no migration, and a bug fix wins over Alpha compatibility; anything past
Alpha never breaks in a patch release, and breaking a Beta behaviour takes a new field or
mode. Say what happens to objects created by the previous version, and to objects a
feature created when its gate is turned off or Kueue is downgraded to the previous minor:
admitted charges are kept, nothing gets stuck, and recovery code runs outside the gated
block. Keep cleanup code for old state for at least two releases. Keep a deprecated field
working while its API version is supported, and remove it only in a new API version.
Deprecate a flag as that policy says for its stage. Make a new default map to today's
behaviour. New startup validation must load every config that loads today, unless the
refusal is gated (MR-G5, MR-I5). Treat renames of user-facing resources as breaking, in a
dedicated PR. Retire a CRD version in steps: storage first,
then `served: false`, then removal.

### MR-G7 Plan the exit of every feature gate

A gate is temporary: at GA it is locked to its default and removed a few releases later,
so it can't be the lasting on/off switch. When you add one, say how it ends: graduation
after user feedback, a Configuration or API field when users need a lasting choice, or
removal with the feature. Don't leave a feature in Beta with known blockers that prevent
GA; move it back to Alpha so the gap is visible.

### MR-G8 Per-workload overrides only tighten what the admin set

A per-workload field or annotation may make a cluster policy stricter, never looser:
reject values (0, a larger one) that turn off or exceed what the admin configured.
Skip the check only on admin-only paths, and say so in the KEP's Risks.

### MR-G9 Work on every supported Kubernetes version

Use a Kubernetes API or feature only when every Kubernetes version Kueue supports has it,
or when Kueue discovers it at runtime and works without it on versions that do not serve
it (for example `RegisterDeviceTaintRuleInformer`). Guard a version-specific workaround
with a version check, or a gate, and a removal to-do tied to that version's end of life.

### MR-G10 [simple] kueuectl behaves like kubectl

Give kueuectl flags, output columns, `-o` formats, argument order and errors the
behaviour kubectl has for the same verb, and reuse the kubectl and cli-runtime machinery
(printers, `get` tables) in place of reimplementing it. Where kueuectl adds Kueue
semantics, say so in the help text.

[feature-gated-code]: ../../reviewer/feature-gated-code/SKILL.md
[gate-interaction]: ../../reviewer/buggy-behavior/feature-gate-interaction-bugs/SKILL.md
[compat-code]: ../../reviewer/buggy-behavior/deleted-backwards-compatibility-code/SKILL.md
[k8s-deprecation]: https://kubernetes.io/docs/reference/deprecation-policy/
