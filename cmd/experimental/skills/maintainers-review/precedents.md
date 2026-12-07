# Maintainers review: precedents

This file is for people. It lists, for each rule, the maintainers who ask for it and one
to three of their review comments. The links point to the exact comment, and the quotes
are copied from it. Agents do not need this file to apply a rule.

The rules themselves are in [rules/](rules/). Where a rule now links another skill,
its precedents stay here as the record of why the rule exists.

## A. Diff and scope

### MR-A1 [simple] Change only the lines the fix needs

Raised by: mimowo, mbobrovskyi, tenzen-y, sohankunkerkar.

- mimowo on [#4086](https://github.com/kubernetes-sigs/kueue/pull/4086#discussion_r1939288583): "nit, revert empty line changes since this is to be cherry-picked, so to minimize changes of unnecessary conflicts."
- mbobrovskyi on [#11002](https://github.com/kubernetes-sigs/kueue/pull/11002#discussion_r3206550951): "Please revert the unnecessary removal of empty lines."
### MR-A2 One concern per PR

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#16098](https://github.com/kubernetes-sigs/kueue/pull/16098#discussion_r4093436872): "This looks like a good fix / performance optimization unrelated to the PR, could you send a bugfix for that?"
- mbobrovskyi on [#18880](https://github.com/kubernetes-sigs/kueue/pull/18880#issuecomment-6920805612): "Could we split this into two PRs? PRs are squashed on merge, so the commit split is lost."
### MR-A3 [simple] Add code with its first user, and keep the exported surface small

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#12378](https://github.com/kubernetes-sigs/kueue/pull/12378#discussion_r3450676234): "This looks unused for now. Let's drop the unused ones out, so that we don't forget to add tests for them once they become used."
- mbobrovskyi on [#18411](https://github.com/kubernetes-sigs/kueue/pull/18411#discussion_r4491181649): "Since this is now called only from cmd/kueue/main.go, I'd drop the exported wrapper"
### MR-A4 Agree on the design before the code

Raised by: mimowo, tenzen-y, sohankunkerkar.

- mimowo on [#10587](https://github.com/kubernetes-sigs/kueue/pull/10587#discussion_r3102044825): "The API changes should first go via KEP design phase."
- tenzen-y on [#6541](https://github.com/kubernetes-sigs/kueue/pull/6541#pullrequestreview-3119290372): "This seems to be a new scheduling mechanism. So, could you open KEP"
### MR-A5 Change only the case the issue names

Raised by: sohankunkerkar.

- sohankunkerkar on [#16060](https://github.com/kubernetes-sigs/kueue/pull/16060#discussion_r4151898536): "If we remove the check, that case starts holding cohort capacity it doesn't hold on main (in my test this blocked another CQ), so I'd keep Nominal < val and add your 4 CPU example as a test."
- sohankunkerkar on [#13749](https://github.com/kubernetes-sigs/kueue/pull/13749#discussion_r3736938089): "That's wider than #6185 asks for, so worth narrowing if this approach moves forward in any form."

## B. Simplicity and reuse

### MR-B1 [simple] Reuse before you write

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#9726](https://github.com/kubernetes-sigs/kueue/pull/9726#discussion_r2906914378): "Instead of that use our helper in pkg/util/client/client.go"
- sohankunkerkar on [#18632](https://github.com/kubernetes-sigs/kueue/pull/18632#discussion_r4571411927): "nit: Could we share these name checks with `validateDeviceClassMappings` in a small helper, so the two lists can't drift?"
- mbobrovskyi on [#18445](https://github.com/kubernetes-sigs/kueue/pull/18445#discussion_r4512253926): "If they drift, MultiKueue skips the workload but core never finishes it, so the remote Job keeps running. Can we move the check to `pkg/workload` and use it in both places?"
### MR-B2 [simple] Every guard, variable and parameter earns its place

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#14316](https://github.com/kubernetes-sigs/kueue/pull/14316#discussion_r4085483924): "no need o implement an optimal interface with empty implementation."
- mimowo on [#3848](https://github.com/kubernetes-sigs/kueue/pull/3848#discussion_r1886337797): "It duplicates the information which is already present. It is hard to assess correctness with the duplicated information."
### MR-B3 [simple] Keep control flow flat and named

Raised by: mimowo, tenzen-y, sohankunkerkar.

- mimowo on [#18397](https://github.com/kubernetes-sigs/kueue/pull/18397#discussion_r4490374279): "Can you wrap this in a named function to reflect better on the intention of the code?"
- sohankunkerkar on [#18127](https://github.com/kubernetes-sigs/kueue/pull/18127#discussion_r4609150841): "could this four-line condition be a small named helper"
- tenzen-y on [#15885](https://github.com/kubernetes-sigs/kueue/pull/15885#discussion_r4174829380): "Instead of an anonymous function, we should define a dedicated function in this file."
### MR-B4 Fix the same bug in sibling places, or track it

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mbobrovskyi on [#16221](https://github.com/kubernetes-sigs/kueue/pull/16221#discussion_r4110109300): "Should we add the same for LeaderWorkerSet and StatefulSet as well?"
- tenzen-y on [#5215](https://github.com/kubernetes-sigs/kueue/pull/5215#discussion_r2084731063): "I have the same comments in other places."
### MR-B5 [simple] Named constants and typed keys

Raised by: mimowo, tenzen-y, mbobrovskyi.

- mimowo on [#17680](https://github.com/kubernetes-sigs/kueue/pull/17680#discussion_r4413978981): "the benefit of using workload.Reference is strong typing, plus it immediately informs the reader workload is the key."
- tenzen-y on [#11943](https://github.com/kubernetes-sigs/kueue/pull/11943#discussion_r3364001251): "Can you make the delay time a constant at the top of this file?"
### MR-B6 Put code where it belongs

Raised by: mimowo, sohankunkerkar, mbobrovskyi.

- mimowo on [#14820](https://github.com/kubernetes-sigs/kueue/pull/14820#discussion_r4008132846): "Please move the helpers t `tas_spreading.go` all the helper functions, by analogy to tas_elastic_worklaods.go and tas_balanced_placement.go"
- mimowo on [#15677](https://github.com/kubernetes-sigs/kueue/pull/15677#discussion_r4079828497): "We should avoid Ray-specific "if" in the generic reconciler. I think we may introduce an optional interface like JobWithCustomEquivalenceOptions, …"
- mbobrovskyi on [#20052](https://github.com/kubernetes-sigs/kueue/pull/20052#discussion_r4757631688): "Please show the interface, or explain why the existing `PodsReady` cannot carry this."
### MR-B7 Start simple, and back performance claims with numbers

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#11210](https://github.com/kubernetes-sigs/kueue/pull/11210#discussion_r3315468352): "I would start simple, and complicate code when we prove this is a bottlneck."
- sohankunkerkar on [#12520](https://github.com/kubernetes-sigs/kueue/pull/12520#discussion_r3494856808): "is O(active + inadmissible) with a heap.List() allocation on every call."

## C. Naming and Go style

### MR-C1 [simple] Names say exactly what the thing is or does

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#14316](https://github.com/kubernetes-sigs/kueue/pull/14316#discussion_r4099429245): "I think the name of the function is misleading, because it will return true also for regular ElasticJobs"
- sohankunkerkar on [#17526](https://github.com/kubernetes-sigs/kueue/pull/17526#discussion_r4408227953): "This now writes the spec and removes the annotation, so the name is misleading. Maybe `SyncWaitForPodsReady`?"
### MR-C2 [simple] Follow the local naming conventions

Raised by: mimowo, tenzen-y, sohankunkerkar.

- mimowo on [#10917](https://github.com/kubernetes-sigs/kueue/pull/10917#discussion_r3181439093): "nit, let's use "find" prefixes, get suggests a simple get operation as if the value was preconputed."
- tenzen-y on [#15000](https://github.com/kubernetes-sigs/kueue/pull/15000#discussion_r4077609453): "NITS: Go uses field names as getter functions."
### MR-C3 Use Kueue's vocabulary

Raised by: tenzen-y, sohankunkerkar.

- tenzen-y on [#11720](https://github.com/kubernetes-sigs/kueue/pull/11720#discussion_r3404494109): "The API should be descriptive. The `Checks` is a common word. So, we should use Kueue Kueue-specific `AdmissionCheck` terminology here."
- sohankunkerkar on [#14589](https://github.com/kubernetes-sigs/kueue/pull/14589#discussion_r4396895200): "Kueue already uses "reclaim" for `reclaimWithinCohort` (taking back borrowed quota)"
### MR-C4 [simple] Use the Go and Kubernetes idioms the codebase uses

Raised by: tenzen-y, mbobrovskyi.

- tenzen-y on [#13224](https://github.com/kubernetes-sigs/kueue/pull/13224#discussion_r3892484276): "nit: Using cmp.Or capability."
- mbobrovskyi on [#9781](https://github.com/kubernetes-sigs/kueue/pull/9781#discussion_r2912901559): "We are trying to avoid std aliases."

## D. Comments and docs

### MR-D1 [simple] Comments explain why

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#9615](https://github.com/kubernetes-sigs/kueue/pull/9615#discussion_r2929823945): "nit, but this is self explanatory. I think comments are useful if they bring some readabilty, here the comment just eats one line"
- tenzen-y on [#13571](https://github.com/kubernetes-sigs/kueue/pull/13571#discussion_r3792140261): "It would be better to avoid leaving comments for HOW."
### MR-D2 [simple] Update what the change made stale

Raised by: mimowo, sohankunkerkar, mbobrovskyi.

- mbobrovskyi on [#17575](https://github.com/kubernetes-sigs/kueue/pull/17575#discussion_r4527225797): "With this change, two comments that explain the default LocalQueue guard are no longer accurate:"
- sohankunkerkar on [#15503](https://github.com/kubernetes-sigs/kueue/pull/15503#discussion_r4031633019): "Comment says "only set when strictly positive" but we set it whenever the pointer is non-nil."
### MR-D3 [simple] Temporary code names its exit

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- sohankunkerkar on [#17526](https://github.com/kubernetes-sigs/kueue/pull/17526#discussion_r4408219986): "When do we stop reading the Workload annotation? I'd add that to the KEP so this fallback has a removal plan."
<!-- skillsaw-disable-next-line content-placeholder-text -->
- mimowo on [#8341](https://github.com/kubernetes-sigs/kueue/pull/8341#discussion_r2775622134): "Please also include the issue in the TODO comments #9022, like TODO(#9022): ..."
### MR-D4 Document new API and exported symbols for their reader

Raised by: mimowo, tenzen-y, sohankunkerkar.

- mimowo on [#10610](https://github.com/kubernetes-sigs/kueue/pull/10610#discussion_r3153211083): "List the possible values, say "Possible values are: " and describe their semantics briefly."
- tenzen-y on [#17559](https://github.com/kubernetes-sigs/kueue/pull/17559#discussion_r4492181368): "API documentation is user-facing. So, we should use non-implementation-specific terms."
### MR-D5 [simple] Ship user docs with the behaviour

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mbobrovskyi on [#17575](https://github.com/kubernetes-sigs/kueue/pull/17575#issuecomment-6772351377): "Could we also add a short note to `site/content/en/docs/tasks/run/deployment.md`?"
- tenzen-y on [#13308](https://github.com/kubernetes-sigs/kueue/pull/13308#discussion_r4105052844): "Instead of a dedicated page, can you just add the description to"
### MR-D6 [simple] zh-CN: mirror mechanical fixes, leave new prose to its owners

Raised by: mimowo, mbobrovskyi.

- mimowo on [#8376](https://github.com/kubernetes-sigs/kueue/pull/8376#discussion_r2667964884): "I would suggest to drop the translation form this PR. Translation can be done in a follow up PR, and we have dedicated reviewers / approvers for that."
- mbobrovskyi on [#5899](https://github.com/kubernetes-sigs/kueue/pull/5899#discussion_r2192528144): "Shouldn't we also update the zh-CN version?"
### MR-D7 [simple] Edit manifests at the source, then regenerate

Raised by: mbobrovskyi.

- mbobrovskyi on [#6682](https://github.com/kubernetes-sigs/kueue/pull/6682#discussion_r2348528006): "Many users install Kueue using manifests instead of Helm."
- mbobrovskyi on [#15242](https://github.com/kubernetes-sigs/kueue/pull/15242#discussion_r4014598029): "Could you please rebase your branch and make the update in `processing-plan.yaml` instead?"

## E. Logging, errors, events

### MR-E1 [simple] Pick log verbosity from the Logging Policy table

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#17675](https://github.com/kubernetes-sigs/kueue/pull/17675#discussion_r4634625218): "nit, use v3 accorting to our logging policy"
- tenzen-y on [#9795](https://github.com/kubernetes-sigs/kueue/pull/9795#discussion_r2919823066): "the default logs (V2) should be minimized as much as possible."
### MR-E2 [simple] Use the propagated logger and context

Raised by: mimowo, tenzen-y, mbobrovskyi.

- tenzen-y on [#6325](https://github.com/kubernetes-sigs/kueue/pull/6325#discussion_r2245709937): "We should use the propagated logger from reconciler since it has reconcile request objects."
- mimowo on [#8964](https://github.com/kubernetes-sigs/kueue/pull/8964#discussion_r2820930836): "Don't use background context, propagate from the top. This is important for logging"
### MR-E3 Handle every error exactly once

Raised by: mimowo, sohankunkerkar, mbobrovskyi.

- mimowo on [#11141](https://github.com/kubernetes-sigs/kueue/pull/11141#discussion_r3267445590): "do not silence errors, at least log them"
- sohankunkerkar on [#14131](https://github.com/kubernetes-sigs/kueue/pull/14131#discussion_r3753581465): "I think `usageErr` gets swallowed when `cqInCache` is true."
### MR-E4 Panic only on a broken internal contract

Raised by: mimowo.

- mimowo on [#8993](https://github.com/kubernetes-sigs/kueue/pull/8993#discussion_r2770698746): "I would rather panic here with the message. I looked at all the so-far invocations and I think in all cases here should be no nil passed. This will …"
- mimowo on [#11927](https://github.com/kubernetes-sigs/kueue/pull/11927#discussion_r3382622390): "I would rather panic in the code than keep such dangerous skips which may later cause failures when we forget to set it from some code place."
### MR-E5 [simple] Events, conditions and metrics change only on a real change

Raised by: mimowo, sohankunkerkar.

- sohankunkerkar on [#16857](https://github.com/kubernetes-sigs/kueue/pull/16857#discussion_r4339639770): "Could we emit only when the QuotaReserved reason or message changes"
- mimowo on [#4086](https://github.com/kubernetes-sigs/kueue/pull/4086#discussion_r1939620452): "wrap it also in `TruncateEventMessage`, since we are exposing the `err` it might be arbitrarily long"

## F. Controllers and API calls

### MR-F1 Send fewer API requests

Raised by: mimowo, sohankunkerkar, mbobrovskyi.

- mimowo on [#13015](https://github.com/kubernetes-sigs/kueue/pull/13015#discussion_r3577039133): "Seems like we may be producing unnecessary API requests. Shouldn't we guard sending the request by equivalence check?"
- mbobrovskyi on [#9091](https://github.com/kubernetes-sigs/kueue/pull/9091#discussion_r2794184748): "There could be thousands of pods in this namespace. We need to add indexer for this."
### MR-F2 Clean up in-memory state, and copy shared objects only to change them

Raised by: mimowo, sohankunkerkar, mbobrovskyi.

- mimowo on [#18219](https://github.com/kubernetes-sigs/kueue/pull/18219#discussion_r4602944076): "This is in-memory state. Do we have some unit or integration tests to confirm there is no leak?"
- mimowo on [#15571](https://github.com/kubernetes-sigs/kueue/pull/15571#discussion_r4019601108): "Use DeepCopy before AdjustResources. This is currently required because otherwise the workload .spec may get extended with the new changes, which may be committed to ETCD on some code paths."
- mbobrovskyi on [#19868](https://github.com/kubernetes-sigs/kueue/pull/19868#discussion_r4755604623): "nit: `DeepCopy` of both templates on every update is not needed. The specs are only compared, so a shallow copy is enough."
### MR-F3 Survive restarts and leader changes

Raised by: mimowo, tenzen-y.

- mimowo on [#7312](https://github.com/kubernetes-sigs/kueue/pull/7312#discussion_r2546320227): "We need to also add the code to Create, the reason is that this event is called on Kueue restart."
- tenzen-y on [#6601](https://github.com/kubernetes-sigs/kueue/pull/6601#discussion_r2305216917): "Can you support LeaderElection?"
### MR-F4 Event handlers filter; Reconcile does the work and retries

Raised by: mimowo.

- mimowo on [#5873](https://github.com/kubernetes-sigs/kueue/pull/5873#discussion_r2345015783): "it is performing heavy operations (API requests) in event handlers, which are supposed to be very fast"
- mimowo on [#11943](https://github.com/kubernetes-sigs/kueue/pull/11943#discussion_r3371526145): "Unconditional constant using generic `draRequeueDelay` delay on errors is usually a code smell, because it eliminates the controller-runtime native …"
### MR-F5 Webhooks stay fast and handle UPDATE

Raised by: mimowo, mbobrovskyi.

- mimowo on [#9726](https://github.com/kubernetes-sigs/kueue/pull/9726#discussion_r2920021916): "we cannot call the Patch from within PodSets(), because PodSets() is called from webhooks for validation and defaulting. Those need to be super fast, …"
- mbobrovskyi on [#17575](https://github.com/kubernetes-sigs/kueue/pull/17575#issuecomment-6522745235): "Default() calls ApplyDefaultLocalQueue on UPDATE as well."
### MR-F6 Handle pod groups in jobframework changes

Raised by: mbobrovskyi.

- mbobrovskyi on [#16994](https://github.com/kubernetes-sigs/kueue/pull/16994#discussion_r4322003055): "For pod groups, `EnsureWorkloadOwnedByAllMembers` adds plain owner references to the pods, without a controller reference."
- mbobrovskyi on [#19266](https://github.com/kubernetes-sigs/kueue/pull/19266#discussion_r4744166293): "A new required method on `ComposableJob` would break any out-of-tree implementation."
### MR-F7 Keep queue-manager and cache locks short, and never drop the only trigger

Raised by: sohankunkerkar.

- sohankunkerkar on [#10785](https://github.com/kubernetes-sigs/kueue/pull/10785#discussion_r3183687506): "Dropping isn't safe."
- sohankunkerkar on [#9096](https://github.com/kubernetes-sigs/kueue/issues/9096#issuecomment-4065297131): "The scheduler updates that state concurrently, so the comparator sees inconsistent values mid-sort, breaking transitivity."

## G. Feature gates, API, upgrades

### MR-G1 Gate new and risky behaviour, and check the gate first

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- tenzen-y on [#17781](https://github.com/kubernetes-sigs/kueue/pull/17781#discussion_r4645895869): "To clarify, all new alpha logic should be guarded by a feature gate."
- mimowo on [#5861](https://github.com/kubernetes-sigs/kueue/pull/5861#discussion_r2184621304): "nit, First check feature gate to ensure any "new" functions are not called when disabled"
- sohankunkerkar on [#14802](https://github.com/kubernetes-sigs/kueue/issues/14802#issuecomment-5479169504): "behind a gate since it changes assignment for existing pod groups."
### MR-G2 [simple] Standard gate stages and entries

Raised by: mimowo, tenzen-y.

- mimowo on [#15049](https://github.com/kubernetes-sigs/kueue/pull/15049#discussion_r3915662157): "I think this is a bugfix and for bugfixes we rather introduce FGs which are enabled by default. When CPking for risky changes we sometimes change to …"
- tenzen-y on [#13797](https://github.com/kubernetes-sigs/kueue/pull/13797#issuecomment-5355108806): "Those cherry picks should have "0.18, Alpha, disabled by default" and "0.19, Alpha, disabled by default" changes."
### MR-G3 Add the smallest API that a user story needs

Raised by: mimowo, tenzen-y, sohankunkerkar.

- tenzen-y on [#5981](https://github.com/kubernetes-sigs/kueue/pull/5981#discussion_r2293140047): "The API has highly maintainance costs since we can NOT break that w/o API version change"
- mimowo on [#14554](https://github.com/kubernetes-sigs/kueue/pull/14554#discussion_r3966756816): "Do we have use cases for this? If the use cases are unclear for now let's drop."
- tenzen-y on [#15136](https://github.com/kubernetes-sigs/kueue/issues/15136#issuecomment-5640522364): "I don't think we should support the user scenario in multiple ways. The user scenarios should be supported in one way atomically."
### MR-G4 Follow the Kubernetes API conventions

Raised by: mimowo, tenzen-y.

- tenzen-y on [#7570](https://github.com/kubernetes-sigs/kueue/pull/7570#discussion_r2543766166): "This is a typical object reference pattern which should have a `ref` suffix."
- mimowo on [#8971](https://github.com/kubernetes-sigs/kueue/pull/8971#discussion_r2888547079): "maybe instead of `boolean` we could have something more generic like enum `mode` with options like `Disabled` or `TokenReview`, we could then …"
- tenzen-y on [#4301](https://github.com/kubernetes-sigs/kueue/pull/4301#discussion_r1967876496): "My PoV, we do not want to have multiple ways to represent Admitted or NotAdmitted."
### MR-G5 Validate new fields strictly, with markers, and test it

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#17559](https://github.com/kubernetes-sigs/kueue/pull/17559#discussion_r4387154358): "Probably `+kubebuilder:validation:Minimum=1`? Using =0 is no-op"
- tenzen-y on [#19348](https://github.com/kubernetes-sigs/kueue/pull/19348#discussion_r4667362613): "Can you implement CRD marker test? We can implement those in integration test."
- mbobrovskyi on [#19204](https://github.com/kubernetes-sigs/kueue/pull/19204#discussion_r4677314345): "Can we keep the old comparison here, so turning the gate off really restores the old behavior?"
### MR-G6 Keep existing users working across upgrades, downgrades and gate changes

Raised by: mimowo, tenzen-y, sohankunkerkar.

- mimowo on [#8530](https://github.com/kubernetes-sigs/kueue/pull/8530#discussion_r2681240298): "we cannot remove this code in the PR, because upgrading Kueue will not work - nothing will remove the finalizers from pre-existing workloads. So we …"
- tenzen-y on [#17227](https://github.com/kubernetes-sigs/kueue/pull/17227#issuecomment-6223418138): "We should keep avoiding breaking anything (excluding the alpha feature) so that they can easily update the Kueue patch version, since they expect no breaking changes in the patch version."
- sohankunkerkar on [#13969](https://github.com/kubernetes-sigs/kueue/issues/13969#issuecomment-5228208595): "The clearing code sits inside the DRA-gated block, so disabling the  gate is a one-way door."
### MR-G7 Plan the exit of every feature gate

Raised by: mimowo.

- mimowo on [#10406](https://github.com/kubernetes-sigs/kueue/pull/10406#issuecomment-4379842534): "Feature gates are useful to start with a speculative feature, or risky feature, but once we collect user feedback we should either deprecate feature gates, or graduate to GA."
- mimowo on [#7316](https://github.com/kubernetes-sigs/kueue/pull/7316#discussion_r2444094136): "We cannot just remove the feature gate. We need to introduce API instead which will be able to express the preferences."
- mimowo on [#7525](https://github.com/kubernetes-sigs/kueue/pull/7525#discussion_r2491165885): "Downgrading the feature to Alpha is a strong signal to the community that the issues exist, and we should prioritize solving the known problems."
### MR-G8 Per-workload overrides only tighten what the admin set

Raised by: sohankunkerkar, tenzen-y.

- tenzen-y on [#15503](https://github.com/kubernetes-sigs/kueue/pull/15503#discussion_r4074205748): "we should not allow batch-users to disable recoveryTimeout. Whether to disable it is handled by cluster-level configuration."
- sohankunkerkar on [#18601](https://github.com/kubernetes-sigs/kueue/pull/18601#issuecomment-6937890468): "On #15503 we rejected 0 for `recoveryTimeoutSeconds`, because turning a cluster timeout off is the admin's call."
### MR-G9 Work on every supported Kubernetes version

Raised by: mimowo.

- mimowo on [#13749](https://github.com/kubernetes-sigs/kueue/pull/13749#discussion_r3735528292): "I would do it only when all supported version of k8s have MAP stable."
- mimowo on [#17686](https://github.com/kubernetes-sigs/kueue/pull/17686#discussion_r4361446989): "k8s 1.34 is EOF in just 4 days so we can already prepare a PR to drop it from our testing grid, and drop this check; see: https://kubernetes.io/releases/#release-history"
### MR-G10 [simple] kueuectl behaves like kubectl

Raised by: mbobrovskyi.

- mbobrovskyi on [#17881](https://github.com/kubernetes-sigs/kueue/pull/17881#discussion_r4415877199): "That matches kubectl's --chunk-size=0 ("Pass 0 to disable"). I'd keep 0 working and reject only negative values."
- mbobrovskyi on [#3363](https://github.com/kubernetes-sigs/kueue/issues/3363#issuecomment-2444710495): "We are aiming to make `kjobctl` as similar to `kubectl` as possible."

## H. Tests

### MR-H1 Prove that every new test and branch can fail

Raised by: mimowo, sohankunkerkar, mbobrovskyi.

- mimowo on [#9670](https://github.com/kubernetes-sigs/kueue/pull/9670#discussion_r2953337768): "The test is pretty long - can you point which assert(s) fail without the change?"
- sohankunkerkar on [#17388](https://github.com/kubernetes-sigs/kueue/pull/17388#discussion_r4309100117): "But no test covers it: if I delete this line, every test still passes."
### MR-H2 Test at the cheapest level, through the entry point, in a realistic setup

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#18449](https://github.com/kubernetes-sigs/kueue/pull/18449#discussion_r4496749594): "Yes, the test is pretty useless, test rather the predicates Update / Create / Delete, or Reconciler - higher level abstractions, not the inner …"
- mimowo on [#7341](https://github.com/kubernetes-sigs/kueue/pull/7341#discussion_r2473657760): "Instead of changing the assert I prefer to change the setup to more realistic."
### MR-H3 [simple] Extend the existing table test

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- tenzen-y on [#13885](https://github.com/kubernetes-sigs/kueue/pull/13885#discussion_r3884162340): "We should not implement such tests. We should add new case to the existing TestScheduleForTAS instead."
- mimowo on [#10623](https://github.com/kubernetes-sigs/kueue/pull/10623#discussion_r3112361724): "Let's add a new test case rather than modifying the existing one"
### MR-H4 [simple] Keep the table shape standard and lean

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#11208](https://github.com/kubernetes-sigs/kueue/pull/11208#discussion_r3430640556): "nit, use the featureGates map pattern, it is more flexitble than `featureGateDisabled` which may run into conflicts when we have more gates."
- sohankunkerkar on [#17451](https://github.com/kubernetes-sigs/kueue/pull/17451#discussion_r4339899202): "could you drop these wantEvents: nil lines (4 of them)?"
### MR-H5 [simple] Compare errors by identity

Raised by: mimowo, tenzen-y, mbobrovskyi.

- tenzen-y on [#12293](https://github.com/kubernetes-sigs/kueue/pull/12293#discussion_r3429256054): "This is untipattern. So, can you use error comparision pattern? We can introduce `wantError error` instead of `wantErrSubstring string`."
- mbobrovskyi on [#17437](https://github.com/kubernetes-sigs/kueue/pull/17437#discussion_r4322541524): "I'd prefer replacing them with sentinel errors and asserting with `cmpopts.EquateErrors()`."
- mbobrovskyi on [#19903](https://github.com/kubernetes-sigs/kueue/pull/19903#discussion_r4735471899): "`cmpopts.EquateErrors()` doesn't work here, because `errors.Is` compares `*StatusError` by pointer."
### MR-H6 [simple] Explicit, minimal test objects

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- tenzen-y on [#15648](https://github.com/kubernetes-sigs/kueue/pull/15648#discussion_r4040383057): "We should intentioanally implement duplicated codes in test so that we can fail when the prod code sprcification is far from test codes."
- sohankunkerkar on [#14729](https://github.com/kubernetes-sigs/kueue/pull/14729#discussion_r3837221102): "This previous assignment sums to 4 and count above is 4, so we only exercise the equal-count branch."
### MR-H7 [simple] One `ginkgo.It` per scenario

Raised by: mimowo, tenzen-y.

- mimowo on [#17803](https://github.com/kubernetes-sigs/kueue/pull/17803#discussion_r4389062965): "Don't use DescribeTable, add two It tests."
- tenzen-y on [#19514](https://github.com/kubernetes-sigs/kueue/pull/19514#issuecomment-7138167852): "We typicall use DescribeTable for webhook and CRD marker test since it is actually almost Unit Test."
### MR-H8 [simple] Ginkgo steps, timeouts and cleanup

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#18223](https://github.com/kubernetes-sigs/kueue/pull/18223#discussion_r4484027211): "Can you add descripive ginkgo.By steps for each of the steps?"
- mimowo on [#9742](https://github.com/kubernetes-sigs/kueue/pull/9742#discussion_r3219423734): "Instead of defer, can we delete the slices in AfterEach / AfterAll as we normally do for other resources?"
### MR-H9 [simple] Debuggable assertions

Raised by: mimowo, tenzen-y, mbobrovskyi.

- tenzen-y on [#3026](https://github.com/kubernetes-sigs/kueue/pull/3026#discussion_r1805313707): "Could you use the propagated gomega instance so that we can easily identify the error place during debug?"
- mimowo on [#12045](https://github.com/kubernetes-sigs/kueue/pull/12045#discussion_r3469528387): "avoid asserting on bools because they are hard to debug."
### MR-H10 Test both gate states, and scope test state

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- tenzen-y on [#6973](https://github.com/kubernetes-sigs/kueue/pull/6973#discussion_r2375824093): "We should avoid enabling such Alpha feature at global level. We should set the FG only in the affected case."
- mbobrovskyi on [#13382](https://github.com/kubernetes-sigs/kueue/pull/13382#discussion_r4068706381): "Please mention in the test case name that `PodIntegrationVerifyRoleRequests` is disabled. Also, add a test case with this feature enabled."
### MR-H11 Show new tests are stable, and fix flakes at the root

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#9331](https://github.com/kubernetes-sigs/kueue/pull/9331#discussion_r2821734322): "Please run it locally or on CI 100 / 200 times"
- sohankunkerkar on [#9570](https://github.com/kubernetes-sigs/kueue/pull/9570#discussion_r2870449063): "I don't think this is the right fix. It will alleviate the symptom but not the root cause."
### MR-H12 CI and release scripts run in `make verify`, have tests, and fail loudly

Raised by: mbobrovskyi.

- mbobrovskyi on [#18135](https://github.com/kubernetes-sigs/kueue/pull/18135#discussion_r4492844888): "The postsubmit then skips the commit with exit 0, which goes against the rc=2 "fail instead of skip" rule in pick_exact. A misconfigured clone would silently skip every main commit."
- mbobrovskyi on [#18919](https://github.com/kubernetes-sigs/kueue/pull/18919#discussion_r4590904996): "Otherwise nothing catches a regression once kustomize is gone."

## I. PR, release note, review loop

### MR-I1 [simple] Release note and kind for users

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#11877](https://github.com/kubernetes-sigs/kueue/pull/11877#issuecomment-4647960890): "please update the release note, the prefix should always be the feature / area, not "fix" ."
- mimowo on [#17859](https://github.com/kubernetes-sigs/kueue/pull/17859#issuecomment-6463821637): "For action required I would expect recommendation what admins need to do."
- tenzen-y on [#17227](https://github.com/kubernetes-sigs/kueue/pull/17227#issuecomment-6222235399): "let's just add the action required section since some users probably have a Grafana dashboard based on the scraped Loki logging. After this PR, their dashboard will be broken, and they will have to bump the logging levels to v3."
### MR-I2 [simple] Describe the problem, the choice and the evidence

Raised by: mimowo, sohankunkerkar, mbobrovskyi.

- mimowo on [#9211](https://github.com/kubernetes-sigs/kueue/pull/9211#issuecomment-3906940450): "Could you describe what the user-facing problem is with the old code?"
- mbobrovskyi on [#18387](https://github.com/kubernetes-sigs/kueue/pull/18387#issuecomment-6667818380): "could you add the test evidence to "Useful notes for your reviewer"?"
### MR-I3 [simple] Accurate title and issue links

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#5678](https://github.com/kubernetes-sigs/kueue/pull/5678#issuecomment-3005539322): "Instead of Fixes please use prefix "Part of" or "KEP for", because "Fixes" is recognized by the robot which would auto-close the entire"
- mbobrovskyi on [#18130](https://github.com/kubernetes-sigs/kueue/pull/18130#issuecomment-6626256408): "Please update the PR title and description: tone_instructions and AGENTS.md are no longer changed."
### MR-I4 [simple] Clean commit messages and history

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- tenzen-y on [#16220](https://github.com/kubernetes-sigs/kueue/pull/16220#issuecomment-5835739024): "Using "#" in commit messages is banned by the Kubernetes Organization."
- mimowo on [#16688](https://github.com/kubernetes-sigs/kueue/pull/16688#issuecomment-6080040020): "please squash the commits, the system sometimes displays the warning about conflicts if it conflicts with interim commits."
### MR-I5 Plan cherry-picks

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#8071](https://github.com/kubernetes-sigs/kueue/pull/8071#issuecomment-3612389291): "If this is user-observable we need release note and cherrypick, right?"
- sohankunkerkar on [#17336](https://github.com/kubernetes-sigs/kueue/pull/17336#issuecomment-6273235448): "The bug comes from #13635, which made this gauge go up and down by one per Workload. release-0.19 doesn't contain #13635."
- mbobrovskyi on [#11514](https://github.com/kubernetes-sigs/kueue/pull/11514#discussion_r4208643665): "We need to cherry-pick this to release-0.19."
### MR-I6 [simple] Classify a CI failure before retesting

Raised by: mimowo, tenzen-y.

- tenzen-y on [#6686](https://github.com/kubernetes-sigs/kueue/pull/6686#issuecomment-3238014305): "We typically open an issue like (https://github.com/kubernetes-sigs/kueue/issues/6699) once we face new flake test …"
- mimowo on [#11008](https://github.com/kubernetes-sigs/kueue/pull/11008#issuecomment-4443458496): "please check if rhis is releated, or a known flake"
### MR-I7 [simple] Close the review loop and stay rebased

Raised by: mimowo, tenzen-y, sohankunkerkar, mbobrovskyi.

- mimowo on [#12412](https://github.com/kubernetes-sigs/kueue/pull/12412#issuecomment-4791368688): "please make sure all comments are addressed - a small comment "done/fixed" will do for the simpler ones, and marking as resolved."
- tenzen-y on [#14348](https://github.com/kubernetes-sigs/kueue/pull/14348#issuecomment-5305697365): "can you rebase this PR onto the main branch since I fixed the main branch CI issue"
### MR-I8 Own the PR and its replies

Raised by: mimowo, sohankunkerkar.

- mimowo on [#12045](https://github.com/kubernetes-sigs/kueue/pull/12045#discussion_r3414606060): "instead of drafting the response, use AI for brainstorming, knowledge collection etc. Then write the response by yourself"
- mimowo on [#18604](https://github.com/kubernetes-sigs/kueue/pull/18604#issuecomment-6922944113): "Do you have a use case for this check on your platform, or this is just AI found issue?"
### MR-I9 Pin each dependency once, and keep the Go minimum

Raised by: mbobrovskyi.

- mbobrovskyi on [#17152](https://github.com/kubernetes-sigs/kueue/pull/17152#issuecomment-6160196131): "We don't bump the minimum Go version in patch releases."
- mbobrovskyi on [#19262](https://github.com/kubernetes-sigs/kueue/pull/19262#discussion_r4663822962): "When a new release comes out, Dependabot bumps go.mod but e2e keeps installing v2.6.0."

## J. KEPs

### MR-J1 A KEP describes the design, not the code

Raised by: mimowo, tenzen-y, sohankunkerkar.

- mimowo on [#14616](https://github.com/kubernetes-sigs/kueue/pull/14616#discussion_r4047642753): "I think this is really too detailed for proposal. Proposal is a high level technical direction for the enhancement."
- tenzen-y on [#13163](https://github.com/kubernetes-sigs/kueue/pull/13163#discussion_r3789138451): "We should also add the Go API proposal after this sentence, which has the final Go API surface."
### MR-J2 Minimal Alpha, yes-or-no graduation criteria

Raised by: mimowo, tenzen-y, sohankunkerkar.

- tenzen-y on [#18131](https://github.com/kubernetes-sigs/kueue/pull/18131#discussion_r4473249977): "The graduation criteria should be one line bullet point per a single criteria so that we can answer those w/ YES or NO when we evaluate graduation."
- mimowo on [#10796](https://github.com/kubernetes-sigs/kueue/pull/10796#discussion_r3170279013): "add apoint to graduation criteria to re evaluate the approach before going to beta based on user feedback"
### MR-J3 Decide every feature combination, and reject the unsupported ones

Raised by: mimowo, tenzen-y, sohankunkerkar.

- sohankunkerkar on [#14589](https://github.com/kubernetes-sigs/kueue/pull/14589#discussion_r4396897769): "Can the KEP list how this interacts with Fair Sharing's candidate waves, PriorityBoost, ProvisioningRequest and WaitForPodsReady?"
- mimowo on [#7289](https://github.com/kubernetes-sigs/kueue/pull/7289#discussion_r2435152853): "Does the PR support mutating for MultiKueue? If yes, then please test, if not, then please add validation that when multikueue is used it still cannot be mutated."
- tenzen-y on [#18983](https://github.com/kubernetes-sigs/kueue/pull/18983#discussion_r4648550687): "Otherwise (or we don't know what users should behave), we should explicitly reject the use of MK and firstAvailable."
### MR-J4 [simple] Keep `kep.yaml` current

Raised by: mimowo, tenzen-y, sohankunkerkar.

- sohankunkerkar on [#16535](https://github.com/kubernetes-sigs/kueue/pull/16535#discussion_r4208624261): "Can you add latest-milestone and milestone.alpha?"
- tenzen-y on [#12776](https://github.com/kubernetes-sigs/kueue/pull/12776#discussion_r3867069396): "Let's make the future stage empty."
### MR-J5 Design for all integrations, not one

Raised by: tenzen-y.

- tenzen-y on [#14310](https://github.com/kubernetes-sigs/kueue/pull/14310#discussion_r3839337586): "We don't want to create a KEP per integration."
- tenzen-y on [#6475](https://github.com/kubernetes-sigs/kueue/pull/6475#issuecomment-4225483489): "OTOH, this approach is closed within Deployment integrations and is not standardized across all integrations. So, I'd like to pursue a kueue scheduler side approach to standardize such use cases."
### MR-J6 Check every claim about today's behaviour against main

Raised by: sohankunkerkar.

- sohankunkerkar on [#14104](https://github.com/kubernetes-sigs/kueue/pull/14104#discussion_r3895301597): "This assumes a status write propagates like a spec write. Today it doesn't in two places"
- sohankunkerkar on [#14700](https://github.com/kubernetes-sigs/kueue/pull/14700#discussion_r4644495484): "So this row doesn't match what happens today."

## K. Kueue invariants and scope

### MR-K1 Charge quota exactly, or refuse the Workload

Raised by: mimowo, tenzen-y, sohankunkerkar.

- mimowo on [#13382](https://github.com/kubernetes-sigs/kueue/pull/13382#issuecomment-6041539843): "Quota hijaking (running pods exceeding quota) is considered vulnerability (serious bug) in Kueue."
- tenzen-y on [#13601](https://github.com/kubernetes-sigs/kueue/pull/13601#discussion_r4098235981): "Can you add an item to avoid over-accounting? Otherwise, we should not graduate it to Beta since the accelerator is super expensive. Even 1 accelerator should not be wasted."
- sohankunkerkar on [#18171](https://github.com/kubernetes-sigs/kueue/issues/18171#issuecomment-6581991641): "We kept rejecting them in #10504 so that an unmapped GPU class can't skip quota."
### MR-K2 Write only what Kueue owns, with one writer per field

Raised by: mimowo, tenzen-y.

- mimowo on [#10936](https://github.com/kubernetes-sigs/kueue/pull/10936#discussion_r3289511425): "Kueue should not be setting the Job's conditions really."
- tenzen-y on [#16088](https://github.com/kubernetes-sigs/kueue/pull/16088#discussion_r4406042101): "Yes, this is actually an anti-pattern in K8S. The spec writer should be unique, like a human or a dedicated controller."
- mimowo on [#14590](https://github.com/kubernetes-sigs/kueue/pull/14590#discussion_r4602292092): "We shouldn't really be using loose mode from other places than scheduler. We only use loose from scheduler because it is very latency sensitive, and only in limited cases."
  Scope: the rule is wider than this quote. A new loose patch outside the scheduler is
  allowed when a comment says why the path can't take a conflict.
### MR-K3 Release what Kueue holds, and give every waiting state an exit

Raised by: sohankunkerkar, mbobrovskyi.

- sohankunkerkar on [#14700](https://github.com/kubernetes-sigs/kueue/pull/14700#discussion_r4644535059): "If the buffer can't be created, the timeout never starts and the workload holds quota forever. Measuring from quota reservation would cover that."
- mbobrovskyi on [#14597](https://github.com/kubernetes-sigs/kueue/pull/14597#discussion_r3922391711): "For example, if the StatefulSet is deleted with the `--cascade=orphan` flag, we would never ungate the pod, right?"
- mbobrovskyi on [#20211](https://github.com/kubernetes-sigs/kueue/pull/20211#discussion_r4765159455): "Otherwise a Workload can stay "evicting" forever with no signal to the user."
### MR-K4 Assume no event order and no fresh cache

Raised by: mimowo, sohankunkerkar.

- mimowo on [#10795](https://github.com/kubernetes-sigs/kueue/issues/10795#issuecomment-4329349491): "So, while RayService is created first, then RayCluster, there is no k8s level guarantee that Kueue will know about the events of creations in the same order."
- sohankunkerkar on [#8447](https://github.com/kubernetes-sigs/kueue/issues/8447#issuecomment-3725768003): "the job controller may observe an intermediate state where the new workload's admission has been committed but the old workload's Finished condition hasn't been observed yet (due to informer cache lag or API timing)."
### MR-K5 Persist the state you rely on

Raised by: sohankunkerkar.

- sohankunkerkar on [#13967](https://github.com/kubernetes-sigs/kueue/pull/13967#issuecomment-5230189849): "`handleDRA` clears conditions locally but doesn't persist them."
- sohankunkerkar on [#15888](https://github.com/kubernetes-sigs/kueue/pull/15888#discussion_r4066468402): "I agree that carrying the conditions implicitly through `wl` makes this easy to miss, especially since the patch below is also built from `wl` and includes `Requeued`."
### MR-K6 Keep the scheduling-equivalence hash in step with its inputs

Raised by: sohankunkerkar.

- sohankunkerkar on [#10973](https://github.com/kubernetes-sigs/kueue/pull/10973#discussion_r3281387468): "DRA changes what the workload actually needs for quota without touching the spec. So clearing the hash here is the way to force re-evaluation."
- sohankunkerkar on [#10005](https://github.com/kubernetes-sigs/kueue/issues/10005#issuecomment-4165465790): "we need to control when equivalence skipping applies at requeue time using an allowlist of safe reasons, rather than encoding more into the hash itself."
### MR-K7 Design against eviction and preemption storms

Raised by: tenzen-y.

- tenzen-y on [#17560](https://github.com/kubernetes-sigs/kueue/pull/17560#discussion_r4427922408): "I'm worried about your proposal due to the eviction storm. Cross-region and cross-cloud provider connections are not stable, as you know."
- tenzen-y on [#19260](https://github.com/kubernetes-sigs/kueue/pull/19260#discussion_r4655356227): "For sure, waitForPodsReady can evict such Pod, but its Pod fall in eviction loop (admitted -> evicted -> requeue -> admitted -> evicted -> ...)."
### MR-K8 Prevent a bad state where it starts

Raised by: mimowo.

- mimowo on [#5873](https://github.com/kubernetes-sigs/kueue/pull/5873#discussion_r2352245285): "Instead of admitting and evicting such an workload I prefer to prevent scheduling in the first place."
- mimowo on [#18223](https://github.com/kubernetes-sigs/kueue/pull/18223#issuecomment-6665395925): "instead of silencing the errors we should avoid producing them in the first place by some `MergeOptions`."
### MR-K9 MultiKueue: design for the manager and the worker

Raised by: sohankunkerkar.

- sohankunkerkar on [#17526](https://github.com/kubernetes-sigs/kueue/pull/17526#discussion_r4363261345): "Checking it on the Workload would break MultiKueue: the Workload is copied to every worker, and a worker with a stricter cap would reject the copy forever"
- sohankunkerkar on [#18171](https://github.com/kubernetes-sigs/kueue/issues/18171#issuecomment-6581991641): "With MultiKueue, the manager and workers need the same list, because the manager charges too."
### MR-K10 Agree with kube-scheduler and Kubernetes semantics

Raised by: mimowo, tenzen-y, sohankunkerkar.

- sohankunkerkar on [#17649](https://github.com/kubernetes-sigs/kueue/pull/17649#issuecomment-6379382430): "this was the one path that didn't skip incomplete pools like the allocator does."
- tenzen-y on [#14918](https://github.com/kubernetes-sigs/kueue/pull/14918#discussion_r3892323713): "But NoSchedule taint should not trigger eviction, which is the principle of Kubernetes scheduling."
- mimowo on [#8929](https://github.com/kubernetes-sigs/kueue/pull/8929#discussion_r2773906908): "I think if the Pod is pending but already bound to the node, just downloading the image, then we should already consider it as Running. This is more consistent with the k8s semantics."
### MR-K11 Keep Kueue to queueing and quota

Raised by: mimowo, tenzen-y, sohankunkerkar.

- tenzen-y on [#16188](https://github.com/kubernetes-sigs/kueue/pull/16188#discussion_r4106132203): "And, we really should not introduce such Failure Handling since it should be handled by Workload controller (KCM) and kubelet."
- mimowo on [#11064](https://github.com/kubernetes-sigs/kueue/pull/11064#discussion_r3217273676): "Given that the solution can be completely decoupled from the core Kueue (either if this is AdmissionCheck, or external controller managing AdmissionGatedBy annotation), I would like to consider introducing this as an experimental sub-project within Kueue …"
- sohankunkerkar on [#12385](https://github.com/kubernetes-sigs/kueue/issues/12385#issuecomment-4783180958): "IMO, the right model is Kueue consuming those objects to derive scheduling shape rather than creating its own."

## Where reviewers differ

Conflicts are resolved by the guidelines and linters first, then today's code, then the
newest comments. Each decision below is also in its rule in [rules/](rules/), and the rule
text wins.

### Code and tests

- **`DescribeTable`** (MR-H7). Unit tests are Go tables; integration and e2e tests use one
  `It` per scenario, with `DescribeTable` for webhook and CRD validation only
  (`writing_tests.md`).
- **Test helpers** (MR-H6). Fixture objects are declared in each case (DAMP), without
  file-local builders or closures. Shared, reusable assertions go to `test/util` with
  `GinkgoHelper()`.
- **Test cleanup** (MR-H8). mbobrovskyi asks for a `DeferCleanup` right after each create;
  sohankunkerkar lets `DeleteNamespace` in `AfterEach` remove namespaced objects. Both
  hold: namespaced objects go with the namespace, and every object outside it gets its
  own cleanup.
- **Error asserts** (MR-H5). Compare by identity, or by value for Kubernetes API errors,
  also where older tests in the file compare `err.Error()` strings.
- **Log levels** (MR-E1). Use the `logging_policy.md` table, also where older code logs
  routine lines at V(2).

### Docs, gates and process

- **Stage words in comments** (MR-D4). sohankunkerkar drops "Alpha" from internal code
  comments; mimowo asks gated API fields and annotations to name their gate. Both hold.
- **Gate check placement** (MR-G1). Check where main and sibling code already check, with
  an explicit `features.Enabled(...)`, so a search for the gate finds every path.
- **`ACTION REQUIRED`** (MR-I1). tenzen-y asked for it when watched scheduler logs moved
  to V(3) (#17227); mimowo wants a concrete admin step. Add it when admins must act
  (dashboards and log queries included), and name the step. A routine log level fix
  alone needs none.
- **Squashing** (MR-I4). Tide squash-merges, so split concerns into PRs (mbobrovskyi).
  Extra commits can help review (sohankunkerkar); squash when a maintainer asks (mimowo,
  when interim commits cause conflicts). `hack/cherry_pick_pull.sh` picks each PR as one
  squashed commit.
- **Backports** (MR-I5). New behaviour is no ban on a pick: say in the PR whether it should
  be cherry-picked. `RELEASE.md` allows minor Alpha improvements, and API or stage
  changes stay on main.
- **zh-CN** (MR-D6). Mirror mechanical fixes (mbobrovskyi); leave new prose to the zh-CN
  owners (mimowo).
- **Gates for fail-safe fixes** (MR-G1). New Alpha logic and disruptive fixes are gated,
  but some reviews skip a new gate when a fix only makes a disabled or invalid state fail
  safe and admitted usage is untouched. The test is whether objects already in the
  cluster change.
- **Beta and other default-on features** (MR-J3). Some reviews ask a Beta feature to
  support every default-on feature in its area; others accept a documented limitation.
  Support, reject or document each combination; don't leave one undecided.
- **Raising validation limits** (MR-G5). tenzen-y starts caps small and has asked for
  benchmarks before raising one; mimowo argued that performance should not block it.
  Bring scale evidence or document the performance caveat, and don't treat benchmarks as
  a hard prerequisite.
