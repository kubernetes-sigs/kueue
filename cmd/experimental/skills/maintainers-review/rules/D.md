# D. Comments and docs

MR-D1 has no entry here: [comments](../../reviewer/comments/SKILL.md) covers it.

### MR-D2 [simple] Update what the change made stale

Follow [inaccurate-comments][inaccurate-comments]. In addition, fix the `ginkgo.By` texts
and user docs that your change makes false, and carry the "why" comments over when you
move or rewrite code.

### MR-D3 [simple] Temporary code names its exit

Follow [missing-deferred-removal-markers][removal-markers]. The removal condition can
also be a gate graduation or a minimum Kubernetes version, not only a release.

### MR-D4 Document new API and exported symbols for their reader

Follow [api-field-comments][api-field-comments]. In addition, give new exported functions
a doc comment, and state the default and the special values (0, unset). API godoc is
user-facing: use YAML field names, describe behaviour, and name the feature gate of a
gated field or annotation.

### MR-D5 [simple] Ship user docs with the behaviour

When a PR adds a user-visible feature, gate, annotation or integration, update the site
docs in the same PR: extend the page that covers the topic, add labels and annotations
to `site/data/labels_and_annotations.yaml`, and link the canonical page (feature-gate
setup) in place of repeating it. Keep samples in `site/static/examples/` and include them.

### MR-D6 [simple] zh-CN: mirror mechanical fixes, leave new prose to its owners

Write new or changed prose in `site/content/en` only; the zh-CN owners translate it in
a follow-up. Mirror mechanical fixes (commands, links, tables, typos, what
`make i18n-verify` needs) into the zh-CN counterpart.

### MR-D7 [simple] Edit manifests at the source, then regenerate

`make manifests` writes the CRDs, RBAC and webhook configuration in `config/components/`
from the Go types and markers, and `make update-helm` (which runs `manifests`) writes the generated chart
templates through `hack/processing-plan.yaml`. Edit the Go sources, the kustomize files
that no target generates, or `processing-plan.yaml`, then run
`make generate manifests update-helm`. Hand edits to generated files are overwritten.
Helm-only options go in `values.yaml` and the hand-written templates. Many users install
from the release manifests, so don't leave them behind with a Helm-only change to shared
behaviour. Give a new e2e suite its `-helm` twin.

[inaccurate-comments]: ../../reviewer/comments/inaccurate-comments/SKILL.md
[removal-markers]: ../../reviewer/comments/missing-deferred-removal-markers/SKILL.md
[api-field-comments]: ../../reviewer/api-field-comments/SKILL.md
