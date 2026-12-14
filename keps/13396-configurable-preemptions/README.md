# KEP-13396: Configurable Preemptions

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [1. Defragmentation](#1-defragmentation)
  - [2. Hero workloads](#2-hero-workloads)
  - [3. Desired behavior of preemptions is business driven](#3-desired-behavior-of-preemptions-is-business-driven)
  - [Other related issues](#other-related-issues)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
    - [Referencing PreemptionConfig and Current Preemption Strategies Interaction](#referencing-preemptionconfig-and-current-preemption-strategies-interaction)
  - [User Stories](#user-stories)
    - [Story 1 - Defragmentation](#story-1---defragmentation)
    - [Story 2 - Hero job](#story-2---hero-job)
    - [Story 3 - Business driven preemption rules](#story-3---business-driven-preemption-rules)
      - [Support declarative priority class selection (since v0.21)](#support-declarative-priority-class-selection-since-v021)
    - [Story 4 - Fair Sharing preemption composed with custom rules (since v0.22)](#story-4---fair-sharing-preemption-composed-with-custom-rules-since-v022)
  - [Notes](#notes)
  - [Constraints](#constraints)
  - [Caveats](#caveats)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [Cascading preemptions due to misconfiguration](#cascading-preemptions-due-to-misconfiguration)
    - [Performance degradation](#performance-degradation)
    - [Security considerations](#security-considerations)
- [Design Details](#design-details)
  - [Proposed API PreemptionConfig](#proposed-api-preemptionconfig)
    - [Queue-Order Time Constraint (<code>timeConstraints.sinceQueueOrder</code>) (since v0.22)](#queue-order-time-constraint-timeconstraintssincequeueorder-since-v022)
    - [Default Candidate Ordering](#default-candidate-ordering)
    - [Isolated Preemption Passes (<code>spec.passes</code>) and Non-Borrowing Reclaim (since v0.22)](#isolated-preemption-passes-specpasses-and-non-borrowing-reclaim-since-v022)
    - [Hierarchical Subtree Reclaim (<code>quota: BorrowingFromPreemptorSubtree</code>) (since v0.22)](#hierarchical-subtree-reclaim-quota-borrowingfrompreemptorsubtree-since-v022)
    - [Known Differences from <code>spec.preemption</code>](#known-differences-from-specpreemption)
    - [Workload Requeuing When No Candidates Are Available](#workload-requeuing-when-no-candidates-are-available)
  - [Dynamically Adjusted Candidate Generation (DACG) (since v0.22)](#dynamically-adjusted-candidate-generation-dacg-since-v022)
  - [Integration](#integration)
    - [Interaction with Global Fair Sharing Configuration and Admission Webhooks (since v0.22)](#interaction-with-global-fair-sharing-configuration-and-admission-webhooks-since-v022)
    - [Translating <code>spec.preemption</code> to <code>PreemptionConfig</code> (since v0.22)](#translating-specpreemption-to-preemptionconfig-since-v022)
  - [Observability](#observability)
    - [Eviction Statistics](#eviction-statistics)
    - [Conditions](#conditions)
  - [Test Plan](#test-plan)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha](#alpha)
    - [Beta](#beta)
    - [Stable](#stable)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [Priority Class Selectors](#priority-class-selectors)
  - [Scope Exclusion (<code>excludeScope</code>)](#scope-exclusion-excludescope)
  - [Splitting <code>quota</code> and <code>fairSharing</code>](#splitting-quota-and-fairsharing)
  - [Global Fair Sharing Interaction](#global-fair-sharing-interaction)
  - [Where <code>spec.preemption</code> Is Translated](#where-specpreemption-is-translated)
- [Future Work Ideas](#future-work-ideas)
<!-- /toc -->

## Summary

<!--
This section is incredibly important for producing high-quality, user-focused
documentation such as release notes or a development roadmap. It should be
possible to collect this information before implementation begins, in order to
avoid requiring implementors to split their attention between writing release
notes and implementing the feature itself. KEP editors and SIG Docs
should help to ensure that the tone and content of the `Summary` section is
useful for a wide audience.

A good summary is probably at least a paragraph in length.

Both in this section and below, follow the guidelines of the [documentation
style guide]. In particular, wrap lines to a reasonable length, to make it
easier for reviewers to cite specific portions, and to minimize diff churn on
updates.

[documentation style guide]: https://github.com/kubernetes/community/blob/master/contributors/guide/style-guide.md
-->

This KEP introduces **Configurable Preemptions** in Kueue through the `PreemptionConfig` cluster-scoped CRD (with rate-limiting guardrails via `PreemptionLimit` moved to [KEP-16925](/keps/16925-preemption-limits/README.md)).
This enables declarative preemption policies for scenarios unsupported by existing heuristics, including topology defragmentation, mission-critical "hero" workloads, Fair Sharing policies composed with custom selectors, and business SLA constraints.
With `PreemptionConfig`, administrators can configure explicit triggers (quota or topology constraints) and candidate selectors (including priority relations, priority class selectors, queue scope inclusion and exclusion, workload and ClusterQueue label selectors, custom numeric labels, time-based duration constraints (including queue-order time), cohort borrowing checks (including hierarchical subtree reclaim), and Fair Sharing checks). Borrowing and Fair Sharing checks are re-evaluated as victims are picked, and the default ordering includes Fair Sharing Dominant Resource Share (DRS) ranking in tiers with a `fairSharing` selector (while custom ordering and minimal trigger duration remain in [Future Work](FUTURE_WORK.md)). Rules can be grouped into isolated preemption passes (`spec.passes`) that roll back when they do not succeed, and a pass can require the preemptor ClusterQueue to end up within its nominal quota (`preemptorBorrowing: Forbidden`) for non-borrowing reclaim. In Alpha, `PreemptionConfig` is referenced via an annotation on the `ClusterQueue` (`kueue.x-k8s.io/preemption-config-name`), keeping the defaulting of `spec.preemption` intact; configurable preemption candidates are appended after the classical/fair sharing preemption candidates (or run standalone when `spec.preemption` policies are set to `Never`). For Beta+, as `PreemptionConfig` achieves full feature parity with classical/fair sharing preemption, both strategies will become mutually exclusive via a formal API field, and the annotation will be retired.
An opt-in feature gate (`ConfigurablePreemptionsTranslateSpecPreemption`) additionally translates `spec.preemption` into an equivalent in-memory `PreemptionConfig`, so that all preemption runs on one engine and each ClusterQueue uses either `spec.preemption` or a `PreemptionConfig` (see [Translating `spec.preemption` to `PreemptionConfig`](#translating-specpreemption-to-preemptionconfig-since-v022)).

## Motivation

### 1. Defragmentation

Kueue does not support inter-ClusterQueue topology-based preemptions when workloads are within their ClusterQueue's nominal quota. Because of this, small workloads can sometimes block large topology domains.
In some clusters, this may be desired, as disruptions of critical workloads should be avoided as much as possible.

In other setups, better cluster utilization or the ability to schedule higher-priority jobs that are blocked due to cluster fragmentation is more important. Therefore, additional defragmentation mechanisms are needed to allow higher-priority workloads to move smaller workloads between topology domains. The expected behavior in this case can be seen in the following example:

Let us consider a cluster with 2 racks where each rack has 4 nodes.
For simplicity, we will equate resources with nodes, and assume there is only one resource flavor with a natural 2-level topology: rack, hostname.

And 3 ClusterQueues:

- Queue A with quota 1.
- Queue B with quota 1.
- Queue C with quota 4.

The total cluster capacity is 8 nodes, which is strictly larger than the sum of the queues' nominal quotas (6 nodes across all queues).

At **Timestamp 1**, two workloads are running:
Workload A from Queue A and Workload B from Queue B, each consuming 1 node (their respective queue's nominal quota).

```mermaid
block-beta
columns 3
block-beta
  columns 1
  t1["Timestamp 1"]
  block:rack1
    columns 2
    rack1A[" "]
    rack1B["Workload A"]
    rack1C[" "]
    rack1D[" "]
  end
  space
  block:rack2
    columns 2
    rack2A[" "]
    rack2B[" "]
    rack2C["Workload B"]
    rack2D[" "]
  end
  space
end

style t1 fill:none,stroke:none,font-weight:bold
style rack1B fill:#969,stroke:#333,stroke-width:4px
style rack2C fill:#369,stroke:#333,stroke-width:4px

```

Next, Workload C arrives requiring 4 nodes in a single rack. Although sufficient quota is available, neither rack can accommodate it because Workload A and Workload B occupy one node in each rack, fragmenting both topology domains.

To schedule Workload C, one of the running workloads must be preempted and relocated to the other rack. However, Kueue currently does not support this because all running workloads are within their ClusterQueues' nominal quotas.

```mermaid
block-beta
columns 3
block-beta
  columns 1
  t1["Timestamp 1"]
  block:rack1
    columns 2
    rack1A[" "]
    rack1B["Workload A"]
    rack1C[" "]
    rack1D[" "]
  end
  space
  block:rack2
    columns 2
    rack2A[" "]
    rack2B[" "]
    rack2C["Workload B"]
    rack2D[" "]
  end
  space
end

arrow1<["Workload B preemption"]>(right)

block-beta
  columns 1
  t2["Timestamp 2"]
  block:rack1after
    columns 2
    rack1afterA["Workload B"]
    rack1afterB["Workload A"]
    rack1afterC[" "]
    rack1afterD[" "]
  end
  space
  block:rack2after
    columns 2
    rack2afterA["Workload C"]
    rack2afterB["Workload C"]
    rack2afterC["Workload C"]
    rack2afterD["Workload C"]
  end
  space
end

style t1 fill:none,stroke:none,font-weight:bold
style t2 fill:none,stroke:none,font-weight:bold
style rack1B fill:#969,stroke:#333,stroke-width:4px
style rack2C fill:#369,stroke:#333,stroke-width:4px
style rack1afterA fill:#369,stroke:#333,stroke-width:4px
style rack1afterB fill:#969,stroke:#333,stroke-width:4px
style rack2afterA fill:#f84,stroke:#333,stroke-width:4px
style rack2afterB fill:#f84,stroke:#333,stroke-width:4px
style rack2afterC fill:#f84,stroke:#333,stroke-width:4px
style rack2afterD fill:#f84,stroke:#333,stroke-width:4px
```

### 2. Hero workloads

Related [issue](https://github.com/kubernetes-sigs/kueue/issues/8826).

Hero workloads are often high-priority and require the majority of the cluster quota.
Currently, Kueue does not natively support their needs as it has no notion of elevated preemption privileges to overrule standard quota and topology limitations when needed. In particular, Kueue does not allow for preemption of jobs that are within ClusterQueues' guaranteed quotas from other ClusterQueues.
Current workarounds like "temporary" overrides of
quotas assigned to all ClusterQueues are bad from the user experience perspective as they require manual handling.
Moreover, they lead to wasted resources if a hero workload fails for
some reason and quotas are not brought back to their previous state.

### 3. Desired behavior of preemptions is business driven

Many companies have specific requirements for when a workload should or should not be preempted,
depending on their business needs.
For example, [issue #9596](https://github.com/kubernetes-sigs/kueue/issues/9596) asks for adding a parameter for minimal execution time before preemption.

Yet another example comes from the ETL world. Some businesses have SLAs for the freshness of the provided information. Therefore,
failure to run a workload in time (as dictated by the SLA) can lead to significant financial penalties. On the other hand, those workloads might not be super high-priority — they should not preempt other workloads, and the fact that they will run in the next "X hours" is enough to satisfy the SLA.

Other businesses might need workloads that are not preemptible at all.

### Other related issues

- maxPriorityThreshold for withinClusterQueue preemptions [#12001](https://github.com/kubernetes-sigs/kueue/issues/12001)
- maxPriorityThreshold for reclaimWithinCohort [#12046](https://github.com/kubernetes-sigs/kueue/issues/12046)
- using Boosted priorities only for within ClusterQueue preemptions [#13414](https://github.com/kubernetes-sigs/kueue/issues/13414)

<!--
This section is for explicitly listing the motivation, goals, and non-goals of
this KEP.  Describe why the change is important and the benefits to users. The
motivation section can optionally provide links to [experience reports] to
demonstrate the interest in a KEP within the wider Kubernetes community.

[experience reports]: https://github.com/golang/go/wiki/ExperienceReports
-->

### Goals

1. Preemptions triggered by lack of sufficient topology domains to run the workload.
2. Inter-ClusterQueue preemptions.
3. Configurability of preemptions to satisfy various business requirements.
4. Definition of the most common fields that can be used to build preemption configs.
5. Definition of "golden" configs for common preemption scenarios.

### Non-Goals

1. Full defragmentation of the cluster.
2. One advanced preemption config to fulfill all preemption needs.
3. Support for preemptions using arbitrary Workload fields — this KEP aims to
   create a good baseline for configurations that can be extended in the future; it does not aim to be comprehensive for every possible scenario.
4. Complete replacement of current preemption strategies.
5. Preemptions based on fine-grained per-node DRA (Dynamic Resource Allocation) device feasibility.
   While aggregate device quotas defined via ResourceClaimTemplates are handled under `InsufficientQuota`,
   preemption driven by individual device allocation requires device identity tracking, which is deferred
   to future work.

## Proposal

Introduce a new CRD **PreemptionConfig** that will be used to define:

- triggers for when preemption should occur (e.g. insufficient topology to schedule the workload),
- rules defining which workloads should be considered for preemption.

In Alpha, to allow seamless integration with existing logic, configurable preemption candidates are appended after the classical/fair sharing preemption candidates (see [Integration](#integration)); setting `spec.preemption` policies to `Never` runs `PreemptionConfig` on its own. Configurable candidates use the default ordering (including Fair Sharing DRS ranking in tiers with a `fairSharing` selector), and borrowing and Fair Sharing checks are re-evaluated after each simulated eviction. Rules can optionally be grouped into isolated passes (`spec.passes`), which also allows non-borrowing reclaim (`preemptorBorrowing: Forbidden`). Custom candidate ordering and other extensions are deferred to [Future Work](FUTURE_WORK.md).

The **PreemptionConfig** object is a cluster-wide resource that can be referenced by multiple ClusterQueues.

#### Referencing PreemptionConfig and Current Preemption Strategies Interaction

In Kueue, `ClusterQueue.spec.preemption` has declarative kubebuilder defaulting (`+kubebuilder:default={}`). Setting `preemption` to `null` or removing its declarative defaulting cannot be done without a breaking change for existing clients, manifests, and stored objects.

Furthermore, introducing a formal field on `ClusterQueueSpec` (e.g. `preemptionConfigName`) in Alpha that allows merging with `spec.preemption`, and subsequently changing the field in Beta to be mutually exclusive, would constitute an incompatible breaking semantic change for that field.

Therefore, the integration is designed with a two-phase evolution:

1. **Alpha: Reference via Annotation & Appended Configurable Candidates**
   - **No new field in `ClusterQueueSpec`**: To avoid introducing field-level semantics that would break when transitioning to mutual exclusivity in Beta, `PreemptionConfig` is referenced in Alpha using a dedicated ClusterQueue annotation:
     ```yaml
     metadata:
       annotations:
         kueue.x-k8s.io/preemption-config-name: "<preemption-config-name>"
     ```
     This annotation will be retired when moving to Beta.
   - **Preserve `spec.preemption` defaulting**: `ClusterQueue.spec.preemption` remains fully intact, retaining its standard kubebuilder defaulting (`+kubebuilder:default={}`) and allowing any value as currently.
   - **Append configurable candidates**: If the annotation is set, candidates selected by `PreemptionConfig` rules (such as topology defragmentation or custom label constraints) are appended after the candidates selected by classical/fair sharing preemption rules (configured via `spec.preemption`, such as borrowing reclaim and within-ClusterQueue preemption).
   - **Maximum flexibility and backwards compatibility**: This approach allows existing preemption behavior to function uninterrupted while layering new capabilities (like defragmentation). Furthermore, users can fully stop candidates from either mechanism if desired:
     - To stop classical/fair sharing preemption candidates, set `spec.preemption` policies to `Never` (for example, `reclaimWithinCohort: Never` and `withinClusterQueue: Never`).
     - To stop configurable preemption candidates, omit the annotation or specify rules with empty candidate selectors.
   - A workload already selected by classical/fair sharing preemption is never selected again by `PreemptionConfig` rules. See [Integration](#integration) for details.

2. **Beta+: Mutual Exclusivity & Feature Parity via Formal API Field**
   - In Beta+, `PreemptionConfig` and classical/fair sharing preemption will become **mutually exclusive**, with `PreemptionConfig` providing full **feature parity** with classical/fair sharing preemption (including borrowing reclaim, within-ClusterQueue preemption, and fair sharing).
   - Because `PreemptionConfig` will have full feature parity, running or merging both strategies will no longer be necessary.
   - A formal field will be introduced on `ClusterQueueSpec` (or within a unified preemption configuration section) with validation enforcing that only one strategy is active.
   - The annotation will be deprecated and removed.
   - The `ConfigurablePreemptionsTranslateSpecPreemption` feature gate makes the mutually exclusive behavior available in Alpha, with the annotation as the reference (see [Translating `spec.preemption` to `PreemptionConfig`](#translating-specpreemption-to-preemptionconfig-since-v022)).

An example of attaching a `PreemptionConfig` to a `ClusterQueue` in Alpha:

```yaml
apiVersion: kueue.x-k8s.io/v1beta1
kind: ClusterQueue
metadata:
  name: "cluster-queue-a"
  annotations:
    kueue.x-k8s.io/preemption-config-name: "defrag-and-hero-preemption-config"
spec:
  # spec.preemption continues to be defaulted or explicitly configured as today.
  # If desired, classical/fair sharing preemption can be disabled by setting policies to Never.
  preemption:
    reclaimWithinCohort: Any
    withinClusterQueue: LowerPriority
  # ... other ClusterQueue fields ...
```

Success criteria:

1. Cluster administrators are able to configure preemptions in the cluster in a way that satisfies their organization's needs.
2. Workloads are preempted only if allowed by the appropriate preemption config and/or classical `preemption` field (in Alpha, configurable preemption candidates are appended after the classical/fair sharing preemption candidates).
3. Most popular setups are possible, tested, and covered by documentation:
   - Defragmentation
   - Hero jobs

### User Stories

Each of the user stories mentioned in the motivation section can be fulfilled by an appropriate config. Configs for each of them can be found below in the appropriate subsections.

#### Story 1 - Defragmentation

A user can define a config with a `QuotaFeasibleAndInsufficientTopology` trigger that will allow preemption of workloads blocking specific topologies when scheduling a workload from the associated ClusterQueue requires it. To avoid "flappy" preemption issues, the rules should be limited in a way that guarantees asymmetry: if A can preempt B, B shouldn't be able to preempt A. This can be done in various ways, for example:

- Only allow preemption of workloads with strictly lower priority.
- Only allow preemption of workloads that require smaller topologies (e.g. using a custom numeric label).
- Only allow preemption of workloads that should be preemptible according to FairSharing rules.

An example config based on priority and number of TPUs can look like this:

```yaml
spec:
  rules:
    - name: defrag-smaller-tpu-workloads
      activationPolicy:
        trigger: "QuotaFeasibleAndInsufficientTopology"
      candidateSelectors:
        - priority:
            mode: "Boosted"
            comparison: "LessThanOrEqual"
          scope: "AnyClusterQueue"
          numericLabels:
            - key: "example.com/tpus-count"
              comparison: "LessThan"
              fallbackValue: 0
```

As it has an `AnyClusterQueue` relation, it can preempt workloads even if they are not related in any way to the preemptor ClusterQueue.
In combination with a custom numeric label selector using strict `LessThan`, this guarantees asymmetry: a larger-topology workload can preempt smaller workloads blocking the required topology domain, but smaller or equal-sized workloads cannot preempt the larger workload in return, preventing mutual preemption loops.
Effectively, when the smaller workloads are re-admitted, they can be placed in smaller fragmented domains (where the larger workload cannot fit), thereby defragmenting the cluster.

> [!NOTE]
> With the `TASHandleOverlappingFlavors` feature gate, TAS flavors with a hostname lowest level account for the usage of each other on the nodes they share.
> Then, candidates also include the workloads holding capacity on nodes of those flavors, whichever flavor and resource they use,
> as preempting them frees capacity in the topology of the preemptor. This applies to every trigger, as triggers only define when the rules apply.

#### Story 2 - Hero job

This example shows how a hero job's preemption config can be set up. It proposes an exemplary separate preemption config for the hero job's ClusterQueue, but in practical deployments it should be tailored to the user's needs.

Assumptions:

- The hero job has a higher priority than regular workloads in the cluster,
- The hero job should have elevated privileges to preempt other workloads,
- The hero job is a mission-critical job and should be scheduled as soon as possible,
- The hero job should not be preemptible by any other workload.

This can be achieved by a separate preemption config for the hero job. The config should be referenced by the hero job's ClusterQueue. The config will have a single rule with the `Always` trigger, allowing it to unconditionally contribute any lower-priority workloads across any ClusterQueue as preemption candidates:

```yaml
spec:
  rules:
    - name: hero-preemption
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - priority:
            mode: "Boosted"
            comparison: "LessThan"
          scope: "AnyClusterQueue"
```

And then to make sure that the hero job is never preempted, one may:

1. Make the hero job's priority higher than any other workload's priority and do not allow preemption of workloads with higher or equal priority.
2. Define in candidate selectors subfield `ClusterQueueSelector` of other preemption configs that they cannot preempt from the hero job's CQ.
3. In the future, use a `PreemptionLimit` with a limit of 0 for preemptions of workloads in the hero job's CQ, ensuring that hero jobs will not be preempted (see [Preemption Limits](/keps/16925-preemption-limits/README.md)).

Thanks to the elevated preemption privileges, the hero job will be able to preempt any workload and borrow quota from other CQs in the cohort tree (this job will still be affected by lending limits — so they have to be set appropriately to allow for gathering quota). It will also effectively lock this quota, as no other workload will be able to preempt it.

#### Story 3 - Business driven preemption rules

Requested functionalities from the community can be satisfied with the following configurations:

1. **Resource requests/limits based preemption (filtering by resource size):**
   Protect large, long-running batch workloads from preemption by ensuring only "small" workloads (e.g. workloads requesting at most 8 GPUs or 32 CPU cores) are eligible as preemption candidates using custom numeric labels with `maxValue`:

   ```yaml
   spec:
     rules:
       - name: preempt-small-resource-workloads
         activationPolicy:
           trigger: "InsufficientQuota"
         candidateSelectors:
           - scope: "WithinClusterQueue"
             priority:
               mode: "Boosted"
               comparison: "LessThan"
             numericLabels:
               - key: "example.com/requested-gpus"
                 maxValue: 8
   ```

2. **Priority threshold for within-ClusterQueue preemptions ([Issue #12001](https://github.com/kubernetes-sigs/kueue/issues/12001)):**
   Restrict preemption within the same ClusterQueue to lower-priority candidates matching specific priority classes using `priorityClassSelector` alongside `priority` (available since v0.21; see [Support declarative priority class selection](#support-declarative-priority-class-selection-since-v021)):

   ```yaml
   spec:
     rules:
       - name: preempt-same-cq-low-priority
         activationPolicy:
           trigger: "InsufficientQuota"
         candidateSelectors:
           - scope: "WithinClusterQueue"
             priority:
               mode: "Base"
               comparison: "LessThan"
             priorityClassSelector:
               sourceRef:
                 group: kueue.x-k8s.io
                 kind: WorkloadPriorityClass
               nameExpressions:
                 - operator: In
                   values:
                     - "batch-low"
                     - "dev-preemptible"
   ```

3. **Priority threshold for reclaim within Cohort ([Issue #12046](https://github.com/kubernetes-sigs/kueue/issues/12046)):**
   Reclaim borrowed capacity within the cohort only from candidates in other ClusterQueues matching specific priority classes using `excludeScope`, `quota`, and `priorityClassSelector`:

   ```yaml
   spec:
     rules:
       - name: reclaim-cohort-quota-from-low-priority
         activationPolicy:
           trigger: "InsufficientQuota"
         candidateSelectors:
           - scope: "WithinParentCohort"
             excludeScope: "WithinClusterQueue"
             quota: "Borrowing"
             priorityClassSelector:
               sourceRef:
                 group: kueue.x-k8s.io
                 kind: WorkloadPriorityClass
               nameExpressions:
                 - operator: In
                   values:
                     - "batch-low"
   ```

4. **Minimal execution duration before preemption ([Issue #9596](https://github.com/kubernetes-sigs/kueue/issues/9596) and [Issue #9876](https://github.com/kubernetes-sigs/kueue/issues/9876)):**
   Avoid preempting workloads that just started by requiring candidates to have run for a minimum duration (e.g. at least 15 minutes). Available since v0.21:

   ```yaml
   spec:
     rules:
       - name: preempt-only-after-min-exec-time
         activationPolicy:
           trigger: "InsufficientQuota"
         candidateSelectors:
           - scope: "WithinClusterQueue"
             priority:
               mode: "Boosted"
               comparison: "LessThan"
             timeConstraints:
               execution:
                 minSeconds: 900
   ```

5. **SLA protection based on workload creation time:**

    * Model SLA requirements by only preempting recently created workloads (e.g., created at most 1 hour ago) to avoid preemption of older workloads nearing SLA completion deadlines. Available since v0.21:
      ```yaml
      spec:
        rules:
          - name: preempt-recent-workloads-only
            activationPolicy:
              trigger: "InsufficientQuota"
            candidateSelectors:
              - scope: "WithinClusterQueue"
                priority:
                  mode: "Boosted"
                  comparison: "LessThan"
                timeConstraints:
                  sinceCreation:
                    maxSeconds: 3600
      ```
    * Avoid preempting workloads older than the preemptor to give them a better chance of finishing within their defined SLA. Available since v0.21:
      ```yaml
      spec:
        rules:
          - name: preempt-workloads-created-after-preemptor
            activationPolicy:
              trigger: "InsufficientQuota"
            candidateSelectors:
              - scope: "WithinClusterQueue"
                priority:
                  mode: "Boosted"
                  comparison: "LessThan"
                timeConstraints:
                  sinceCreation:
                    comparison: "LessThan"
      ```

6. **Use boosted priority comparison only within the same ClusterQueue** ([Issue #13414](https://github.com/kubernetes-sigs/kueue/issues/13414))
   Use a configuration with two rules: candidates within the same ClusterQueue (`WithinClusterQueue`) compare priorities using `Boosted` mode, while cross-queue candidates (`WithinParentCohort` with `excludeScope: "WithinClusterQueue"`) compare priorities using `Base` mode.

   ```yaml
   spec:
     rules:
       - name: preempt-within-cq-boosted-priority
         activationPolicy:
           trigger: "Always"
         candidateSelectors:
           - scope: "WithinClusterQueue"
             priority:
               mode: "Boosted"
               comparison: "LessThan"
       - name: preempt-within-parent-cohort-base-priority
         activationPolicy:
           trigger: "Always"
         candidateSelectors:
           - scope: "WithinParentCohort"
             excludeScope: "WithinClusterQueue"
             priority:
               mode: "Base"
               comparison: "LessThan"
   ```

##### Support declarative priority class selection (since v0.21)

In Kueue v0.20, filtering preemption candidates or preemptors by priority class required using `labelSelector` (or `preemptorSelector`) matching the `kueue.x-k8s.io/priority-class` label, which had several requirements and limitations:
- The `kueue.x-k8s.io/priority-class` label had to be added to the list of copied labels (`labelKeysToCopy`) in the Kueue configuration.
- Only `WorkloadPriorityClass` was supported under `kueue.x-k8s.io/priority-class`. Kueue does not populate this label for Pod `PriorityClass`; to filter by Pod `PriorityClass`, a custom label had to be used and included in `labelKeysToCopy` (Kueue will not support Pod `PriorityClass` in the `kueue.x-k8s.io/priority-class` label).

Starting in v0.21, `priorityClassSelector` and `preemptorPriorityClassSelector` provide declarative priority class selection matched directly against `Workload.spec.priorityClassRef` (supporting both `WorkloadPriorityClass` and Pod `PriorityClass` via `sourceRef` and `nameExpressions`) without requiring label propagation in the Kueue configuration. `labelSelector` remains supported as it enables many other use cases, e.g., filtering workloads by custom user labels.

#### Story 4 - Fair Sharing preemption composed with custom rules (since v0.22)

When global Fair Sharing is enabled, admins can express Fair Sharing preemption in `PreemptionConfig` (with `ClusterQueue.spec.preemption` policies set to `Never`) and combine it with custom rules like labels, priority classes, or topology defragmentation.

This example combines lower-priority preemption within the same ClusterQueue, both standard Fair Sharing strategies (`LessThanOrEqualToFinalShare` in `Always`, falling back to `LessThanInitialShare` in `InsufficientQuota`), and a topology defragmentation rule:

```yaml
spec:
  rules:
    - name: within-cq-and-fair-sharing
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - scope: "WithinClusterQueue"
          priority:
            mode: "Boosted"
            comparison: "LessThan"
        - scope: "WithinCohortTree"
          excludeScope: "WithinClusterQueue"
          quota: "Borrowing"
          fairSharing:
            strategy: "LessThanOrEqualToFinalShare"
    - name: fair-sharing-fallback
      activationPolicy:
        trigger: "InsufficientQuota"
      candidateSelectors:
        - scope: "WithinCohortTree"
          excludeScope: "WithinClusterQueue"
          quota: "Borrowing"
          fairSharing:
            strategy: "LessThanInitialShare"
    - name: defrag-smaller-tpu-workloads
      activationPolicy:
        trigger: "QuotaFeasibleAndInsufficientTopology"
      candidateSelectors:
        - scope: "AnyClusterQueue"
          priority:
            mode: "Boosted"
            comparison: "LessThanOrEqual"
          numericLabels:
            - key: "example.com/tpus-count"
              comparison: "LessThan"
              fallbackValue: 0
```

Because `fairSharing` combines with any other selector field (such as `labelSelector`, `priorityClassSelector`, or `clusterQueueSelector`), admins can narrow Fair Sharing candidates—for example, to workloads with a specific label or priority class, or to workloads from specific ClusterQueues.
With Topology-Aware Scheduling, `spec.preemption` Fair Sharing also tries `LessThanInitialShare` when quota fits but topology does not.
The `InsufficientQuota` rule above is skipped in that case, so to match that behavior, a workaround is to repeat its selector in a `QuotaFeasibleAndInsufficientTopology` rule.
Non-borrowing reclaim is expressed with an isolated pass that sets `preemptorBorrowing: Forbidden`; see [Isolated Preemption Passes](#isolated-preemption-passes-specpasses-and-non-borrowing-reclaim-since-v022) for an example.

### Notes

There are many possible extensions of the proposed selectors in the rules. For now, we propose to support only those that seem most common and natural, but the design allows for extensibility.

This KEP also introduces an alternative approach to hero job handling compared to that of the [Dynamic Quota Orchestration KEP](../12382-dynamic-quota-orchestration/README.md). As both are aimed at alpha in the same release, we will collect user feedback and decide which approach should be assumed the recommended one in the future.

### Constraints

- **Backward Compatibility & Combined Strategies (Alpha):** `ClusterQueue.spec.preemption` remains fully backward-compatible, retaining its declarative kubebuilder defaulting (`+kubebuilder:default={}`). No new field is added to `ClusterQueueSpec` in Alpha; instead, `PreemptionConfig` is referenced via the `kueue.x-k8s.io/preemption-config-name` annotation. Configurable preemption candidates are appended after the classical/fair sharing preemption candidates. For Beta+, the two strategies will become mutually exclusive via a formal API field once `PreemptionConfig` provides full feature parity with classical/fair sharing preemption.
- **Deterministic Scheduling:** Candidate selection, victim evaluation, and tie-breaking must remain strictly deterministic across scheduling cycles (guaranteed by multi-key comparison chains and Workload UID tie-breaking).
- **Non-mutating Evaluation:** Preemption evaluation operates strictly on cluster snapshot state and simulated usage without mutating workload specs or priorities during preemption simulation.
- **Resource Scope:** `PreemptionConfig` is a cluster-scoped CRD subject to standard Kubernetes RBAC and controller-runtime caching mechanisms.

### Caveats

Given the extensive nature of **PreemptionConfigs** defined below, the API introduces several complexities where users might inadvertently misconfigure their setup. To maximize user success, the following mitigations will be implemented:

- Deliver concrete examples demonstrating successful configurations.
- Offer detailed scenarios illustrating invalid configurations or potential flapping issues.
- Communicate explicitly that custom rule creation carries inherent risks and is intended for power users — the OSS Kueue community might not be able to support troubleshooting every custom scenario.

### Risks and Mitigations

#### Cascading preemptions due to misconfiguration

One inherent risk is users deploying ill-defined preemption configs that could lead to cluster instability (e.g. cascading preemptions). The design includes the following mitigations:

1. **Restrictive default preemption config** — By default, an empty config does not lead to any preemptions as candidate selection rules will be empty.
2. **Documentation** — Comprehensive documentation will be provided to help users understand the risks and benefits of each configuration option, including examples of common preemption scenarios and how to configure them.
3. **Rate-limiting guardrails** — Cluster administrators can define preemption limits to roll out new configs or rules gradually. See [Preemption Limits](/keps/16925-preemption-limits/README.md).

#### Performance degradation

Another risk is preemption performance degradation due to the generic nature of new rules and a potentially large number of selectors. This risk will be mitigated by the implementation of a performance-focused test suite for preemptions.

The test suite will be used to benchmark the new implementation against the existing one to ensure that there is no significant performance degradation for already defined "high-level" policies.
The test suite will also be used to identify performance optimization opportunities for the newly introduced code.

The documentation will also clearly indicate that the creation of a large number of complex preemption rules may have performance implications for overall scheduling, and that it is recommended to benchmark your configs before rolling out to production.

#### Security considerations

As preemption configs will be modifiable only by cluster administrators, there are no additional security risks. Administrators modifying them should be aware of the risks and consequences of misconfiguration in Kueue, which can effectively lead to no workloads being scheduled.

## Design Details

### Proposed API PreemptionConfig

```go
const (
  // PreemptionConfigNameAnnotation is the annotation key used on ClusterQueue to reference
  // a PreemptionConfig during Alpha.
  // This annotation will be removed in Beta.
  PreemptionConfigNameAnnotation = "kueue.x-k8s.io/preemption-config-name"
)

// PreemptionConfigReference is the name of the PreemptionConfig.
// In Alpha, it is specified via the PreemptionConfigNameAnnotation on ClusterQueue.
// In Beta+, it will be introduced as a formal field on ClusterQueueSpec.
//
// Validation of a PreemptionConfig name is equivalent to that of object names:
// subdomain in DNS (RFC 1123).
// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
type PreemptionConfigReference string

type PreemptionConfig struct {
  metav1.TypeMeta `json:",inline"`
  metav1.ObjectMeta `json:"metadata,omitempty"`
  Spec PreemptionConfigSpec `json:"spec,omitempty"`
}

type PreemptionConfigSpec struct {
  // Rules to select preemption candidates.
  //
  // +optional
  // +listType=map
  // +listMapKey=name
  // +kubebuilder:validation:MaxItems=64
  Rules []PreemptionConfigPreemptionRule `json:"rules,omitempty"`

  // passes is an optional ordered list of isolated preemption attempts.
  // The first pass after which the workload fits and the pass-level constraints hold wins;
  // on failure, all simulated evictions roll back before the next pass starts.
  // When omitted, a single default pass runs all Rules with preemptorBorrowing: Allowed.
  // The order of passes matters, so the list is atomic: an update replaces it as a whole.
  // Pass names must be unique.
  //
  // +optional
  // +listType=atomic
  // +kubebuilder:validation:MaxItems=8
  // +kubebuilder:validation:XValidation:rule="self.all(p, self.exists_one(q, q.name == p.name))",message="pass names must be unique"
  Passes []PreemptionConfigPass `json:"passes,omitempty"`
}

type PreemptionConfigPass struct {
  // name identifies this pass. It must be unique within spec.passes.
  //
  // +required
  // +kubebuilder:validation:MinLength=1
  // +kubebuilder:validation:MaxLength=63
  // +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
  Name string `json:"name,omitempty"`

  // ruleNames lists the rules this pass runs, by their spec.rules[].name.
  // Rules are defined once in spec.rules and can be referenced by several passes.
  // A name can appear only once within a pass, and the PreemptionConfig validating webhook
  // rejects names that are not defined in spec.rules.
  //
  // +required
  // +listType=set
  // +kubebuilder:validation:MinItems=1
  // +kubebuilder:validation:MaxItems=64
  RuleNames []string `json:"ruleNames,omitempty"`

  // preemptorBorrowing specifies whether the preemptor ClusterQueue is allowed to borrow
  // in the final post-preemption state.
  // - Allowed (default): pass succeeds once cohort quota fits, even if the preemptor CQ borrows.
  // - Forbidden: pass succeeds only if the preemptor CQ's final usage (with the incoming workload)
  //   fits within its nominal quota on all requested resources.
  //
  // +optional
  // +kubebuilder:default=Allowed
  PreemptorBorrowing *PreemptorBorrowingPolicy `json:"preemptorBorrowing,omitempty"`
}

// PreemptorBorrowingPolicy specifies whether the preemptor ClusterQueue can borrow
// in the final post-preemption state of a pass.
//
// +enum
// +kubebuilder:validation:Enum=Allowed;Forbidden
type PreemptorBorrowingPolicy string

const (
  PreemptorBorrowingAllowed   PreemptorBorrowingPolicy = "Allowed"
  PreemptorBorrowingForbidden PreemptorBorrowingPolicy = "Forbidden"
)

// PreemptionConfigActivationTrigger specifies when preemption rule should be treated as active.
// +kubebuilder:validation:Enum=Always;InsufficientQuota;QuotaFeasibleAndInsufficientTopology
type PreemptionConfigActivationTrigger string

const (
  // Always contributes matching candidates unconditionally.
  Always PreemptionConfigActivationTrigger = "Always"

  // InsufficientQuota contributes matching candidates only if preempting baseline candidates
  // does not yield sufficient quota to admit the preemptor workload.
  InsufficientQuota PreemptionConfigActivationTrigger = "InsufficientQuota"

  // QuotaFeasibleAndInsufficientTopology contributes matching candidates only if quota
  // is feasible for the entire preemptor under at least one eligible flavor assignment
  // (after preempting baseline candidates and any candidates from InsufficientQuota rules),
  // but the workload cannot be admitted because no eligible flavor assignment satisfies
  // its topology requirements.
  QuotaFeasibleAndInsufficientTopology PreemptionConfigActivationTrigger = "QuotaFeasibleAndInsufficientTopology"
)

// PreemptionConfigPreemptionRule defines a single rule under which preemptions can be triggered
// and the candidate workloads eligible for preemption.
type PreemptionConfigPreemptionRule struct {
  // Name is the identifier of the preemption rule.
  //
  // +kubebuilder:validation:Required
  // +kubebuilder:validation:MinLength=1
  // +kubebuilder:validation:MaxLength=63
  // +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
  Name string `json:"name"`

  // PreemptorSelector is a label selector indicating which workloads can trigger preemptions
  // using this rule. Accepts all workloads if not set.
  //
  // +optional
  PreemptorSelector *metav1.LabelSelector `json:"preemptorSelector,omitempty"`

  // preemptorPriorityClassSelector filters which preempting workloads can activate this rule
  // based on their priority class (matched against spec.priorityClassRef).
  // When set alongside preemptorSelector, a preempting workload must satisfy both selectors (logical AND).
  // If omitted or empty, workloads of any priority class can trigger this rule.
  //
  // +optional
  PreemptorPriorityClassSelector *PreemptionConfigPriorityClassSelector `json:"preemptorPriorityClassSelector,omitempty"`


  // activationPolicy determines when this rule contributes matching
  // candidates to preemption evaluation.
  //
  // +kubebuilder:validation:Required
  ActivationPolicy PreemptionConfigActivationPolicy `json:"activationPolicy"`


  // candidateSelectors specifies the selection rules for workloads that are candidates for preemption.
  // Candidates resulting from multiple selectors are summed into one set.
  // No selectors result in an empty candidate set, thereby disallowing any preemptions with this rule.
  //
  // +optional
  CandidateSelectors []PreemptionConfigPreemptionCandidateSelector `json:"candidateSelectors,omitempty"`
}


// PreemptionConfigActivationPolicy defines when a preemption rule contributes candidates.
type PreemptionConfigActivationPolicy struct {
  // trigger specifies the prerequisite for contributing candidates.
  //
  // Possible values are:
  // - Always: contributes matching candidates unconditionally.
  // - InsufficientQuota: contributes matching candidates only if preempting baseline candidates
  //   does not yield sufficient quota to admit the preemptor workload.
  // - QuotaFeasibleAndInsufficientTopology: contributes matching candidates only if quota
  //   is feasible for the entire preemptor under at least one eligible flavor assignment
  //   (after preempting baseline candidates and any candidates from InsufficientQuota rules),
  //   but the workload cannot be admitted because no eligible flavor assignment satisfies
  //   its topology requirements.
  //
  // Baseline candidates are the deduplicated union of:
  // - candidates selected by the preemptor's ClusterQueue.spec.preemption policy;
  // - candidates selected by applicable rules in the referenced PreemptionConfig
  //   whose activationPolicy.trigger is Always.
  //
  // +kubebuilder:validation:Required
  Trigger PreemptionConfigActivationTrigger `json:"trigger"`
}

```
Rules extend the pool of preemption candidates incrementally in tiers based on their trigger value, evaluated in the following order:

1. **Baseline**: classical/fair sharing preemption candidates, with candidates from rules with the `Always` trigger appended after them.
2. **`InsufficientQuota`**: rules evaluated only if baseline candidates cannot free sufficient quota to admit the preemptor.
3. **`QuotaFeasibleAndInsufficientTopology`**: rules evaluated only if quota is feasible after the previous tiers, but the workload cannot be placed due to unsatisfied topology requirements.

After evaluating each tier, the scheduler simulates whether the preemptor workload can be scheduled with the accumulated candidate pool. If scheduling succeeds, evaluation stops and preemption proceeds using the minimal candidate set. Otherwise, the pool is expanded with candidates from the next trigger tier.

For an attempt that rolls back instead of accumulating victims across tiers, group rules into [isolated passes](#isolated-preemption-passes-specpasses-and-non-borrowing-reclaim-since-v022).

> [!NOTE]
> **Relationship with Dynamic Resource Allocation (DRA)**:
> Workloads requesting devices via `ResourceClaimTemplate` objects mapped to Kueue resource flavors and quotas are evaluated under `InsufficientQuota`. Preempting candidates holding such quota frees device capacity deterministically.
>
> In contrast, per-node DRA device feasibility (evaluating whether a single node has devices matching claim constraints) is explicitly **not** folded into `QuotaFeasibleAndInsufficientTopology`. `QuotaFeasibleAndInsufficientTopology` is strictly reserved for Topology-Aware Scheduling (TAS) domains (blocks, racks, nodes) where Kueue directly manages placement. Swiping DRA device feasibility into `QuotaFeasibleAndInsufficientTopology` would cause non-deterministic preemptions because Kueue does not track which specific device instances are allocated to running workloads. Dedicated per-node DRA preemption is deferred to future work.

```go

// PreemptionConfigPreemptionQueueScope specifies the relational boundary between
// the preempting workload's queue and candidate workloads' queues.
// Possible values are:
// - "WithinLocalQueue": restricts preemption candidates to workloads submitted to the exact same LocalQueue (matching name and namespace).
// - "WithinClusterQueue": restricts preemption candidates to workloads submitted to the same ClusterQueue as the preemptor.
// - "WithinParentCohort": restricts preemption candidates to workloads in ClusterQueues that share the exact same immediate direct Cohort, as well as workloads in the preemptor's own ClusterQueue (even if standalone).
// - "WithinCohortTree": restricts preemption candidates to workloads in ClusterQueues that belong to the same Cohort Tree (sharing the same root ancestor Cohort), as well as workloads in the preemptor's own ClusterQueue (even if standalone).
// - "AnyClusterQueue": places no relationship restrictions on preemption candidates.
//
// +kubebuilder:validation:Enum=WithinLocalQueue;WithinClusterQueue;WithinParentCohort;WithinCohortTree;AnyClusterQueue
type PreemptionConfigPreemptionQueueScope string

const (
  // WithinLocalQueue restricts preemption candidates to workloads submitted
  // to the exact same LocalQueue (matching name and namespace).
  WithinLocalQueue PreemptionConfigPreemptionQueueScope = "WithinLocalQueue"

  // WithinClusterQueue restricts preemption candidates to workloads submitted
  // to the same ClusterQueue as the preemptor.
  WithinClusterQueue PreemptionConfigPreemptionQueueScope = "WithinClusterQueue"

  // WithinParentCohort restricts preemption candidates to workloads in ClusterQueues
  // that share the exact same immediate direct Cohort, as well as workloads in the
  // preemptor's own ClusterQueue (even if standalone and lacking a parent cohort).
  WithinParentCohort PreemptionConfigPreemptionQueueScope = "WithinParentCohort"

  // WithinCohortTree restricts preemption candidates to workloads in ClusterQueues
  // that belong to the same Cohort Tree (sharing the same root ancestor Cohort),
  // as well as workloads in the preemptor's own ClusterQueue (even if standalone and lacking a parent cohort).
  WithinCohortTree PreemptionConfigPreemptionQueueScope = "WithinCohortTree"

  // AnyClusterQueue places no relationship restrictions on preemption candidates.
  AnyClusterQueue PreemptionConfigPreemptionQueueScope = "AnyClusterQueue"
)


// PreemptionConfigPreemptionCandidateSelector defines the selection criteria for workloads that are candidates for preemption.
// All specified criteria within a candidate selector are combined using logical AND (a candidate workload must satisfy all set fields).
// Cross-field constraints on excludeScope, quota, and fairSharing are enforced by the PreemptionConfig validating webhook.
type PreemptionConfigPreemptionCandidateSelector struct {
  // scope specifies the queue or cohort relation boundary of candidates to the preemptor workload.
  //
  // +required
  Scope PreemptionConfigPreemptionQueueScope `json:"scope,omitempty"`

  // excludeScope excludes an inner queue or cohort boundary from candidates matched by scope.
  // Scopes are ordered from narrowest to widest:
  // WithinLocalQueue < WithinClusterQueue < WithinParentCohort < WithinCohortTree < AnyClusterQueue.
  // excludeScope must be strictly narrower than scope and cannot be AnyClusterQueue.
  // For example, scope: WithinCohortTree with excludeScope: WithinClusterQueue matches other
  // ClusterQueues in the same cohort tree and skips the preemptor's own ClusterQueue.
  //
  // +optional
  ExcludeScope *PreemptionConfigPreemptionQueueScope `json:"excludeScope,omitempty"`

  // numericLabels defines rules for filtering candidates using custom numeric labels on the Workload resource.
  // Multiple numeric labels are joined using AND-rule (all have to be satisfied).
  // Accepts all if not set.
  //
  // +optional
  // +listType=atomic
  NumericLabels []PreemptionConfigNumericLabelConstraint `json:"numericLabels,omitempty"`

  // ClusterQueueSelector defines label selector constraints on candidate ClusterQueues.
  // Accepts all if not set.
  //
  // +optional
  ClusterQueueSelector *metav1.LabelSelector `json:"clusterQueueSelector,omitempty"`

  // labelSelector defines label selector constraints on candidate Workloads.
  // Accepts all if not set.
  //
  // +optional
  LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

  // priority defines the requirements for the priority of candidates.
  // Workloads not matching those requirements will not be considered as preemption candidates.
  // If nil, no priority requirements are enforced.
  //
  // +optional
  Priority *PreemptionConfigPriorityConstraint `json:"priority,omitempty"`

  // priorityClassSelector filters candidate workloads by their priority class
  // (matched against spec.priorityClassRef).
  // Accepts all if not set.
  //
  // +optional
  PriorityClassSelector *PreemptionConfigPriorityClassSelector `json:"priorityClassSelector,omitempty"`

  // timeConstraints defines time-based constraints (such as cumulative execution
  // duration or elapsed duration since creation) for preemption candidates.
  // Workloads not matching these constraints will not be considered as preemption candidates.
  // If not specified, no time constraints are enforced.
  //
  // +optional
  TimeConstraints *PreemptionConfigTimeConstraints `json:"timeConstraints,omitempty"`

  // quota filters candidates by the quota usage of their ClusterQueue and Cohorts
  // (currently, whether they borrow a resource needed by the preemptor).
  // Requires a cross-ClusterQueue cohort scope (scope in WithinParentCohort or WithinCohortTree,
  // and excludeScope in WithinClusterQueue or WithinParentCohort).
  // Re-checked after each simulated eviction. If not specified, no borrowing constraints are
  // enforced on the candidate set.
  //
  // +optional
  Quota *PreemptionConfigQuotaConstraint `json:"quota,omitempty"`

  // fairSharing filters candidates using Fair Sharing Dominant Resource Share (DRS) checks.
  // Requires quota to be set in this candidate selector and global Fair Sharing to be enabled
  // in Kueue's configuration.
  // Compares shares at the branches just below the Lowest Common Ancestor (AlmostLCA) of the
  // preemptor and candidate, re-checked after each simulated eviction.
  // If not specified, no Fair Sharing constraints are enforced.
  //
  // +optional
  FairSharing *PreemptionConfigFairSharingConstraint `json:"fairSharing,omitempty"`
}

// PreemptionConfigQuotaConstraint filters preemption candidates by the quota usage of their
// ClusterQueue and Cohorts (currently, whether they borrow a resource needed by the preemptor).
// Possible values:
// - "Borrowing": the candidate uses at least one resource needed by the preemptor that its
//   ClusterQueue—and every Cohort below the Lowest Common Ancestor (LCA) with the preemptor—is
//   currently borrowing.
//   A resource is needed by the preemptor if its flavor assignment requires preemption for that
//   resource. When quota fits and only topology is short, these are the resources of the
//   PodSets with a topology request.
// - "BorrowingFromPreemptorSubtree": the candidate passes the "Borrowing" check on a needed
//   resource, and at least one ancestor Cohort of the preemptor below the LCA stays within
//   nominal quota on that resource.
//   This matches classical hierarchical reclaimWithinCohort, where the preemptor can reclaim
//   lent quota even if its own ClusterQueue is borrowing.
//
// +enum
// +kubebuilder:validation:Enum=Borrowing;BorrowingFromPreemptorSubtree
type PreemptionConfigQuotaConstraint string

const (
  // PreemptionConfigQuotaBorrowing selects candidates using a needed resource that their
  // ClusterQueue (and every Cohort below the LCA with the preemptor) is currently borrowing.
  PreemptionConfigQuotaBorrowing PreemptionConfigQuotaConstraint = "Borrowing"

  // PreemptionConfigQuotaBorrowingFromPreemptorSubtree requires the candidate ClusterQueue
  // (and its ancestor Cohorts below the LCA) to borrow a needed resource, and at least one
  // ancestor Cohort of the preemptor below the LCA to stay within nominal quota on that resource.
  PreemptionConfigQuotaBorrowingFromPreemptorSubtree PreemptionConfigQuotaConstraint = "BorrowingFromPreemptorSubtree"
)

// PreemptionConfigFairSharingStrategy chooses how Dominant Resource Shares (DRS) are compared
// to decide whether preempting a candidate is fair.
// For every value, shares are re-read before each candidate, so several workloads from one
// ClusterQueue can be selected while the check holds.
// Values match Kueue's global fairSharing.preemptionStrategies (see KEP-1714):
// - "LessThanOrEqualToFinalShare": fair if the preemptor's branch share (after admission) is
//   less than or equal to the candidate's branch share (after eviction).
// - "LessThanInitialShare": fair if the preemptor's branch share (after admission) is strictly
//   less than the candidate's branch share (before eviction).
//
// +enum
// +kubebuilder:validation:Enum=LessThanOrEqualToFinalShare;LessThanInitialShare
type PreemptionConfigFairSharingStrategy string

const (
  // PreemptionConfigFairSharingLessThanOrEqualToFinalShare allows preemption when the preemptor's
  // post-admission share is less than or equal to the candidate's post-eviction share.
  PreemptionConfigFairSharingLessThanOrEqualToFinalShare PreemptionConfigFairSharingStrategy = "LessThanOrEqualToFinalShare"

  // PreemptionConfigFairSharingLessThanInitialShare allows preemption when the preemptor's
  // post-admission share is strictly less than the candidate's pre-eviction share.
  PreemptionConfigFairSharingLessThanInitialShare PreemptionConfigFairSharingStrategy = "LessThanInitialShare"
)

// PreemptionConfigFairSharingConstraint defines Fair Sharing (DRS) filtering for candidates.
type PreemptionConfigFairSharingConstraint struct {
  // strategy selects the DRS comparison strategy at AlmostLCA(preemptor, candidate).
  //
  // +required
  Strategy PreemptionConfigFairSharingStrategy `json:"strategy,omitempty"`
}

// PreemptionConfigTimeConstraints groups time-based constraints for filtering
// preemption candidates.
// Multiple constraints are joined using logical AND (all specified constraints must be satisfied).
// At least one constraint must be specified.
//
// +kubebuilder:validation:MinProperties=1
type PreemptionConfigTimeConstraints struct {
  // execution defines the requirements for candidates based on cumulative execution duration.
  // A workload's cumulative execution duration is the total duration spent in the Admitted
  // state across admission cycles (the sum of accumulated past execution duration and the
  // elapsed duration of the current admission, if currently admitted).
  // Workloads not matching these requirements will not be considered as preemption candidates.
  // If not specified, no execution requirements are enforced.
  //
  // +optional
  Execution *PreemptionConfigDurationConstraint `json:"execution,omitempty"`

  // sinceCreation defines the requirements for candidates based on workload age since creation.
  // A workload's time since creation is the elapsed duration measured from metadata.creationTimestamp
  // until the time of preemption evaluation.
  // Workloads not matching these requirements will not be considered as preemption candidates.
  // If not specified, no since creation requirements are enforced.
  //
  // +optional
  SinceCreation *PreemptionConfigDurationConstraint `json:"sinceCreation,omitempty"`

  // sinceQueueOrder defines the requirements for candidates based on the time elapsed since
  // their queue-order timestamp.
  // The queue-order timestamp reflects PodsReady-timeout and AdmissionCheck requeues, and
  // otherwise equals metadata.creationTimestamp.
  // For example, comparison: LessThan selects candidates that entered the queue more recently
  // than the preemptor.
  // Workloads not matching these requirements will not be considered as preemption candidates.
  // If not specified, no queue-order requirements are enforced.
  //
  // +optional
  SinceQueueOrder *PreemptionConfigDurationConstraint `json:"sinceQueueOrder,omitempty"`
}

// PreemptionConfigDurationConstraint describes the rules for filtering preemption candidates
// based on an elapsed duration, such as cumulative execution duration or duration since creation.
// For example, this can be used to protect newly admitted workloads from immediate preemption by
// setting minSeconds on execution, or to protect older workloads near completion by setting
// maxSeconds on sinceCreation.
// Multiple fields are joined using logical AND (all specified bounds and comparisons must be satisfied).
// At least one property must be specified.
//
// +kubebuilder:validation:AtLeastOneOf=minSeconds;maxSeconds;comparison
// +kubebuilder:validation:XValidation:rule="!has(self.minSeconds) || !has(self.maxSeconds) || self.minSeconds <= self.maxSeconds",message="minSeconds must be less than or equal to maxSeconds"
type PreemptionConfigDurationConstraint struct {
  // minSeconds specifies the minimum elapsed duration, in seconds (inclusive), a candidate workload must have
  // accumulated for the time metric to be considered for preemption.
  // If not specified, no lower bound is enforced.
  //
  // +optional
  // +kubebuilder:validation:Minimum=1
  MinSeconds *int32 `json:"minSeconds,omitempty"`

  // maxSeconds specifies the maximum elapsed duration, in seconds (inclusive),a candidate workload can have
  // accumulated for the time metric to be considered for preemption.
  // If not specified, no upper bound is enforced.
  //
  // +optional
  // +kubebuilder:validation:Minimum=1
  MaxSeconds *int32 `json:"maxSeconds,omitempty"`

  // comparison defines how the candidate's duration compares to the preemptor's
  // duration for the same constraint.
  // If not specified, no relative comparison against the preemptor is enforced.
  //
  // +optional
  Comparison *NumericComparison `json:"comparison,omitempty"`
}

// PreemptionConfigNumericLabelConstraint describes the rule for filtering a custom numerical label.
// For example, this can be used to filter candidates based on the label describing the
// required topology domain size, such as the "number of TPUs".
// If a user has a label "number-of-tpus" that describes the number of TPUs required in a single cube,
// it can be used to create a rule that selects only workloads requiring smaller cube slices
// by defining comparison: "LessThan". Such a configuration would allow preemption of "smaller" workloads,
// to achieve better cluster utilization and decrease fragmentation.
// Please note that those labels are not copied out of the box from job-like objects.
// You should remember to append the designated labels to the list of labels
// copied to the workload via the Kueue main configuration
// if you wish to use a custom label.
// As Kubernetes label values cannot start with '-', integer labels are always non-negative.
// A negative fallbackValue can thus ensure workloads without the label compare smaller than any labeled workload if this is desired.
type PreemptionConfigNumericLabelConstraint struct {
  // key is the label key that stores the integer value in the workload that will
  // be used for candidate selection.
  //
  // +kubebuilder:validation:Required
  // +kubebuilder:validation:MaxLength=316
  Key string `json:"key"`

  // fallbackValue is used when a workload does not have the label key
  // or the value under the key cannot be parsed as an integer.
  // If not specified, workloads without the label or
  // with a label value not parsable as int are treated as incomparable,
  // and therefore excluded from preemption candidates.
  // +optional
  FallbackValue *int32 `json:"fallbackValue,omitempty"`

  // comparison defines how the candidate's label value compares to the preemptor's.
  // +optional
  Comparison *NumericComparison `json:"comparison,omitempty"`

  // minValue specifies the lowest label value a candidate workload can have to be considered for preemption.
  // +optional
  // +kubebuilder:validation:Minimum=0
  MinValue *int32 `json:"minValue,omitempty"`

  // maxValue specifies the highest label value a candidate workload can have to be considered for preemption.
  // +optional
  // +kubebuilder:validation:Minimum=0
  MaxValue *int32 `json:"maxValue,omitempty"`
}

// NumericComparison defines how a specified numeric property (e.g., priority or custom numeric label value) of the candidate compares to the same property of the preemptor.
// Possible values are:
// - "LessThan": permits preemption if candidate field value < preemptor field value
// - "GreaterThan": permits preemption if candidate field value > preemptor field value
// - "LessThanOrEqual": permits preemption if candidate field value <= preemptor field value
// - "GreaterThanOrEqual": permits preemption if candidate field value >= preemptor field value
// +kubebuilder:validation:Enum=LessThan;GreaterThan;LessThanOrEqual;GreaterThanOrEqual
type NumericComparison string

const (
  // LessThan permits preemption if candidate field value < preemptor field value
  LessThan NumericComparison = "LessThan"
  // GreaterThan permits preemption if candidate field value > preemptor field value
  GreaterThan NumericComparison = "GreaterThan"
  // LessThanOrEqual permits preemption if candidate field value <= preemptor field value
  LessThanOrEqual NumericComparison = "LessThanOrEqual"
  // GreaterThanOrEqual permits preemption if candidate field value >= preemptor field value
  GreaterThanOrEqual NumericComparison = "GreaterThanOrEqual"
)

// Kueue uses full, descriptive identifiers ("LessThan", "GreaterThan", "LessThanOrEqual", "GreaterThanOrEqual").
// This maintains consistency with equality comparisons, enhances YAML readability, and provides
// clear, intuitive semantics for cluster administrators.

// PreemptionConfigPriorityConstraint defines the requirements for the priority of preemption candidates.
type PreemptionConfigPriorityConstraint struct {
  // mode specifies whether priority comparison uses base or boosted (effective) priority.
  //
  // +kubebuilder:validation:Required
  Mode PreemptionConfigPriorityMode `json:"mode"`

  // comparison defines how the candidate's priority compares to the preemptor's priority.
  // For example, "LessThan" means that only workloads with lower
  // priority will be allowed as preemption candidates.
  //
  // +kubebuilder:validation:Required
  Comparison NumericComparison `json:"comparison"`

  // maxValue specifies the highest priority a candidate workload can have to be considered
  // for preemption, in the priority selected by mode.
  // It is an absolute bound that does not depend on the preemptor's priority, and it is
  // combined with comparison using logical AND.
  // If not specified, no upper bound is enforced.
  //
  // +optional
  MaxValue *int32 `json:"maxValue,omitempty"`
}

// PreemptionConfigPriorityClassSelector filters workloads by their priority class
// (matched against the Workload's spec.priorityClassRef, which is populated by Kueue
// for both WorkloadPriorityClass and Pod PriorityClass).
// When both sourceRef and nameExpressions are specified, a workload must satisfy both (logical AND).
// When WorkloadPriorityClassDefaulting is enabled and a "default" WorkloadPriorityClass exists,
// or when a globalDefault Pod PriorityClass is configured, its name (e.g., "default") can be used
// in nameExpressions to match or exclude workloads that do not explicitly specify a priority class.
type PreemptionConfigPriorityClassSelector struct {
  // sourceRef filters workloads by the API group and kind of their priority class
  // (matched against Workload.spec.priorityClassRef.group and Workload.spec.priorityClassRef.kind;
  // workloads without a priorityClassRef do not match when sourceRef is set).
  // If omitted, priority classes of any supported source (WorkloadPriorityClass or Pod PriorityClass) match.
  //
  // +optional
  SourceRef *PriorityClassSourceRef `json:"sourceRef,omitempty"`

  // nameExpressions is a list of priority class name selector requirements
  // (matched against Workload.spec.priorityClassRef.name). The requirements are ANDed.
  // If omitted, no priority class name restrictions are enforced.
  // When set, nameExpressions must contain at least one requirement.
  //
  // +optional
  // +listType=atomic
  // +kubebuilder:validation:MinItems=1
  // +kubebuilder:validation:MaxItems=16
  NameExpressions []PriorityClassSelectorRequirement `json:"nameExpressions,omitempty"`
}

// PriorityClassGroup indicates the API group of the PriorityClass object.
//
// +enum
// +kubebuilder:validation:Enum=kueue.x-k8s.io;scheduling.k8s.io
type PriorityClassGroup string

const (
  // PodPriorityClassGroup represents the core Kubernetes scheduling group.
  PodPriorityClassGroup PriorityClassGroup = "scheduling.k8s.io"

  // WorkloadPriorityClassGroup represents the Kueue-specific priority group.
  WorkloadPriorityClassGroup PriorityClassGroup = "kueue.x-k8s.io"
)

// PriorityClassKind is the kind of the PriorityClass object.
//
// +enum
// +kubebuilder:validation:Enum=WorkloadPriorityClass;PriorityClass
type PriorityClassKind string

const (
  // PodPriorityClassKind represents the core Kubernetes PriorityClass kind.
  PodPriorityClassKind PriorityClassKind = "PriorityClass"

  // WorkloadPriorityClassKind represents the Kueue WorkloadPriorityClass kind.
  WorkloadPriorityClassKind PriorityClassKind = "WorkloadPriorityClass"
)

// PriorityClassSourceRef identifies the API group and kind of a priority class source.
//
// +kubebuilder:validation:XValidation:rule="(self.group == 'scheduling.k8s.io') ? self.kind == 'PriorityClass' : true",message="only the PriorityClass kind is allowed for the scheduling.k8s.io group"
// +kubebuilder:validation:XValidation:rule="(self.group == 'kueue.x-k8s.io') ? self.kind == 'WorkloadPriorityClass' : true",message="only the WorkloadPriorityClass kind is allowed for the kueue.x-k8s.io group"
type PriorityClassSourceRef struct {
  // group is the API group of the PriorityClass object.
  // Use "kueue.x-k8s.io" for WorkloadPriorityClass.
  // Use "scheduling.k8s.io" for Pod PriorityClass.
  //
  // +required
  Group PriorityClassGroup `json:"group,omitempty"`

  // kind is the kind of the PriorityClass object.
  // Use "WorkloadPriorityClass" for group "kueue.x-k8s.io".
  // Use "PriorityClass" for group "scheduling.k8s.io".
  //
  // +required
  Kind PriorityClassKind `json:"kind,omitempty"`
}

// PriorityClassSelectorRequirement is a selector that contains values and an operator
// that relates the priority class name (Workload.spec.priorityClassRef.name) to the set of values.
type PriorityClassSelectorRequirement struct {
  // operator represents a priority class name's relationship to a set of values.
  // Valid operators are In and NotIn.
  //
  // +required
  Operator PriorityClassSelectorOperator `json:"operator,omitempty"`

  // values is an array of priority class names (matched against Workload.spec.priorityClassRef.name).
  // For In, a workload matches only if its spec.priorityClassRef.name equals any value in this list
  // (workloads without a priorityClassRef do not match).
  // For NotIn, a workload matches only if its spec.priorityClassRef.name does not equal any value
  // in this list (workloads without a priorityClassRef always match).
  //
  // +required
  // +listType=set
  // +kubebuilder:validation:MinItems=1
  // +kubebuilder:validation:MaxItems=16
  // +kubebuilder:validation:items:MinLength=1
  // +kubebuilder:validation:items:MaxLength=253
  // +kubebuilder:validation:items:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
  Values []string `json:"values,omitempty"`
}

// PriorityClassSelectorOperator is the set of operators that can be used in a PriorityClassSelectorRequirement.
// +kubebuilder:validation:Enum=In;NotIn
type PriorityClassSelectorOperator string

const (
  PriorityClassSelectorOpIn    PriorityClassSelectorOperator = "In"
  PriorityClassSelectorOpNotIn PriorityClassSelectorOperator = "NotIn"
)

// PreemptionConfigPriorityMode defines whether base or boosted (effective) priority is used when comparing candidates against the preemptor.
// Possible values are:
// - "Base": uses the raw priority value as assigned in the Workload resource (`spec.priority`) for both the candidate and preemptor, ignoring any priority boost.
// - "Boosted": uses the effective priority value, adjusted by the priority boost mechanism (if enabled), for both the candidate and preemptor.
//
// +kubebuilder:validation:Enum=Base;Boosted
type PreemptionConfigPriorityMode string

const (
  // Base uses the raw priority value as assigned in the Workload resource (`spec.priority`) for both the candidate and preemptor, ignoring any priority boost.
  Base PreemptionConfigPriorityMode = "Base"
  // Boosted uses the effective priority value, adjusted by the priority boost mechanism (if enabled), for both the candidate and preemptor.
  Boosted PreemptionConfigPriorityMode = "Boosted"
)
```

Grouping time-based filters under the nested `timeConstraints` struct keeps `candidateSelectors` concise, avoids Kubernetes API naming ambiguity (`*Time` fields represent RFC 3339 timestamps rather than durations), and allows future extensions with additional condition-based duration constraints (such as `sinceAdmission` or `sinceEviction`) without restructuring the API.

#### Queue-Order Time Constraint (`timeConstraints.sinceQueueOrder`) (since v0.22)

In v0.21 ([#17559](https://github.com/kubernetes-sigs/kueue/pull/17559)), `PreemptionConfigTimeConstraints` added `execution` and `sinceCreation`.
To match `withinClusterQueue: LowerOrNewerEqualPriority`, a selector must compare each workload's queue-order timestamp (which reflects PodsReady-timeout and AdmissionCheck requeues) instead of `metadata.creationTimestamp`.
`timeConstraints.sinceQueueOrder` adds this: it filters candidates by the time elapsed since their queue-order timestamp, so `comparison: LessThan` selects candidates that entered the queue more recently than the preemptor.

Matching `LowerOrNewerEqualPriority` takes two selectors, because fields in one selector are ANDed:

```yaml
spec:
  rules:
    - name: within-cq-lower-or-newer-equal-priority
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - scope: "WithinClusterQueue"
          priority:
            mode: "Boosted"
            comparison: "LessThan"
        - scope: "WithinClusterQueue"
          priority:
            mode: "Boosted"
            comparison: "LessThanOrEqual"
          timeConstraints:
            sinceQueueOrder:
              comparison: "LessThan"
```

`sinceQueueOrder` only filters candidates; ordering them by queue-order timestamp remains in [Future Work](FUTURE_WORK.md#configurable-candidate-ordering).

#### Default Candidate Ordering

By default, candidates are ordered by Kueue's standard rules (from [`pkg/scheduler/preemption/policy/ordering.go`](https://github.com/kubernetes-sigs/kueue/blob/main/pkg/scheduler/preemption/policy/ordering.go#L35-L42)):

0. Workloads already marked for preemption first.
1. Workloads from other ClusterQueues before the preemptor's own ClusterQueue.
2. (AdmissionFairSharing only) Higher LocalQueue fair sharing usage first.
3. Lower effective priority first.
4. More recently admitted workloads first.
5. Workload UID (for a deterministic order).

Starting in v0.22, **Fair Sharing DRS ordering** is added in front of this list for any trigger tier where global Fair Sharing is enabled and a matching rule has a `fairSharing` selector.
In that tier, every candidate is ranked by its **DRS path (highest first)** before the standard rules:

- **One order for every candidate:** All candidates in the tier use this same key, including workloads in the preemptor's own ClusterQueue and workloads matched by non-`fairSharing` selectors.
  Workloads from the most over-share part of the Cohort tree go first; Fair Sharing candidates are not grouped ahead of or behind other candidates.
  Using one ordering keeps candidate selection deterministic.
- **What the DRS path is:** The list of Dominant Resource Shares (DRS) along the path from just below the root Cohort down to the candidate's ClusterQueue.
  These values include the incoming workload's usage in the preemptor's ClusterQueue and update after each simulated eviction.
- **How two paths are compared:** Walk both paths from the top (below the root Cohort); the first level with a higher DRS wins.
  If one path ends at a ClusterQueue while the other goes into a sub-Cohort with the same DRS, the sub-Cohort comes first.
  Equal paths (such as two workloads in the same ClusterQueue) fall through to the standard rules above.
- **Outside the Cohort tree:** Candidates from another Cohort tree rank last on the DRS key.

Tiers with no `fairSharing` selector use only the standard rules.

Custom candidate ordering is in [Future Work](FUTURE_WORK.md#configurable-candidate-ordering).

#### Isolated Preemption Passes (`spec.passes`) and Non-Borrowing Reclaim (since v0.22)

Trigger tiers (`Always` → `InsufficientQuota` → `QuotaFeasibleAndInsufficientTopology`) are cumulative: victims chosen in an earlier tier stay evicted when the next tier runs.
Some policies instead need an all-or-nothing attempt that rolls back if the final state breaks a rule—for example:

- **Non-borrowing reclaim:** Reclaim borrowed quota only if the preemptor ends up within nominal quota.
  The `spec.preemption` policies check this at different levels:
  - `reclaimWithinCohort` with `borrowWithinCohort: Never`: the preemptor ClusterQueue must end up within its own nominal quota, except for candidates it can take through [hierarchical subtree reclaim](#hierarchical-subtree-reclaim-quota-borrowingfrompreemptorsubtree-since-v022).
  - `FairSharingPreemptWithinNominal`: the preemptor's branch just below its Lowest Common Ancestor with the candidate (AlmostLCA) must be within nominal quota on the requested resources, counting the incoming workload.
    In a flat cohort, that branch is the preemptor ClusterQueue.
- **Outcome-constrained runs:** e.g. Preempt lower-priority workloads of the same topology shape; otherwise roll back and fall back to normal Fair Sharing and defragmentation.

`spec.rules` stays flat (preserving `v1alpha1` compatibility), and `spec.passes` adds an optional ordered list of isolated passes (capped with `MaxItems` to bound scheduler latency):

- Passes run in the order they are listed.
  The list is atomic (`+listType=atomic`), so an update always replaces it as a whole and the stored order is the order that was written.
  A validation rule keeps pass names unique.
- Each pass runs the rules listed in its `ruleNames` through the trigger tiers.
- The first pass after which the workload fits and the pass-level constraints hold wins.
  Fitting refers to the preemption simulation; admission happens later and can still fail (for example, because of overlapping preemption targets).
  If a pass fails, all its simulated evictions roll back before the next pass starts.
- `preemptorBorrowing` is the pass-level constraint on the final post-preemption state:
  - `Allowed` (default): the pass succeeds once cohort quota fits, even if the preemptor ClusterQueue borrows.
  - `Forbidden`: the pass succeeds only if the preemptor ClusterQueue's final usage (with the incoming workload) fits within its nominal quota on all requested resources.
- If `spec.passes` is omitted, a single default pass runs all `spec.rules` with `preemptorBorrowing: Allowed`.

`preemptorBorrowing: Forbidden` is checked on the preemptor ClusterQueue.
It therefore matches `FairSharingPreemptWithinNominal` only in a flat cohort; in a hierarchical cohort the `spec.preemption` check is made at the AlmostLCA with each candidate.

This example first tries to reclaim borrowed quota without a share check, and keeps the result only if the preemptor ClusterQueue ends up within its nominal quota.
Otherwise the pass rolls back and Fair Sharing preemption runs with borrowing allowed:

```yaml
spec:
  rules:
    - name: reclaim-within-nominal
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - scope: "WithinCohortTree"
          excludeScope: "WithinClusterQueue"
          quota: "Borrowing"
    - name: fair-sharing
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - scope: "WithinCohortTree"
          excludeScope: "WithinClusterQueue"
          quota: "Borrowing"
          fairSharing:
            strategy: "LessThanOrEqualToFinalShare"
  passes:
    - name: reclaim-only
      ruleNames: ["reclaim-within-nominal"]
      preemptorBorrowing: "Forbidden"
    - name: fair-sharing
      ruleNames: ["fair-sharing"]
```

#### Hierarchical Subtree Reclaim (`quota: BorrowingFromPreemptorSubtree`) (since v0.22)

`quota: Borrowing` checks whether the candidate ClusterQueue (and every Cohort below the LCA) is borrowing a needed resource.
In classical hierarchical `reclaimWithinCohort`, a preemptor ClusterQueue can also reclaim lent quota when one of its ancestor Cohorts below the LCA is within nominal quota, even if the ClusterQueue itself is borrowing.
To match this, `quota: BorrowingFromPreemptorSubtree` requires the candidate ClusterQueue (and its ancestor Cohorts below the LCA) to borrow a needed resource, and at least one ancestor Cohort of the preemptor below the LCA to stay within nominal quota on that resource.

Because the preemptor ClusterQueue itself may end up borrowing, this selector is meant for a pass with `preemptorBorrowing: Allowed` (the default).
Like `Borrowing`, this check is re-evaluated after each simulated eviction: a candidate that fails only the preemptor-subtree part can pass later, once an eviction in the preemptor's subtree brings that subtree within nominal quota.

This example matches `reclaimWithinCohort: Any` with `borrowWithinCohort: Never` in a hierarchical cohort.
The first pass reclaims borrowed quota only if the preemptor ClusterQueue ends up within its nominal quota; otherwise it rolls back and the second pass reclaims quota lent by the preemptor's subtree:

```yaml
spec:
  rules:
    - name: reclaim
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - scope: "WithinCohortTree"
          excludeScope: "WithinClusterQueue"
          quota: "Borrowing"
    - name: subtree-reclaim
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - scope: "WithinCohortTree"
          excludeScope: "WithinClusterQueue"
          quota: "BorrowingFromPreemptorSubtree"
  passes:
    - name: reclaim-within-nominal
      ruleNames: ["reclaim"]
      preemptorBorrowing: "Forbidden"
    - name: subtree-reclaim
      ruleNames: ["subtree-reclaim"]
```

#### Known Differences from `spec.preemption`

Rules in a `PreemptionConfig` differ from the equivalent `spec.preemption` policies in the following ways:

- **Per-resource borrowing:** `quota: Borrowing` checks that the workload uses a resource its queue is actually borrowing (matching `spec.preemption` Fair Sharing, rather than classical preemption's cross-resource check).
- **Hierarchical subtree reclaim order:** Classical preemption tries subtree-reclaim candidates as a separate group before the candidates it can take only while borrowing.
  `PreemptionConfig` ranks all candidates of a tier with the default ordering, so the same candidates are eligible, but the victim order can differ when `quota: Borrowing` and `quota: BorrowingFromPreemptorSubtree` selectors match in one tier.
- **Exact DRS ties:** On an exact tie where two paths split, the order follows the default ordering (next level of the path, then standard rules) instead of the `spec.preemption` Fair Sharing tie-break.
- **`LessThanInitialShare` per ClusterQueue:** `spec.preemption` Fair Sharing picks at most one victim per ClusterQueue when this strategy runs second (after `LessThanOrEqualToFinalShare`) and evicts whole workloads. `PreemptionConfig` re-checks shares before each pick, so it can take several while the check holds.
- **Preemption reason:** All victims get `ConfigurablePreemption` (with the config name in `Evicted.underlyingCause`).
  Victims of rules generated from `spec.preemption` are the exception: they keep today's reasons (see [Translating `spec.preemption` to `PreemptionConfig`](#translating-specpreemption-to-preemptionconfig-since-v022)).
- **Partial preemption:** `PreemptionConfig` victims are always evicted whole; `PartialPreemption` does not shrink them (see [KEP-975](../975-partial-preemption/README.md)).
  A ClusterQueue that moves from `spec.preemption` to a standalone `PreemptionConfig` therefore loses partial preemption.

#### Workload Requeuing When No Candidates Are Available
If a workload cannot be admitted due to current preemption config (for example `timeConstraints.execution.minSeconds`), the candidate-finder computes a retry time indicating when candidate searching can be retried. When this timestamp elapses, Kueue moves the workload from the inadmissible queue back to the active queue, so scheduling can proceed.

The computed timestamp corresponds to the minimum of the encountered constraints until candidate searching halts, rather than the limit whose expiration would fully unblock the workload. The primary goal of this timestamp is to ensure that the candidate search will be able to make forward progress or have an opportunity to consider additional candidates. The computed timestamp is generally earlier than or equal to the actual time when the workload can be fully scheduled. This heuristic does not attempt to calculate exact, optimal unblocking times, as the state of the system can change in the meantime.

### Dynamically Adjusted Candidate Generation (DACG) (since v0.22)

This section describes the algorithm that implements the selector and ordering semantics defined in [Proposed API PreemptionConfig](#proposed-api-preemptionconfig).
It is not part of the API: another implementation that selects the same victims would be equally valid.

Because `quota` checks, `fairSharing` checks, and DRS paths change after every simulated eviction, the evaluator cannot sort a flat list once.
Instead, it picks candidates one by one from **Per-Selector, Per-ClusterQueue Priority Queues** (min-heaps).
Building the heaps takes `O(n)` and each pick takes `O(log(n/c) + c)` (up to the number of selectors and Cohort tree depth), where `n` is candidate workloads and `c` is ClusterQueues. This avoids a full `O(n log n)` sort when only a few victims are needed.

1. **Build a min-heap per queue:** Group workloads by `(CandidateSelector, ClusterQueue)` using only static selector fields.
   Every workload in a queue shares the same DRS path, so its internal order is fixed (the standard ordering).
   Build a min-heap for each queue once when the tier starts; workloads are popped lazily as needed.
2. **Pick the best head:** Read current DRS values from the simulated state and pick in two steps, using the tier's [default ordering](#default-candidate-ordering).
   First pick the best front workload among the active queues of each ClusterQueue, then pick the top one among those per-ClusterQueue winners.
   With AdmissionFairSharing, LocalQueue usage is compared only between workloads of one ClusterQueue, so comparing all heads at once could depend on the comparison order.
3. **Run dynamic checks:** Before accepting the picked workload, check its queue's dynamic rules:

   | Queue selector | Dynamic check on the picked workload | If the check fails |
   | -------------- | ------------------------------------ | ------------------ |
   | No `quota` | None. | — |
   | `quota: Borrowing` | The workload uses a resource needed by the preemptor that its ClusterQueue, and every Cohort below the LCA with the preemptor, is still borrowing. | Drop the queue if its ClusterQueue, or any of its ancestor Cohorts below the LCA with the preemptor, no longer borrows any needed resource; otherwise skip this workload. Both are permanent because borrowing only goes down during a search. |
   | `quota: BorrowingFromPreemptorSubtree` | The `quota: Borrowing` check, and at least one ancestor Cohort of the preemptor below the LCA stays within nominal quota on that resource. | If the borrowing part fails, drop the queue or skip this workload as for `quota: Borrowing`. If only the preemptor-subtree part fails, park this workload; it can pass again once an eviction in the preemptor's subtree brings that subtree within nominal quota. |
   | `fairSharing: LessThanOrEqualToFinalShare` | The selector's `quota` check, then the share check with this workload removed. | Park the whole queue if the preemptor's branch share is above the candidate's branch share before eviction, because no workload in the queue can pass; otherwise park this workload. |
   | `fairSharing: LessThanInitialShare` | The selector's `quota` check, then the share check on current shares. | Park the whole queue. |

   Validation already forbids `quota` and `fairSharing` on the preemptor's own ClusterQueue, so own-queue workloads are never gated.
   If a check fails, pick again.
4. **Wake parked candidates:** Parked workloads and queues are kept, not discarded.
   Whenever a victim is picked from the preemptor's own ClusterQueue or from a ClusterQueue sharing a Cohort with it below the root, the preemptor's share (and the usage of its ancestor Cohorts) can drop, so parked items return to their original spot and can be tried again ([issue #14122](https://github.com/kubernetes-sigs/kueue/issues/14122)).
5. **Keep selectors separate and avoid duplicates:** Dropping or parking one queue never affects other queues for the same ClusterQueue, so a workload can still be picked through another selector.
   The evaluator tracks already-picked workloads and skips them in other queues.
   The eviction message records every rule and selector whose checks the workload passed when picked.
6. **Backfill and verify:** Once the preemptor fits, reverse-order backfilling puts back every victim the preemptor does not need.
   Then each remaining victim that was picked only through `fairSharing` selectors is checked again in the final state (incoming workload admitted, remaining victims evicted).
   It must pass the share check of at least one of those selectors.
   If a victim fails, none of the selected victims is preempted (including victims from earlier tiers), as in `spec.preemption` Fair Sharing ([issue #14543](https://github.com/kubernetes-sigs/kueue/issues/14543)).
   This holds even if the victim set before backfilling passed every check.
   The preemptor then stays pending, unless the `FairSharingPreemptWithinClusterQueueFallback` retry finds victims.
   Victims that also passed a selector without `fairSharing` are not checked; see [Future Work](FUTURE_WORK.md#post-backfill-fair-sharing-re-verification).
   The feature gates that control this step are listed in [Interaction with Global Fair Sharing](#interaction-with-global-fair-sharing-configuration-and-admission-webhooks-since-v022).

The dynamic checks reuse the same share math, strategies, and per-resource borrowing logic as `spec.preemption` Fair Sharing; only the candidate loop is new.

### Integration

To minimize modifications to existing scheduling and preemption logic during Alpha, configurable preemption candidates are appended after the classical/fair sharing preemption candidates (or run standalone when `ClusterQueue.spec.preemption` policies are set to `Never`):

1. **Classical/fair sharing candidates first**: The existing classical or fair sharing algorithm (selected by the global Kueue configuration) yields its candidates in its usual order, unchanged.
2. **Configurable candidates appended at the end**: Candidates from `PreemptionConfig` rules are appended tier by tier (`Always`, then `InsufficientQuota`, then `QuotaFeasibleAndInsufficientTopology`; see [Proposed API PreemptionConfig](#proposed-api-preemptionconfig)). Within each tier, DACG picks and deduplicates candidates using the default ordering (including Fair Sharing DRS ordering when a matching rule in the tier has a `fairSharing` selector).
3. **No double selection**: Each yielded candidate is removed from the scheduling snapshot, so workloads already selected by classical/fair sharing preemption are never selected again by `PreemptionConfig` rules.
4. **Per attempt**: For classical preemption, which may run separate attempts with and without borrowing, configurable candidates are appended at the end of each attempt. For fair sharing, they are appended after all fair sharing strategies have been tried.
5. **Minimal set**: Once the preemptor fits, reverse-order backfilling runs over the full sequence of selected candidates to keep the set of preempted workloads minimal.
   The remaining victims are then verified: `spec.preemption` Fair Sharing victims against the global `preemptionStrategies` as today, and `fairSharing` victims as in [DACG](#dynamically-adjusted-candidate-generation-dacg-since-v022) step 6.
   If one victim fails, none of the selected victims is preempted, whether it was selected through `spec.preemption` or `PreemptionConfig`.

As a result, when `spec.preemption` is enabled in Alpha, `PreemptionConfig` candidates complement classical/fair sharing preemption instead of competing with it: a configurable candidate is never preferred over a classical/fair sharing candidate, even if the default ordering would place it earlier. When `spec.preemption` policies are set to `Never`, `PreemptionConfig` runs standalone as the sole preemption mechanism for that ClusterQueue.

This section describes the behavior while `ConfigurablePreemptionsTranslateSpecPreemption` is off.
With that gate on, a ClusterQueue uses either `spec.preemption` or a referenced `PreemptionConfig`, and nothing is appended (see [Translating `spec.preemption` to `PreemptionConfig`](#translating-specpreemption-to-preemptionconfig-since-v022)).

#### Interaction with Global Fair Sharing Configuration and Admission Webhooks (since v0.22)

Global `fairSharing` in Kueue's `Configuration` still controls cohort admission order, DRS accounting, weights, and metrics across the cluster.
`PreemptionConfig` ignores global `fairSharing.preemptionStrategies`; each `fairSharing` selector sets its own `strategy`.

| # | Global Fair Sharing | CQ uses `PreemptionConfig` | Config has `fairSharing` | Behavior |
| - | ------------------- | -------------------------- | ------------------------ | -------- |
| 1 | Off | No | — | Classical preemption (unchanged). |
| 2 | On | No | — | `spec.preemption` Fair Sharing preemption (unchanged). |
| 3 | Off | Yes | No | `PreemptionConfig` runs (after `spec.preemption`, if set). |
| 4 | Off | Yes | Yes | Webhook rejects new or changed `fairSharing` selectors. If global Fair Sharing is turned off later, the scheduler skips them and logs a warning. |
| 5 | On | Yes | No | `PreemptionConfig` runs after `spec.preemption` Fair Sharing preemption, if `spec.preemption` is set. When `spec.preemption` is `Never`, this CQ does no Fair Sharing preemption (admission order, DRS accounting, and incoming preemptions from other CQs still work) and the webhook warns. |
| 6 | On | Yes | Yes | `fairSharing` selectors run with their own `strategy`, DRS ordering, and CQ/Cohort weights. Global `preemptionStrategies` is ignored. |

**Admission webhooks:**
- **`PreemptionConfig` validating webhook:**
  - Enforces cross-field candidate selector rules (kept in the webhook rather than CRD CEL for readability and field-level error paths):
    - `excludeScope`, if set, must be strictly narrower than `scope` and cannot be `AnyClusterQueue`.
    - `quota`, if set, requires a cross-ClusterQueue cohort scope (`scope` in `WithinParentCohort` or `WithinCohortTree`, and `excludeScope` in `WithinClusterQueue` or `WithinParentCohort`).
    - `fairSharing`, if set, requires `quota` to be set.
  - Rejects `passes[].ruleNames` entries that are not defined in `spec.rules`.
  - When global Fair Sharing is off: rejects creating a config with a `fairSharing` selector, or updating one to add or change a `fairSharing` selector. Updates that remove existing `fairSharing` selectors or leave them untouched are allowed.
  - When global Fair Sharing is on and the config has no `fairSharing` selectors: emits a non-blocking warning if referenced by a standalone `ClusterQueue` (`spec.preemption` policies are `Never`).
- **`ClusterQueue` validating webhook:**
  - When global Fair Sharing is on, `kueue.x-k8s.io/preemption-config-name` is set, and `spec.preemption` policies are `Never`: checks the referenced `PreemptionConfig` and emits a non-blocking warning if it has no `fairSharing` selectors.
  - When `ConfigurablePreemptionsTranslateSpecPreemption` is on: rejects creating or updating a ClusterQueue that sets `kueue.x-k8s.io/preemption-config-name` together with a `spec.preemption` policy other than `Never`.

**Mutability and feature gate:**
- All `PreemptionConfig` fields (including `excludeScope`, `quota`, and `fairSharing`) and the `kueue.x-k8s.io/preemption-config-name` annotation are mutable.
  A change applies from the next scheduling cycle.
- When `ConfigurablePreemptions` is turned off, Kueue ignores `PreemptionConfig` objects and the annotation.
  They stay stored and apply again when the gate is turned back on.
  Each ClusterQueue then preempts only through `spec.preemption`, so a ClusterQueue with all policies set to `Never` does not preempt.
- `ConfigurablePreemptionsTranslateSpecPreemption` requires `ConfigurablePreemptions`.
  When it is off, `spec.preemption` runs on the existing classical and Fair Sharing implementations, and `PreemptionConfig` candidates are appended after them as described in [Integration](#integration).
  When it is turned on, a stored ClusterQueue that sets both the annotation and a `spec.preemption` policy other than `Never` becomes inactive until one of the two is removed (see [Translating `spec.preemption` to `PreemptionConfig`](#translating-specpreemption-to-preemptionconfig-since-v022)).

**Global Fair Sharing feature gates:**
- `FairSharingReevaluatePreemptionCandidates`: Ignored (DACG already wakes parked candidates).
- `FairSharingVerifyFinalTargets`: Applies.
  When on, `fairSharing` victims are verified after backfilling ([DACG](#dynamically-adjusted-candidate-generation-dacg-since-v022) step 6).
  When off, backfilling only keeps the victim set minimal.
- `FairSharingPreemptWithinNominal`: Ignored.
  `spec.preemption` Fair Sharing lets a preemptor within its nominal quota reclaim borrowed resources without the share check.
  A standalone `PreemptionConfig` ClusterQueue expresses this with a `quota: Borrowing` selector with no `fairSharing`, run in an [isolated pass](#isolated-preemption-passes-specpasses-and-non-borrowing-reclaim-since-v022) with `preemptorBorrowing: Forbidden` so that it applies only when the preemptor ClusterQueue stays within nominal quota.
  Remaining v0.22 gap: this matches the `spec.preemption` check only in a flat cohort.
  In a hierarchical cohort the `spec.preemption` check is made at the AlmostLCA with each candidate, which a pass-level check on the preemptor ClusterQueue does not reproduce.
  `spec.preemption` Fair Sharing still covers this for a ClusterQueue whose `reclaimWithinCohort` is not `Never`, when `FairSharingPreemptWithinNominal` is on and only for the candidates that policy allows.
- `FairSharingPreemptWithinClusterQueueFallback`: Applies.
  When on and verification fails, the search is retried once over candidates in the preemptor's own ClusterQueue only, for `spec.preemption` and `PreemptionConfig` candidates alike.
  The retry is the same search from the start, in the same tier order.
  Selectors with a wider scope still contribute their candidates from that ClusterQueue; cross-ClusterQueue candidates are not retried, even from selectors without `fairSharing`.
  Currently, the fallback restricts only the `spec.preemption` candidates.
- `PrioritySortingWithinCohort`: Documented difference (`PreemptionConfig` victims always use the `ConfigurablePreemption` reason, so with the gate off they do not get the later queue-order timestamp that `spec.preemption` victims with the `InCohortReclaimWhileBorrowing` reason get and that `sinceQueueOrder` reads).

**Mixed cohorts:**
A cohort can mix `ClusterQueue`s using `spec.preemption` and `ClusterQueue`s using `PreemptionConfig` (for example, during migration).
Quota, DRS accounting, and admission order remain shared across the cohort.
To avoid cross-CQ preemption loops, use `fairSharing` selectors when global Fair Sharing is on, or strict lower-priority selectors when it is off.

#### Translating `spec.preemption` to `PreemptionConfig` (since v0.22)

Keeping the classical and Fair Sharing implementations next to the `PreemptionConfig` engine means maintaining two preemption mechanisms that can drift apart.
The `ConfigurablePreemptionsTranslateSpecPreemption` feature gate (Alpha, off by default, requires `ConfigurablePreemptions`) makes the `PreemptionConfig` engine the only one.
The scheduler translates each ClusterQueue's `spec.preemption`, together with the global Fair Sharing configuration, into a `PreemptionConfig` and evaluates that; the classical and Fair Sharing implementations are no longer used.
Every `spec.preemption` setting has a translation, listed in [SPEC_PREEMPTION_TRANSLATION.md](SPEC_PREEMPTION_TRANSLATION.md).

**Behavior when the gate is on:**

- **One engine, one config per ClusterQueue:** Each ClusterQueue preempts through exactly one config: the one generated from its `spec.preemption`, or the `PreemptionConfig` it references through the annotation.
  The two are mutually exclusive, so the steps in [Integration](#integration) no longer apply: there are no separate classical or Fair Sharing candidates, and nothing is appended after them.
  Wherever this KEP describes `PreemptionConfig` candidates running after `spec.preemption` candidates, it describes the behavior with the gate off.
- **Validation:** The `ClusterQueue` validating webhook rejects creating or updating a ClusterQueue that sets the annotation together with a `spec.preemption` policy other than `Never`.
  An omitted or empty `spec.preemption` is accepted, because every policy defaults to `Never`.
  A ClusterQueue that was stored with both before the gate was turned on becomes inactive, with a reason that names the conflict, until one of the two is removed.
  To keep a policy that was layered on `spec.preemption`, copy the generated rules from the mapping file into the referenced `PreemptionConfig` and set the `spec.preemption` policies to `Never`.
- **No API objects:** `spec.preemption` stays the source of truth for a ClusterQueue without the annotation.
  No `PreemptionConfig` object is created for the generated config.
- **Same reasons:** Victims selected through generated rules keep the preemption reason and message they get today (for example `InClusterQueue` or `InCohortReclamation`) instead of `ConfigurablePreemption`, so conditions, events, and metrics do not change.

**Where and when the translation runs:**

The generated config depends only on `spec.preemption`, the global `fairSharing` configuration, and feature gates.
The last two cannot change while Kueue is running, so the config only has to be rebuilt when `spec.preemption` changes:

- The scheduler cache translates `spec.preemption` when a ClusterQueue is added or updated, and keeps the result with the cached ClusterQueue.
- The snapshot of each scheduling cycle shares that result, so a preemption attempt neither translates anything nor reads a config through the API client.
- ClusterQueues with the same settings share one generated config, because the translation is a pure function of a few enum values.
- The generated config is logged when it is rebuilt, so that it can be inspected without an API object.

Creating `PreemptionConfig` objects, or translating on every preemption attempt, were considered and rejected; see [Where `spec.preemption` Is Translated](#where-specpreemption-is-translated).

**Differences from `spec.preemption`:**

A generated config behaves like any other `PreemptionConfig`, so the [known differences](#known-differences-from-specpreemption) apply, except for the preemption reason.
The mapping file lists the [differences specific to the translation](SPEC_PREEMPTION_TRANSLATION.md#differences-from-specpreemption), such as the fixed order of passes.
Each difference has to be closed or explicitly accepted before the gate graduates to Beta.

### Observability

Because configurable preemptions can be significantly more complex than the classical model, determining why a workload was preempted by inspecting the `ClusterQueue` resource alone may not be straightforward. To provide better visibility into preemption causes, eviction details will be recorded in the `Workload` status under `WorkloadSchedulingStatsEviction` and in the corresponding status conditions.

#### Eviction Statistics

In the eviction statistics (`WorkloadSchedulingStatsEviction`), `Reason` will be set to `Preempted` (consistent with the `WorkloadEvicted` condition and existing preemption mechanism), and `UnderlyingCause` will be populated with the name of the `PreemptionConfig` that caused it.

Each time a workload is preempted due to a particular `PreemptionConfig`, the `Count` for the corresponding `WorkloadSchedulingStatsEviction` entry will be incremented. Because a cluster is expected to have relatively few `PreemptionConfig` resources (typically <= 10), this will neither exhaust the eviction entries limit nor cause an excessive number of resource updates.

#### Conditions

When a workload is preempted by the configurable preemption mechanism, two conditions will be set, consistent with the existing preemption mechanism:

1. **Evicted**
   - `Reason` will be set to `Preempted` to preserve existing requeue logic and avoid breaking changes for clients that rely on this condition's `Reason`.

2. **Preempted**
   - `Reason` will be set to `ConfigurablePreemption` to indicate that the new mechanism triggered the preemption.

The `Message` for both conditions will be the same (following the existing preemptions pattern) and filled with the following information up to the maximum characters:

- preemptor workload reference,
- preemption config name, rule name, and selector indices which resulted in choosing this workload as a candidate.

Example message:
`Preempted by <preemptor> because of preemption config <preemptionConfig> rule <ruleName>/<selectorIndex>`

In case of multiple selectors which are triggered within one rule, they will be concatenated with ",".

Example message:
`Preempted by <preemptor> because of preemption config <preemptionConfig> rule <ruleName_1>/<selectorIndex_1>,<selectorIndex_2>,...,<selectorIndex_n>; <ruleName_2>/<selectorIndex_1>,<selectorIndex_2>,...,<selectorIndex_n>; ...`


### Test Plan

<!--
**Note:** *Not required until targeted at a release.*
The goal is to ensure that we don't accept enhancements with inadequate testing.

All code is expected to have adequate tests (eventually with coverage
expectations). Please adhere to the [Kubernetes testing guidelines][testing-guidelines]
when drafting this test plan.

[testing-guidelines]: https://git.k8s.io/community/contributors/devel/sig-testing/testing.md
-->

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Unit tests

1. Preemption Evaluator:
   - Uses only rules that are applicable according to the trigger.
   - Collects candidates from multiple rules and deduplicates.
   - Tests each candidate selector: `priority.maxValue` (with base and boosted priority), `excludeScope` (all scope pairs), `quota: Borrowing` (flat and hierarchical cohorts, per-resource check, queue dropping), `quota: BorrowingFromPreemptorSubtree` (a preemptor ancestor Cohort within nominal quota while the preemptor ClusterQueue borrows, and waking parked candidates after an eviction in the preemptor's subtree), `timeConstraints.sinceQueueOrder` (bounds and comparison against the preemptor, including after PodsReady-timeout and AdmissionCheck requeues), and `fairSharing` (both strategies, `AlmostLCA`, waking parked candidates after own-CQ eviction, and multiple `LessThanInitialShare` victims from one ClusterQueue).
   - Tests default Fair Sharing ordering: DRS path in flat and hierarchical cohorts, exact ties, mixed `fairSharing` and non-`fairSharing` selectors in one tier, and candidates outside the Cohort tree.
2. New preemptions are only considered when the feature gate is enabled.
3. New preemption candidates are appended after candidates from pre-existing preemption mechanisms (or run standalone when `spec.preemption` policies are `Never`), are ordered using the default preemption ordering rules (including Fair Sharing DRS ranking in tiers with a `fairSharing` selector), and never include workloads already selected by pre-existing preemption mechanisms.
4. Triggers are extended incrementally in tiers until workload is schedulable, first `Always` then `InsufficientQuota`, and finally `QuotaFeasibleAndInsufficientTopology`.
5. After backfilling, no victim is preempted if a remaining `fairSharing` victim fails its share check in the final state (for example, after an unneeded own-ClusterQueue victim is put back), and the search is retried over candidates in the preemptor's own ClusterQueue only when the fallback gate is on.
6. Admission webhooks (`PreemptionConfig` and `ClusterQueue`):
   - Reject invalid `excludeScope` / `scope` pairs, `quota` without a cross-ClusterQueue cohort scope, and `fairSharing` without `quota`.
   - Reject new or changed `fairSharing` selectors when global Fair Sharing is off, and allow updates that remove them or leave them unchanged.
   - Emit non-blocking warnings when global Fair Sharing is on, `spec.preemption` is `Never`, and no `fairSharing` selector is configured.
   - Skip `fairSharing` selectors and log a warning at runtime if global Fair Sharing is turned off later.
7. Isolated passes (`spec.passes`):
   - Passes run in order and the first one after which the workload fits and the pass-level constraints hold wins; a failed pass rolls back its simulated evictions before the next pass starts.
   - `preemptorBorrowing: Forbidden` fails a pass that leaves the preemptor ClusterQueue above its nominal quota, and `Allowed` does not.
   - Omitting `spec.passes` runs all rules in a single pass with `preemptorBorrowing: Allowed`.
   - Validation rejects `ruleNames` entries that do not exist in `spec.rules` or repeat within a pass, and duplicate pass names.
8. Translation of `spec.preemption` (`ConfigurablePreemptionsTranslateSpecPreemption`):
   - Table tests of the translation: every combination of `withinClusterQueue`, `reclaimWithinCohort`, `borrowWithinCohort` (policy and `maxPriorityThreshold`), and the supported global `preemptionStrategies` lists produces the config in the [mapping file](SPEC_PREEMPTION_TRANSLATION.md).
   - With the gate on, the `ClusterQueue` webhook rejects the annotation together with a `spec.preemption` policy other than `Never`, and a stored ClusterQueue that sets both is inactive.
   - The generated config is rebuilt when `spec.preemption` changes, is shared between ClusterQueues with the same settings, and is not rebuilt during a preemption attempt.
   - The existing classical, hierarchical, and Fair Sharing preemption test tables run a second time with the gate on.
     A case whose expected result changes because of a listed difference states that difference next to its expectation for the gate-on run, rather than being skipped.
   - Victims of generated rules keep today's preemption reasons.

The majority of the code will be in the `pkg/scheduler/preemption` package; configurable preemption logic lives in its `config` subpackage, with webhook validation in `pkg/webhooks`.

Small parts of the implementation like integration with the scheduler itself will be done in other packages and accompanied with appropriate unit tests.

#### Integration tests

1. New configurable preemptions are used when the `ConfigurablePreemptions` feature gate is enabled and a preemption config is specified for a ClusterQueue (old preemptions are covered by existing tests).
2. Pre-made config tests satisfying the main user stories — defrag, hero jobs, standalone Fair Sharing (`spec.preemption` policies set to `Never`), non-borrowing reclaim through an isolated pass with `preemptorBorrowing: Forbidden`, hierarchical subtree reclaim (`quota: BorrowingFromPreemptorSubtree`), and `LowerOrNewerEqualPriority` through `timeConstraints.sinceQueueOrder`.
3. Mixed-cohort integration tests with standard `spec.preemption` ClusterQueues and `PreemptionConfig` ClusterQueues sharing a cohort (both flat and hierarchical).
4. Admission webhook integration tests covering global Fair Sharing enabled vs. disabled.
5. Performance benchmark (`test/performance/scheduler/`): compare `PreemptionConfig` (DACG with `excludeScope`, `quota: Borrowing`, `fairSharing`, and DRS ordering) against `spec.preemption` (classical and Fair Sharing) on large flat and hierarchical cohorts, including cases where many candidates are parked, to ensure no significant latency or throughput regression.
6. The existing preemption and Fair Sharing integration suites run with `ConfigurablePreemptionsTranslateSpecPreemption` on.
   A ClusterQueue that sets both the annotation and a `spec.preemption` policy other than `Never` is rejected, or is inactive if it was stored before the gate was turned on.
7. The scheduler performance benchmark runs the same scenarios with `ConfigurablePreemptionsTranslateSpecPreemption` on and off, to compare the generated configs with the existing implementations.

#### e2e tests

1. Cluster admin can create a preemption config and use it to preempt workloads.
2. Batch users cannot modify the preemption config, but their workloads follow rules defined in configs attached to the CQ.
3. Different CQs can use different preemption configs.
4. Preexisting classical/fair sharing preemptions can be mixed with new preemption configs.
5. Fair Sharing preemption expressed via `PreemptionConfig` (with global Fair Sharing enabled).
6. With `ConfigurablePreemptionsTranslateSpecPreemption` on, a ClusterQueue that only sets `spec.preemption` preempts as before.

### Graduation Criteria

#### Alpha

- `PreemptionConfig` CRD is implemented with preemption rules.
- `ClusterQueue` references `PreemptionConfig` via the `kueue.x-k8s.io/preemption-config-name` annotation, without introducing a new field to `ClusterQueueSpec`.
- `ClusterQueue.spec.preemption` declarative defaulting (`+kubebuilder:default={}`) is preserved intact.
- Configurable preemption candidates (`PreemptionConfig`) are appended after the classical/fair sharing preemption candidates (`spec.preemption`), allowing users to use both or selectively stop candidates from either mechanism.
- Workloads can be preempted according to rules defined in the preemption config.
- Workloads that are preempted have the rule that triggered the preemption added in the eviction condition.
- Lazy defragmentation and Fair Sharing preemption use cases are covered by available configuration rules (with global Fair Sharing webhooks and scheduler performance benchmarks).
- Isolated preemption passes (`spec.passes`) and non-borrowing reclaim (`preemptorBorrowing`) are implemented.
- Hierarchical subtree reclaim (`quota: BorrowingFromPreemptorSubtree`) and the queue-order time constraint (`timeConstraints.sinceQueueOrder`) are implemented.
- `spec.preemption` can be translated to an in-memory `PreemptionConfig` behind the `ConfigurablePreemptionsTranslateSpecPreemption` feature gate (off by default).

#### Beta

- Feature parity: `PreemptionConfig` covers all existing classical and fair sharing preemption use cases (reclaim within cohort, within ClusterQueue, borrowing preemption, fair sharing), alongside defragmentation and hero jobs.
- Mutual exclusivity: `PreemptionConfig` and classical `preemption` become mutually exclusive; appending configurable candidates after classical/fair sharing candidates is replaced by exclusive strategy execution.
- API promotion: `PreemptionConfig` reference is promoted to a formal field in `ClusterQueueSpec`, and the Alpha annotation is deprecated and designated for removal.
- No significant performance regression for existing preemptions translated to new preemption configs.
- Remaining [Future Work](FUTURE_WORK.md) parity and backfilling fairness items required for full standalone replacement are addressed.
- With `ConfigurablePreemptionsTranslateSpecPreemption` on, the existing preemption tests pass, and each remaining [difference from `spec.preemption`](SPEC_PREEMPTION_TRANSLATION.md#differences-from-specpreemption) is closed or explicitly accepted.
- Public documentation explains configurable preemptions and documents the rules and triggers. Examples of recommended preemption configs are available for users. Common pitfalls are documented, and the documentation includes suitable warnings that this is an advanced topic and can lead to continuous preemptions if used inappropriately.

#### Stable

TBD

<!--

Clearly define what it means for the feature to be implemented and
considered stable.

If the feature you are introducing has high complexity, consider adding graduation
milestones with these graduation criteria:
- [Maturity levels (`alpha`, `beta`, `stable`)][maturity-levels]
- [Feature gate][feature gate] lifecycle
- [Deprecation policy][deprecation-policy]

[feature gate]: https://git.k8s.io/community/contributors/devel/sig-architecture/feature-gates.md
[maturity-levels]: https://git.k8s.io/community/contributors/devel/sig-architecture/api_changes.md#alpha-beta-and-stable-versions
[deprecation-policy]: https://kubernetes.io/docs/reference/using-api/deprecation-policy/
-->

## Implementation History

Proposed implementation approach:

**Step 1.** `PreemptionConfig` foundations and Defrag use case:

Implementation of the foundations of PreemptionConfig:

- candidate ordering reusing classical/fair sharing preemption ordering logic
- triggers
- configurable preemption candidates appended after the classical/fair sharing preemption candidates (deduplicated and ordered within each trigger tier)
- ClusterQueue integration via `kueue.x-k8s.io/preemption-config-name` annotation

Implementation of the following candidate selector fields and constraints to have an MVP of defrag:

- `NumericLabels` (`PreemptionConfigNumericLabelConstraint`)
- `Priority` (`PreemptionConfigPriorityConstraint`)
- `Scope` (`PreemptionConfigPreemptionQueueScope`)

Expose the implementation under feature gate "ConfigurablePreemptions", integration should not change in any way the existing preemption logic.

**Step 2.** Implement additional candidate selectors (priority class selectors, time-based execution and creation duration selectors).

**Step 3.** Add Fair Sharing and cohort borrowing in Alpha:
- Scope exclusion (`excludeScope`).
- Cohort borrowing filter (`quota: Borrowing`) refreshed per pick via DACG.
- Fair Sharing filter (`fairSharing`: `LessThanOrEqualToFinalShare` and `LessThanInitialShare`).
- Fair Sharing DRS ordering in the default candidate order (via DACG).
- Admission webhooks (`PreemptionConfig` and `ClusterQueue`) for selector cross-field validation, global Fair Sharing checks, and runtime skip-with-warning fallback.
- Verification of `fairSharing` victims after backfilling; when it fails, no victim is preempted.
- Isolated preemption passes (`spec.passes`) and non-borrowing reclaim (`preemptorBorrowing: Forbidden`).
- Hierarchical subtree reclaim (`quota: BorrowingFromPreemptorSubtree`).
- Queue-order time constraint (`timeConstraints.sinceQueueOrder`).
- Absolute priority bound for candidates (`priority.maxValue`).
- Translation of `spec.preemption` to an in-memory `PreemptionConfig` behind the `ConfigurablePreemptionsTranslateSpecPreemption` feature gate.
- Performance benchmark comparing `PreemptionConfig` against `spec.preemption` Fair Sharing preemption.

**Step 4.** Finish remaining classical and Fair Sharing parity items (tracked in [Future Work](FUTURE_WORK.md)), enforce mutual exclusivity between strategies, introduce a formal API field on `ClusterQueueSpec` for Beta, and deprecate/retire the Alpha annotation.

**Step 5.** Implement deferred extensions such as custom candidate ordering and minimum trigger duration (tracked in [Future Work](FUTURE_WORK.md)).

<!--
Major milestones in the lifecycle of a KEP should be tracked in this section.
Major milestones might include:
- the `Summary` and `Motivation` sections being merged, signaling SIG acceptance
- the `Proposal` section being merged, signaling agreement on a proposed design
- the date implementation started
- the first Kubernetes release where an initial version of the KEP was available
- the version of Kubernetes where the KEP graduated to general availability
- when the KEP was retired or superseded
-->

## Drawbacks

**Complexity of the solution.**

As proposed configurations are targeting various use cases, the API and the implementation will be much more complex than just adding simple fields targeting specific use cases, e.g. "canPreemptAll". However, providing a single centrally designed and consistent API will make the implementation and configuration more flexible, composable, and easier to maintain than creating multiple specialized solutions.

<!--
Why should this KEP _not_ be implemented?
-->

## Alternatives

1. Periodic defragmentation process that moves workloads to make larger topological domains available.
   Ruled out because:
   - It will not satisfy other user needs like hero jobs and SLA-aware preemptions.
   - It can lead to unnecessary preemptions and therefore wasted cluster resources if the defragmentation process "moves" the workload to a more suitable spot, but a workload in need of the freed topology domain does not arrive before the workload finishes.

2. Uber ClusterQueues as a separate CRD with elevated permissions to preempt any workload and without quota limits.
   Ruled out because:
   - It would bring excessive complexity to the system and would not fulfill other user needs.
   - It would be harder to maintain as it would require "dual" handling of Kueue preemption and quota computation logic.
   - Depending on the exact API, it can be harder for users to migrate to, as they probably already have some form of "uber" ClusterQueues if they really need them.

3. Additional preemption related fields in **ClusterQueueSpec** like selector of queues from which it can preempt, preempted workload execution duration, etc.
   Ruled out because:
   - It will lead to inconsistencies between ClusterQueues.
   - It will make preemption rules maintenance harder.
   - It will not allow defining fine-grained global preemption limits.

4. Consolidation of **PreemptionConfig** and **PreemptionLimit** ([KEP-16925](/keps/16925-preemption-limits/README.md)) into a single CRD.
   Ruled out because:
   - It will not allow limiting preemptions globally across ClusterQueues.
   - It will make configurations like "this ClusterQueue should never be preempted" unintuitive.
   - It will make limits across different configs harder to maintain or infeasible at all.

5. Adding a `preemptionConfigName` field to `ClusterQueueSpec` in Alpha and requiring `spec.preemption: null` (or merged semantics).
   Ruled out because:
   - `ClusterQueue.spec.preemption` has declarative defaulting (`+kubebuilder:default={}`). Setting it to `null` or altering declarative defaulting in a mutating webhook is a breaking change for existing clients and manifests.
   - If a formal field `spec.preemptionConfigName` were added in Alpha with merged behavior alongside `spec.preemption`, changing it to mutually exclusive in Beta would be a breaking change to the field's semantics.
   - Using an annotation (`kueue.x-k8s.io/preemption-config-name`) avoids creating a premature field contract while allowing configurable preemption candidates to be appended after the classical/fair sharing preemption candidates for Alpha. When `PreemptionConfig` reaches full feature parity in Beta, both strategies can be made mutually exclusive via a formal API field without breaking backward compatibility.

### Priority Class Selectors

Instead of matching `Workload.spec.priorityClassRef` directly via `PreemptionConfigPriorityClassSelector` (`sourceRef` and `nameExpressions` with `In` and `NotIn` operators) as a sibling field to `priority`, the following alternatives were considered for filtering workloads by priority tier:

1. **Workload `labelSelector` (Alpha Workaround)**:
   Filtering candidates via `labelSelector` matching `kueue.x-k8s.io/priority-class`.
   - _Drawbacks_:
     - Creates **two sources of truth** and data duplication, since `Workload.spec.priorityClassRef` already authoritatively stores the priority class.
     - Requires configuring `managedJobs.labelKeysToCopy` to propagate the label from jobs to workloads.
     - Supports only `WorkloadPriorityClass` (Pod `PriorityClass` is ignored unless custom labels are injected).
   - _Advantages_:
     - Can be fully set up on the user side without any code changes in OSS Kueue.

2. **Absolute Priority Value Bounds (`minValue` / `maxValue`)**:
   Adding absolute integer thresholds (e.g. `maxValue: 1000` or `minValue: 0`) to `PreemptionConfigPriorityConstraint`.
   - _Drawbacks_:
     - Hardcodes numeric values into cluster policies rather than semantic names. Policies break when integer mappings change or vary between environments.
     - Cannot distinguish distinct priority classes that share identical integer values.
   - _Advantages_:
     - Can easily take into account boosted values.
     - Can cover many priority classes at once without referencing them all by name.

   An absolute upper bound, `priority.maxValue`, was nevertheless added in v0.22 for a different need: expressing `borrowWithinCohort.maxPriorityThreshold` when `spec.preemption` is translated (see [Translating `spec.preemption` to `PreemptionConfig`](#translating-specpreemption-to-preemptionconfig-since-v022)).
   Priority class names stay the recommended way to select priority tiers.

3. **Priority class `labelSelector`**:
   Filtering candidates by matching labels defined on `PriorityClass` or `WorkloadPriorityClass` resources via a `metav1.LabelSelector`.
   - _Drawbacks_:
     - **Semantics spanning two different resource types**: Priority in Kueue can originate from either Kubernetes core `PriorityClass` (`scheduling.k8s.io/v1`) or Kueue's `WorkloadPriorityClass` (`kueue.x-k8s.io/v1beta2`). Evaluating label selectors across two distinct resource types introduces semantic ambiguity and operational inconsistency, as administrators would need to manage and align label schemes across separate kinds with different lifecycles and scopes.
     - **Increased API and configuration complexity**: Requires administrators to manage labels across priority class objects and configure full `LabelSelector` schemas rather than simply referencing priority class names. Directly matching `spec.priorityClassRef` via `sourceRef` and `nameExpressions` is significantly simpler, more intuitive, and covers almost all practical use cases without added indirection.
   - _Advantages_:
     - Can cover many priority classes at once through labels.
     - Reusing existing well known LabelSelector semantic.

4. **Inlining `matchNames` / `notMatchNames` into `PreemptionConfigPriorityConstraint`**:
   Embedding `matchNames` and `notMatchNames` directly inside `priority` (`PreemptionConfigPriorityConstraint`).
   - _Drawbacks_:
     - Forces `mode` and `comparison` on `PreemptionConfigPriorityConstraint` to become optional pointers guarded by a CEL validation rule (`has(self.mode) == has(self.comparison)`).
     - Diverges from `Workload.spec` (where `priority` and `priorityClassRef` are sibling fields) and from standard Kubernetes selector conventions (`nameExpressions` with `In` / `NotIn` operators rather than bespoke `notMatchNames` fields).
   - _Advantages_:
     - Slightly flatter YAML when specifying both relative priority comparison and priority class name filtering on the same candidate selector.

### Scope Exclusion (`excludeScope`)

Other ways to exclude the preemptor's own ClusterQueue (or narrower scopes) were considered:

1. **Dedicated `OtherClusterQueues*` enum values** (such as `OtherClusterQueuesInParentCohort`, `OtherClusterQueuesInCohortTree`, `OtherClusterQueues`):
   - _Drawbacks_: Multiplies enum values and still cannot express `WithinLocalQueue` or `WithinParentCohort` exclusions without adding even more.
   - _Advantages_: No cross-field validation between `scope` and `excludeScope`.
2. **Using `clusterQueueSelector` (`NotIn`) on ClusterQueue labels**:
   - _Drawbacks_: Hardcoded label values stop one `PreemptionConfig` from being shared across ClusterQueues, cannot be validated statically for `quota`/`fairSharing`, and cannot express relative `WithinParentCohort` or `WithinLocalQueue` exclusions.
   - _Advantages_: No new API field.

### Splitting `quota` and `fairSharing`

We considered one combined `quota` enum holding both borrowing values and DRS strategies (such as `DRSLessThanOrEqualToFinalShare` and `DRSLessThanInitialShare`):
- _Drawbacks_: Mixes borrowing state with Fair Sharing strategies, breaks consistency with Kueue's existing `PreemptionStrategy` names, and creates an enum explosion if new borrowing modes are added later.
- _Advantages_: One field in YAML instead of two.

### Global Fair Sharing Interaction

We considered **implicit inheritance**: automatically appending rules from global `fairSharing.preemptionStrategies` when a `PreemptionConfig` has no `fairSharing` selectors in a Fair Sharing cluster:
- _Drawbacks_: Adds hidden behavior, makes it impossible to opt a ClusterQueue out of Fair Sharing preemption, and conflicts with `PreemptionConfig` being the single source of truth in Beta.
- _Advantages_: Less risk of turning off Fair Sharing preemption by mistake during migration (addressed instead by the webhook warning).

### Where `spec.preemption` Is Translated

For the `ConfigurablePreemptionsTranslateSpecPreemption` gate, the scheduler cache translates `spec.preemption` in memory when a ClusterQueue changes.
Two other places were considered:

1. **Creating a `PreemptionConfig` object for each ClusterQueue**, kept in sync with `spec.preemption` by a controller:
   - _Drawbacks_:
     - Between a `spec.preemption` update and the controller's reconcile, the scheduler would preempt with a stale or missing config.
     - Generated objects need an owner, protection from manual edits, names that cannot collide with user configs, and cleanup when the ClusterQueue is deleted or the gate is turned off.
     - The global Fair Sharing configuration and feature gates are inputs too and are not API objects, so the objects would have to be rebuilt on every restart.
     - The ClusterQueue would have to reference the generated object, so the controller would have to write the annotation on an object owned by the admin.
     - Every `spec.preemption` change costs extra API writes.
   - _Advantages_: The generated config is visible with `kubectl`.
2. **Translating on every preemption attempt**:
   - _Drawbacks_: Repeats the same work for every pending workload in every scheduling cycle, although the result changes only when `spec.preemption` does.
   - _Advantages_: No cached state to keep in sync.

## Future Work Ideas

Future work ideas are described in distinct [Future Work](FUTURE_WORK.md) document.