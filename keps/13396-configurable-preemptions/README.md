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
      - [Protecting hero workloads from built-in cohort reclaim (since v0.22)](#protecting-hero-workloads-from-built-in-cohort-reclaim-since-v022)
    - [Story 3 - Business driven preemption rules](#story-3---business-driven-preemption-rules)
      - [Support declarative priority class selection (since v0.21)](#support-declarative-priority-class-selection-since-v021)
    - [Story 4 - Priority threshold for reclaim within Cohort (since v0.22)](#story-4---priority-threshold-for-reclaim-within-cohort-since-v022)
  - [Notes](#notes)
  - [Constraints](#constraints)
  - [Caveats](#caveats)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [Cascading preemptions due to misconfiguration](#cascading-preemptions-due-to-misconfiguration)
    - [Admins may write BuiltIn rules that reclaim differently from <code>spec.preemption</code>](#admins-may-write-builtin-rules-that-reclaim-differently-from-specpreemption)
    - [Performance degradation](#performance-degradation)
    - [Security considerations](#security-considerations)
- [Design Details](#design-details)
  - [Proposed API PreemptionConfig](#proposed-api-preemptionconfig)
    - [Default Candidate Ordering](#default-candidate-ordering)
    - [Built-in Algorithm Rules (<code>algorithm: BuiltIn</code>) (since v0.22)](#built-in-algorithm-rules-algorithm-builtin-since-v022)
    - [Quota Selectors (<code>quota</code>) (since v0.22)](#quota-selectors-quota-since-v022)
    - [Isolated Preemption Passes (<code>spec.passes</code>) and Non-Borrowing Reclaim (since v0.22)](#isolated-preemption-passes-specpasses-and-non-borrowing-reclaim-since-v022)
    - [Known Differences from <code>spec.preemption</code>](#known-differences-from-specpreemption)
    - [Workload Requeuing When No Candidates Are Available](#workload-requeuing-when-no-candidates-are-available)
  - [Integration](#integration)
    - [Interaction with Global Fair Sharing Configuration and Admission Webhooks (since v0.22)](#interaction-with-global-fair-sharing-configuration-and-admission-webhooks-since-v022)
    - [Expressing <code>spec.preemption</code> in a <code>PreemptionConfig</code> (since v0.22)](#expressing-specpreemption-in-a-preemptionconfig-since-v022)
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
  - [Reusing the Built-in Algorithms](#reusing-the-built-in-algorithms)
  - [Passes and Quota Conditions](#passes-and-quota-conditions)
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
It enables declarative preemption policies for scenarios unsupported by existing heuristics, including topology defragmentation, mission-critical "hero" workloads, business SLA constraints, and classical or Fair Sharing preemption narrowed and composed with custom rules.
With `PreemptionConfig`, administrators define preemption triggers, candidate selection criteria (such as priority, queue and cohort scope, labels, time constraints, and cohort borrowing), and isolated preemption passes that roll back when pass-level constraints are not met, achieving feature parity with `ClusterQueue.spec.preemption`.
Custom candidate ordering remains in [Future Work](FUTURE_WORK.md).
In Alpha, a `ClusterQueue` references a `PreemptionConfig` via an annotation while preserving `spec.preemption` compatibility, transitioning to a mutually exclusive formal API field in Beta+.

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
- protecting workloads from cohort reclaim without making reclaim priority based [#20754](https://github.com/kubernetes-sigs/kueue/issues/20754)
- Fair Sharing admission ordering with nominal-quota reclaim only [#17630](https://github.com/kubernetes-sigs/kueue/issues/17630)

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

In Alpha, configurable preemption candidates are appended after the classical/fair sharing preemption candidates (see [Integration](#integration)); with `spec.preemption` policies set to `Never`, the `PreemptionConfig` runs on its own.
Rules with `algorithm: BuiltIn` send their candidates through the existing classical or Fair Sharing algorithm, which keeps its ordering and checks, while the selectors narrow whom it may preempt.
Rules can be grouped into isolated passes (`spec.passes`), and a pass can forbid the preemptor ClusterQueue from borrowing (`preemptorBorrowing: Forbidden`).
Custom candidate ordering and other extensions are deferred to [Future Work](FUTURE_WORK.md).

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
   - **Standalone configs**: A `PreemptionConfig` with BuiltIn rules or passes is the whole preemption policy of a ClusterQueue that references it.
     Kueue does not change `spec.preemption`: the admin sets its policies to `Never`, and the webhook rejects the ClusterQueue otherwise (see [Integration](#integration)).

2. **Beta+: Mutual Exclusivity & Feature Parity via Formal API Field**
   - In Beta+, `PreemptionConfig` and classical/fair sharing preemption will become **mutually exclusive**, with `PreemptionConfig` providing full **feature parity** with classical/fair sharing preemption (including borrowing reclaim, within-ClusterQueue preemption, and fair sharing) through [BuiltIn rules](#built-in-algorithm-rules-algorithm-builtin-since-v022).
   - Because `PreemptionConfig` will have full feature parity, running or merging both strategies will no longer be necessary.
   - A formal field will be introduced on `ClusterQueueSpec` (or within a unified preemption configuration section) with validation enforcing that only one strategy is active.
   - The annotation will be deprecated and removed.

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

##### Protecting hero workloads from built-in cohort reclaim (since v0.22)

When other ClusterQueues in the cohort use `reclaimWithinCohort: Any`, they would otherwise reclaim lent nominal quota back from a running hero workload regardless of priority, causing a reclaim loop ([Issue #20754](https://github.com/kubernetes-sigs/kueue/issues/20754)).

Starting in v0.22, those ClusterQueues can set their `spec.preemption` policies to `Never` and move cohort reclaim into a `PreemptionConfig` using `algorithm: "BuiltIn"` with `clusterQueueSelector` (or workload `labelSelector`) to exclude the hero job's ClusterQueue without making reclaim priority-based:

```yaml
spec:
  rules:
    - name: reclaim
      algorithm: "BuiltIn"
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - scope: "WithinCohortTree"
          excludeScope: "WithinClusterQueue"
          quota: "BorrowingFromSharedCohort"
          clusterQueueSelector:
            matchExpressions:
              - key: "example.com/role"
                operator: "NotIn"
                values:
                  - "hero"
    - name: hierarchical-reclaim
      algorithm: "BuiltIn"
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - scope: "WithinCohortTree"
          excludeScope: "WithinClusterQueue"
          quota: "BorrowingFromPreemptorSubtree"
          clusterQueueSelector:
            matchExpressions:
              - key: "example.com/role"
                operator: "NotIn"
                values:
                  - "hero"
  passes:
    - name: borrowing
      preemptorBorrowing: "Allowed"
      ruleNames: ["hierarchical-reclaim"]
    - name: non-borrowing
      preemptorBorrowing: "Forbidden"
      ruleNames: ["reclaim", "hierarchical-reclaim"]
```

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

3. **Minimal execution duration before preemption ([Issue #9596](https://github.com/kubernetes-sigs/kueue/issues/9596) and [Issue #9876](https://github.com/kubernetes-sigs/kueue/issues/9876)):**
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

4. **SLA protection based on workload creation time:**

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

5. **Use boosted priority comparison only within the same ClusterQueue** ([Issue #13414](https://github.com/kubernetes-sigs/kueue/issues/13414))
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

#### Story 4 - Priority threshold for reclaim within Cohort (since v0.22)

An admin wants to reclaim borrowed capacity within the cohort using Kueue's built-in classical preemption, but only from workloads belonging to specific lower-priority classes ([Issue #12046](https://github.com/kubernetes-sigs/kueue/issues/12046)).
`spec.preemption` has no selectors to narrow `reclaimWithinCohort` by priority class.

With `spec.preemption` policies set to `Never`, `BuiltIn` rules run the built-in preemption algorithm while `excludeScope`, `quota`, and `priorityClassSelector` narrow their candidates to borrowing workloads in other ClusterQueues matching the selected priority class, grouped into borrowing and non-borrowing passes:

```yaml
spec:
  rules:
    - name: reclaim-cohort-quota-from-low-priority
      algorithm: "BuiltIn"
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - scope: "WithinCohortTree"
          excludeScope: "WithinClusterQueue"
          quota: "BorrowingFromSharedCohort"
          priorityClassSelector:
            nameExpressions:
              - operator: In
                values:
                  - "batch-low"
    - name: hierarchical-reclaim-from-low-priority
      algorithm: "BuiltIn"
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - scope: "WithinCohortTree"
          excludeScope: "WithinClusterQueue"
          quota: "BorrowingFromPreemptorSubtree"
          priorityClassSelector:
            nameExpressions:
              - operator: In
                values:
                  - "batch-low"
  passes:
    - name: borrowing
      preemptorBorrowing: "Allowed"
      ruleNames: ["hierarchical-reclaim-from-low-priority"]
    - name: non-borrowing
      preemptorBorrowing: "Forbidden"
      ruleNames: ["reclaim-cohort-quota-from-low-priority", "hierarchical-reclaim-from-low-priority"]
```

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

#### Admins may write BuiltIn rules that reclaim differently from `spec.preemption`

A config with BuiltIn rules must list every part of the policy it replaces.
If it leaves out the hierarchical reclaim rule or the classical passes, it reclaims less, or in another order, than the `spec.preemption` it was meant to match.
Kueue intentionally does not reject such configs, including ones that can loop (for example, a `quota: BorrowingFromSharedCohort` selector without `priority.comparison: LessThan` in a pass with `preemptorBorrowing: Allowed` lets two borrowing ClusterQueues preempt each other), because stricter validation would narrow the ability to express more advanced rules with the `BuiltIn` algorithm.
Similarly, `spec.preemption` already allows preemption loops when `Any` is used (see [Caveats](#caveats)).

Mitigation: [SPEC_PREEMPTION_TRANSLATION.md](SPEC_PREEMPTION_TRANSLATION.md) gives the rules and passes for every `spec.preemption` setting.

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
  // The first pass after which the workload fits and the pass-level constraints are satisfied is used as the preemption plan for later admission.
  // If the preemptions collected during a pass cannot satisfy the pass-level constraints, or
  // the workload cannot fit after them, the next pass is evaluated on the fresh cluster state
  // (without the preemptions of previous passes).
  // When omitted, a single default pass runs all Rules with preemptorBorrowing: Allowed.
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
  // beyond its nominal quota in the final post-preemption state.
  // - Allowed (default): the pass succeeds once the workload fits in the cohort quota, even if
  //   the preemptor ClusterQueue borrows beyond its nominal quota.
  // - Forbidden: the pass succeeds only if the preemptor ClusterQueue's final usage (with
  //   the preemptor workload) fits within its own nominal quota on all requested resources.
  //   The quota of its Cohorts is not checked.
  //
  // +optional
  // +kubebuilder:default=Allowed
  PreemptorBorrowing *PreemptorBorrowingPolicy `json:"preemptorBorrowing,omitempty"`
}

// PreemptorBorrowingPolicy specifies whether the preemptor ClusterQueue may borrow
// beyond its nominal quota in the final post-preemption state of a pass.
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

// PreemptionAlgorithm selects the algorithm that searches the candidates of a rule.
//
// +enum
// +kubebuilder:validation:Enum=BuiltIn;Configurable
type PreemptionAlgorithm string

const (
  // PreemptionAlgorithmBuiltIn first filters candidates via candidateSelectors, then uses
  // the built-in classical or Fair Sharing preemption algorithm to further narrow them down
  // and order them, preserving that algorithm's candidate order, Fair Sharing checks, and
  // preemption reasons. Fair Sharing is used when global Fair Sharing is enabled.
  PreemptionAlgorithmBuiltIn PreemptionAlgorithm = "BuiltIn"

  // PreemptionAlgorithmConfigurable evaluates candidates according to the candidateSelectors
  // of this rule only, and orders candidates using the default ordering for each trigger tier
  // separately. Dynamic selectors (such as quota) are re-evaluated after each picked
  // preemption candidate so that all subsequent candidates are still valid.
  PreemptionAlgorithmConfigurable PreemptionAlgorithm = "Configurable"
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

  // algorithm selects how the candidates of this rule are searched.
  // - Configurable (default): evaluates candidates according to the candidateSelectors of
  //   this rule only, and orders candidates using the default ordering for each trigger tier
  //   separately. Dynamic selectors (such as quota) are re-evaluated after each picked
  //   preemption candidate so that all subsequent candidates are still valid.
  // - BuiltIn: first filters candidates via candidateSelectors, then uses the built-in
  //   classical or Fair Sharing preemption algorithm to further narrow them down and order
  //   them, preserving that algorithm's candidate order, Fair Sharing checks, and preemption
  //   reasons. Fair Sharing is used when global Fair Sharing is enabled.
  //
  // +optional
  // +kubebuilder:default=Configurable
  Algorithm PreemptionAlgorithm `json:"algorithm,omitempty"`

  // PreemptorSelector is a label selector indicating which workloads can trigger preemptions
  // using this rule. Defaults to an empty selector, which accepts all workloads.
  //
  // +kubebuilder:default={}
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
BuiltIn rules follow the same tiers, and no tier mixes BuiltIn and Configurable rules.
If multiple trigger tiers contain BuiltIn rules, the built-in algorithm runs separately for each such tier to select candidates (see [Built-in Algorithm Rules](#built-in-algorithm-rules-algorithm-builtin-since-v022)).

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
// Cross-field constraints on excludeScope and quota are enforced by the PreemptionConfig validating webhook.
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
  // Defaults to an empty selector, which accepts all ClusterQueues.
  //
  // +kubebuilder:default={}
  // +optional
  ClusterQueueSelector *metav1.LabelSelector `json:"clusterQueueSelector,omitempty"`

  // labelSelector defines label selector constraints on candidate Workloads.
  // Defaults to an empty selector, which accepts all Workloads.
  //
  // +kubebuilder:default={}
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
  // Required in the selectors of a BuiltIn rule that reach other ClusterQueues.
  // If not specified, no borrowing constraints are enforced on the candidate set.
  //
  // +optional
  Quota *PreemptionConfigQuotaConstraint `json:"quota,omitempty"`
}

// PreemptionConfigQuotaConstraint filters preemption candidates in other ClusterQueues by the
// quota they use.
// A ClusterQueue or Cohort borrows a resource when it uses more of it than its nominal quota.
// Possible values:
// - "BorrowingFromSharedCohort": the candidate uses a resource that the preemptor needs, and
//   its ClusterQueue (along with every Cohort between it and the Cohort it shares with the
//   preemptor) is borrowing that resource from that shared Cohort.
// - "BorrowingFromPreemptorSubtree": the candidate uses a needed resource that its ClusterQueue
//   (along with every Cohort between it and the Cohort it shares with the preemptor) borrows
//   from that shared Cohort, and the cohort hierarchy gives the preemptor a stronger claim to
//   that quota.
//   The preemptor workload fits within the nominal quota of the preemptor's ClusterQueue, or of
//   one of the preemptor's Cohorts that the candidate is not part of.
//   This selector matches even if the preemptor's ClusterQueue would exceed its own nominal
//   quota; whether the candidate can actually be preempted when the preemptor's ClusterQueue
//   borrows depends on the rest of the configuration (such as pass-level preemptorBorrowing
//   and other selectors). This is the same mechanism used by `reclaimWithinCohort`, known as
//   hierarchical reclaim.
//
// +enum
// +kubebuilder:validation:Enum=BorrowingFromSharedCohort;BorrowingFromPreemptorSubtree
type PreemptionConfigQuotaConstraint string

const (
  // PreemptionConfigQuotaBorrowingFromSharedCohort selects candidates that use a needed
  // resource their ClusterQueue borrows from a Cohort shared with the preemptor.
  PreemptionConfigQuotaBorrowingFromSharedCohort PreemptionConfigQuotaConstraint = "BorrowingFromSharedCohort"

  // PreemptionConfigQuotaBorrowingFromPreemptorSubtree selects candidates that use a needed
  // resource their ClusterQueue borrows from a Cohort shared with the preemptor, when the
  // preemptor workload fits within the nominal quota of the preemptor's ClusterQueue or of
  // one of its Cohorts that the candidate is not part of.
  PreemptionConfigQuotaBorrowingFromPreemptorSubtree PreemptionConfigQuotaConstraint = "BorrowingFromPreemptorSubtree"
)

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
  // their queue-order timestamp, which Kueue uses to order workloads of equal priority in a queue.
  // That timestamp is the creation time, with one exception: a workload that was evicted by a
  // PodsReady timeout (unless requeuingStrategy.timestamp is Creation) or by an AdmissionCheck
  // uses the time of that eviction until it has quota again.
  // Preemption and deactivation do not change it.
  // Workloads not matching these requirements will not be considered as preemption candidates.
  // If not specified, no queue-order requirements are enforced.
  // For example, comparison: LessThan selects candidates that are newer in the queue than the
  // preemptor, as withinClusterQueue: LowerOrNewerEqualPriority does for equal priority.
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
  // To select candidates by priority class, prefer priorityClassSelector, which usually matches
  // business needs better than a numeric bound.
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

`sinceQueueOrder` (since v0.22) expresses `withinClusterQueue: LowerOrNewerEqualPriority`, which compares queue-order timestamps rather than creation timestamps.
[SPEC_PREEMPTION_TRANSLATION.md](SPEC_PREEMPTION_TRANSLATION.md#selectors) shows how `LowerOrNewerEqualPriority` can be translated into selectors with priority and time constraints.
It only filters candidates; ordering them by queue-order timestamp remains in [Future Work](FUTURE_WORK.md#configurable-candidate-ordering).

`priority.maxValue` (since v0.22) expresses `borrowWithinCohort.maxPriorityThreshold`.
It is also useful when dynamic priority boosting alters effective priorities at runtime, making a numeric threshold impossible to express with static priority classes alone.

#### Default Candidate Ordering

By default, candidates of Configurable rules are ordered by Kueue's standard rules (from [`pkg/scheduler/preemption/policy/ordering.go`](https://github.com/kubernetes-sigs/kueue/blob/9cd85c5202d546242fae49c50ac4ddbedac4259c/pkg/scheduler/preemption/policy/ordering.go#L35-L42)):

0. Workloads already marked for preemption first.
1. Workloads from other ClusterQueues before the preemptor's own ClusterQueue.
2. (AdmissionFairSharing only) Higher LocalQueue fair sharing usage first.
3. Lower effective priority first.
4. More recently admitted workloads first.
5. Workload UID (for a deterministic order).

Candidates of BuiltIn rules keep the order of the built-in algorithm (see [Built-in Algorithm Rules](#built-in-algorithm-rules-algorithm-builtin-since-v022)).

Custom candidate ordering is in [Future Work](FUTURE_WORK.md#configurable-candidate-ordering).

#### Built-in Algorithm Rules (`algorithm: BuiltIn`) (since v0.22)

Rules with `algorithm: BuiltIn` give `PreemptionConfig` feature parity with `ClusterQueue.spec.preemption` by reusing Kueue's existing preemption algorithms—classical preemption, or Fair Sharing preemption when global Fair Sharing is enabled—on candidates pre-filtered by `candidateSelectors`.
Both `BuiltIn` and `Configurable` rules are evaluated by [trigger tier](#proposed-api-preemptionconfig): for `Configurable` rules (the default), each tier's matching candidates are ordered with the [default candidate ordering](#default-candidate-ordering), whereas for `BuiltIn` rules, each tier's matching candidates are passed through the built-in algorithm.

Within a `BuiltIn` tier, evaluation proceeds in two steps:

1. **Filter candidates:** Only workloads matching the tier's `candidateSelectors` are passed to the built-in algorithm.
2. **Run the built-in algorithm:** The algorithm then narrows, orders, and selects victims just as it does for `spec.preemption`, preserving its candidate order, Fair Sharing strategies and verification, partial preemption, and preemption reasons (such as `InClusterQueue` or `InCohortReclamation`).

After each candidate is picked, only properties updated by the built-in algorithm itself are recomputed: DRS-related properties and per-resource borrowing from a shared ancestor Cohort under Fair Sharing preemption, and borrowing state under classical preemption.
Other selector conditions—including the preemptor-side subtree nominal check of `quota: BorrowingFromPreemptorSubtree`—are evaluated before the search and are not re-evaluated after each candidate pick.

**Trigger tiers and passes:**

- **One algorithm per tier:** Within each pass, all rules in a given trigger tier (`Always`, `InsufficientQuota`, or `QuotaFeasibleAndInsufficientTopology`) must use the same algorithm (`BuiltIn` or `Configurable`) so the two candidate orders are never merged (see [Integration](#integration)).
  A tier with `BuiltIn` rules can come before or after a tier with `Configurable` rules.
- **Multiple tiers:** A `BuiltIn` rule can use any trigger, and the built-in algorithm runs once per tier that has `BuiltIn` rules, keeping the normal tier order and activation conditions.
  Candidates selected in earlier tiers remain removed from the scheduling snapshot to simulate their eviction.
  Backfilling and Fair Sharing verification of final targets run once over the victims selected across all tiers.
- **Passes:** With classical preemption, `spec.preemption` may run up to two attempts (with and without borrowing); in a `PreemptionConfig`, [`spec.passes`](#isolated-preemption-passes-specpasses-and-non-borrowing-reclaim-since-v022) determines the number of passes, where each pass corresponds to one classical attempt and `preemptorBorrowing` controls whether the preemptor ClusterQueue may borrow.
  With Fair Sharing, each pass runs one Fair Sharing search with the global `preemptionStrategies`, and `preemptorBorrowing` likewise controls whether the preemptor ClusterQueue may borrow in the final state.

**Mapping from `spec.preemption`:**

- Selectors with `scope: WithinLocalQueue` or `scope: WithinClusterQueue` cover `withinClusterQueue`.
- Selectors with a cohort scope, `excludeScope`, and `quota` cover `reclaimWithinCohort` and `borrowWithinCohort` (see [Quota Selectors](#quota-selectors-quota-since-v022)).

See [Expressing `spec.preemption` in a `PreemptionConfig`](#expressing-specpreemption-in-a-preemptionconfig-since-v022) for the complete mapping of every `spec.preemption` setting.

**Differences between `Configurable` and `BuiltIn` rules:**

- **Preemption reason:** Victims of `Configurable` rules get `ConfigurablePreemption` (with the config name in `Evicted.underlyingCause`), whereas victims of `BuiltIn` rules keep the reasons of `spec.preemption`.
- **Partial preemption:** Victims of `Configurable` rules are always evicted whole; `PartialPreemption` does not shrink them (see [KEP-975](../975-partial-preemption/README.md)).
- **Per-resource borrowing (classical `BuiltIn` only):** For `Configurable` rules (and `BuiltIn` rules under global Fair Sharing), `quota: BorrowingFromSharedCohort` requires a single needed resource that is simultaneously used by the candidate workload and borrowed by its ClusterQueue and every intermediate Cohort below the shared ancestor Cohort.
  A `BuiltIn` rule under classical preemption preserves classical preemption's looser check: it only verifies that the candidate uses *some* needed resource and that its ClusterQueue and each intermediate Cohort below the shared ancestor Cohort borrow *some* needed resource (not necessarily the same one).
- **Queue-order timestamp:** With `PrioritySortingWithinCohort` disabled, Kueue bumps the queue-order timestamp of `InCohortReclaimWhileBorrowing` victims to keep them behind the preemptor (also affecting `sinceQueueOrder`); `Configurable` victims use reason `ConfigurablePreemption`, so they do not get this bump.

#### Quota Selectors (`quota`) (since v0.22)

The `quota` selector filters preemption candidates in other ClusterQueues based on whether they are using borrowed quota in the cohort hierarchy.

**Key terms:**

- **Borrowing:** A ClusterQueue or Cohort is borrowing a resource when its usage exceeds its nominal quota.
- **Needed resource:** A resource the preemptor workload cannot obtain without preemption.
  When quota is sufficient and only topology placement fails, every resource requested by the unplaceable PodSet counts as needed (for example, if a Pod requests TPUs, CPU, and memory, a workload using only CPU or memory of those flavors can also be a candidate—matching classical and Fair Sharing preemption today).
- **Lowest Common Ancestor (LCA):** The nearest Cohort that contains both the preemptor's and the candidate's ClusterQueue.
- **Preemptor subtree:** The preemptor's ClusterQueue, or any of its ancestor Cohorts below the LCA (containing the preemptor's ClusterQueue, but not the candidate's).

**Supported values:**

| Value | Selects | `spec.preemption` counterpart |
| ----- | ------- | ----------------------------- |
| `BorrowingFromSharedCohort` | Workloads using a needed resource that their ClusterQueue—and every Cohort between it and the LCA—is borrowing. | Candidates of `reclaimWithinCohort` in a non-borrowing run, and candidates of `borrowWithinCohort` in a borrowing run. |
| `BorrowingFromPreemptorSubtree` | `BorrowingFromSharedCohort` workloads when the preemptor workload fits within the nominal quota of a preemptor subtree. | Hierarchical reclaim: the preemptor reclaims quota that its subtree lent out. |

**Evaluation details:**

- **Candidate borrowing follows the simulation:** `BorrowingFromSharedCohort` is re-checked as each candidate is picked for both `Configurable` and `BuiltIn` rules (classical and Fair Sharing)—once simulated evictions bring a ClusterQueue (or any Cohort between it and the LCA) back within its nominal quota, its remaining workloads stop matching.
  Under `BuiltIn` Fair Sharing (as with `Configurable` rules), this check requires the same needed resource to be used by the workload and borrowed from a shared ancestor Cohort (by its ClusterQueue and every intermediate Cohort below it); under `BuiltIn` classical preemption, the workload only needs to use *some* needed resource and each node on that path only needs to borrow *some* needed resource (not necessarily the same one).
- **Preemptor subtree fit evaluation:** For `BuiltIn` rules (both classical and Fair Sharing), whether the preemptor workload fits within the nominal quota of a preemptor subtree (`BorrowingFromPreemptorSubtree`) is decided once at the start of each pass before any simulated eviction.
  For `Configurable` rules, it is re-checked after each picked candidate against the updated simulated state.
- **Preemptor ClusterQueue borrowing:** Matching `BorrowingFromPreemptorSubtree` does not require the preemptor's own ClusterQueue to stay within its nominal quota when an ancestor Cohort below the LCA covers the workload; whether preemption is allowed when the preemptor ClusterQueue borrows depends on the pass's `preemptorBorrowing` policy (for example, `preemptorBorrowing: Allowed`).

**Example (`BorrowingFromPreemptorSubtree`):**

Consider a cohort tree where ClusterQueue `q` has nominal quota `0`, its parent Cohort `c` has nominal quota `2`, and another ClusterQueue `q_borrowing` (nominal quota `0`) is using `2` borrowed from root Cohort `r`:

```
        r
      /   \
  c (2)    q_borrowing (0), uses 2
    |
  q (0)
```

When a workload requiring `2` arrives in `q`, `q` itself must borrow from `c`, but the workload fits within the nominal quota of `c` (a preemptor subtree below the LCA `r`).
The workload in `q_borrowing` therefore matches `BorrowingFromPreemptorSubtree`, mirroring hierarchical reclaim under `reclaimWithinCohort`.

In a flat cohort (with no intermediate Cohort `c`), `BorrowingFromPreemptorSubtree` matches borrowing candidates only when the preemptor workload fits within the nominal quota of the preemptor's own ClusterQueue.

#### Isolated Preemption Passes (`spec.passes`) and Non-Borrowing Reclaim (since v0.22)

Trigger tiers (`Always` → `InsufficientQuota` → `QuotaFeasibleAndInsufficientTopology`) are cumulative: candidates selected in an earlier tier remain removed from the scheduling snapshot (simulating eviction) when the next tier runs.
Some preemption policies instead require an all-or-nothing attempt that rolls back completely if the resulting state does not satisfy a pass-level goal, for example:

- **Non-borrowing reclaim:** Reclaim borrowed quota only if the preemptor ClusterQueue ends up within its own nominal quota.
- **Optimistic resource/cache reuse:** First try preempting only lower-priority workloads whose freed nodes allow the preemptor to start sooner—for example, reusing pre-downloaded container images, TPU slices, or GPU Compute Domains. Because these benefits often apply only if all pods of the preemptor land on such prepared nodes (otherwise the workload still waits on Admission Checks or pod synchronization), the pass should either succeed using only matching candidates or roll back and fall back to general preemption rules.
- **Partial preemptions:** Try acquiring quota by shrinking existing elastic workloads first, falling back to full evictions only if shrinking is not enough.

**How passes work:**

`spec.rules` list all of the available preemption rules, while `spec.passes` adds an optional ordered list of isolated passes with unique names:

- **Ordered execution:** Passes run in the order they are listed, and each pass evaluates only the rules referenced in its `ruleNames`, tier by tier.
- **Rollback on failure:** The first pass after which the preemptor workload can be scheduled and all pass-level constraints are satisfied becomes the preemption plan, and later passes are not evaluated. If a pass fails, all of its simulated evictions roll back before the next pass starts.
- **Default pass:** If `spec.passes` is omitted, a single default pass runs all rules in `spec.rules` with `preemptorBorrowing: Allowed`.
- **Pass-level `preemptorBorrowing` constraint:**
  - `Allowed` (default): The pass succeeds once the preemptor workload can be scheduled after the planned preemptions, even if the preemptor ClusterQueue borrows. Regular cohort borrowing and lending rules still apply, so the workload must still be permitted to borrow according to the cohort tree's quota configuration.
  - `Forbidden`: The pass succeeds only if the preemptor ClusterQueue's final usage (including the preemptor workload) fits within its own nominal quota on all requested resources; the quota of its Cohorts is not checked.

**Classical preemption as passes:**

Classical preemption makes up to two attempts, which map to the following two passes:

| Attempt of classical preemption | Candidates in other ClusterQueues | Pass |
| ------------------------------- | --------------------------------- | ---- |
| Borrowing | Hierarchical reclaim candidates and `borrowWithinCohort` candidates. | `preemptorBorrowing: Allowed`, with a `quota: BorrowingFromPreemptorSubtree` rule and (when borrowing preemption is desired) a priority-constrained `quota: BorrowingFromSharedCohort` rule. |
| Non-borrowing | Every `reclaimWithinCohort` candidate. | `preemptorBorrowing: Forbidden`, with a `quota: BorrowingFromSharedCohort` rule. |

This example matches `withinClusterQueue: LowerPriority`, `reclaimWithinCohort: Any`, and `borrowWithinCohort: {policy: LowerPriority, maxPriorityThreshold: 300}`:

```yaml
spec:
  rules:
    - name: local
      algorithm: "BuiltIn"
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - scope: "WithinClusterQueue"
          priority:
            mode: "Boosted"
            comparison: "LessThan"
    - name: reclaim
      algorithm: "BuiltIn"
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - scope: "WithinCohortTree"
          excludeScope: "WithinClusterQueue"
          quota: "BorrowingFromSharedCohort"
    - name: hierarchical-reclaim
      algorithm: "BuiltIn"
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - scope: "WithinCohortTree"
          excludeScope: "WithinClusterQueue"
          quota: "BorrowingFromPreemptorSubtree"
    - name: borrow
      algorithm: "BuiltIn"
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - scope: "WithinCohortTree"
          excludeScope: "WithinClusterQueue"
          quota: "BorrowingFromSharedCohort"
          priority:
            mode: "Boosted"
            comparison: "LessThan"
            maxValue: 300
  passes:
    - name: borrowing
      ruleNames: ["local", "hierarchical-reclaim", "borrow"]
    - name: non-borrowing
      ruleNames: ["local", "reclaim"]
      preemptorBorrowing: "Forbidden"
```

With the default `borrowWithinCohort.policy: Never`, the `borrow` rule is omitted.
Passes always run in the listed order (see [Known Differences](#known-differences-from-specpreemption)).

#### Known Differences from `spec.preemption`

A `PreemptionConfig` built from the `BuiltIn` rules and passes in [SPEC_PREEMPTION_TRANSLATION.md](SPEC_PREEMPTION_TRANSLATION.md) runs the same algorithm as `spec.preemption`, with one difference:

- **Fixed order of classical passes:** Classical preemption chooses dynamically at the start of each search which attempts to run and in what order based on the preemptor ClusterQueue's state and available candidates, whereas `PreemptionConfig` always evaluates `spec.passes` in their listed order.
  In particular, with `borrowWithinCohort.policy: Never` (the default):
  - When the preemptor ClusterQueue is below nominal quota in every needed resource and other ClusterQueues have candidates—none of them eligible through hierarchical reclaim—classical preemption tries the **non-borrowing** attempt first and the **borrowing** attempt second.
  - Otherwise (for example, when hierarchical reclaim candidates are available, or when the preemptor ClusterQueue is already at or above nominal quota), classical preemption prefers the **borrowing** attempt first (or runs it exclusively).

  Because a `PreemptionConfig` uses a fixed pass order (such as `borrowing` then `non-borrowing`), victim selection can differ in the first case, and the `non-borrowing` pass may still run as a fallback after `borrowing` fails.
  Closing this gap with conditional passes is left for Beta evaluation (see [Passes and Quota Conditions](#passes-and-quota-conditions)).

#### Workload Requeuing When No Candidates Are Available
If a workload cannot be admitted due to current preemption config (for example `timeConstraints.execution.minSeconds`), the candidate-finder computes a retry time indicating when candidate searching can be retried. When this timestamp elapses, Kueue moves the workload from the inadmissible queue back to the active queue, so scheduling can proceed.

The computed timestamp corresponds to the minimum of the encountered constraints until candidate searching halts, rather than the limit whose expiration would fully unblock the workload. The primary goal of this timestamp is to ensure that the candidate search will be able to make forward progress or have an opportunity to consider additional candidates. The computed timestamp is generally earlier than or equal to the actual time when the workload can be fully scheduled. This heuristic does not attempt to calculate exact, optimal unblocking times, as the state of the system can change in the meantime.

Time constraints on BuiltIn rules set the retry time in the same way.

### Integration

A ClusterQueue uses a `PreemptionConfig` in one of two ways.

**Appended to `spec.preemption`.**
To keep changes to the existing preemption logic small during Alpha, a config with only Configurable rules and no `passes` complements the ClusterQueue's `spec.preemption`:

1. **Classical/fair sharing candidates first**: The existing classical or fair sharing algorithm (selected by the global Kueue configuration) yields its candidates in its usual order, unchanged.
2. **Configurable candidates appended at the end**: Candidates from `PreemptionConfig` rules are appended tier by tier (`Always`, then `InsufficientQuota`, then `QuotaFeasibleAndInsufficientTopology`; see [Proposed API PreemptionConfig](#proposed-api-preemptionconfig)). Within each tier, candidates are deduplicated by UID and ordered using the [default ordering](#default-candidate-ordering).
3. **No double selection**: Each yielded candidate is removed from the scheduling snapshot, so workloads already selected by classical/fair sharing preemption are never selected again by `PreemptionConfig` rules.
4. **Per attempt**: For classical preemption, which may run separate attempts with and without borrowing, configurable candidates are appended at the end of each attempt. For fair sharing, they are appended after all fair sharing strategies have been tried.
5. **Minimal set**: Once the preemptor fits, the usual reverse-order backfilling runs over the full sequence of selected candidates to keep the set of preempted workloads minimal.

As a result, a configurable candidate is never preferred over a classical/fair sharing candidate, even if the default ordering would place it earlier.
With `spec.preemption` policies set to `Never`, such a config is the only preemption mechanism of that ClusterQueue.

**Standalone (target model going forward).**
Using `PreemptionConfig` as a standalone preemption policy is the target model going forward (and will become the only mode when `PreemptionConfig` and `spec.preemption` become mutually exclusive in Beta+).
In this mode, the `PreemptionConfig` and its `passes` act as a single, self-contained entity defining all preemptions for the ClusterQueue:

- **Mutually exclusive with `spec.preemption`:** Admission validation rejects combining a `PreemptionConfig` that uses `BuiltIn` rules or `passes` with any `ClusterQueue.spec.preemption` policy other than `Never` (Kueue does not mutate `spec.preemption`; the admin sets its policies to `Never`).
- **Combining `BuiltIn` and `Configurable` rules:** Within each pass, a `PreemptionConfig` can combine `BuiltIn` and `Configurable` preemptions by placing them in separate trigger tiers—each `BuiltIn` tier runs the built-in algorithm and each `Configurable` tier uses the default ordering.
- **No double selection and minimal set:** Across all tiers in a pass, each yielded candidate is removed from the scheduling snapshot so it cannot be selected again by later tiers, and once the preemptor fits, reverse-order backfilling runs over the full sequence of selected candidates to keep the evicted set minimal. A pass without `BuiltIn` rules evaluates only its `Configurable` rules.

#### Interaction with Global Fair Sharing Configuration and Admission Webhooks (since v0.22)

Global `fairSharing` in Kueue's `Configuration` selects the built-in algorithm for `spec.preemption` and for BuiltIn rules alike.
It still controls cohort admission order, DRS accounting, weights, and metrics across the cluster.

| Global Fair Sharing | BuiltIn rules | Configurable rules |
| ------------------- | ------------- | ------------------ |
| Off | Classical preemption. Passes with `preemptorBorrowing` express its borrowing and non-borrowing attempts. | Default candidate ordering, in their trigger tiers. |
| On | Fair Sharing preemption, with the global `preemptionStrategies` and the Fair Sharing feature gates, as for `spec.preemption`. Passes with `preemptorBorrowing: Forbidden` require the preemptor ClusterQueue to end within its nominal quota, and `quota: BorrowingFromPreemptorSubtree` restricts candidates to hierarchical nominal-quota reclaim. | Default candidate ordering, in their trigger tiers. No share check applies to them. |

When global Fair Sharing is on, a ClusterQueue whose config has no BuiltIn rules and whose `spec.preemption` policies are `Never` does no Fair Sharing preemption.
Admission order, DRS accounting, and incoming preemptions from other ClusterQueues still work.

**`PreemptionConfig` validating webhook:**

- Candidate selectors (kept in the webhook rather than CRD CEL for readability and field-level error paths):
  - `excludeScope` must be strictly narrower than `scope` and cannot be `AnyClusterQueue`.
  - `quota` requires a cross-ClusterQueue cohort scope (`scope` in `WithinParentCohort` or `WithinCohortTree`, and `excludeScope` in `WithinClusterQueue` or `WithinParentCohort`).
- BuiltIn rules:
  - A selector cannot use `scope: AnyClusterQueue`, because the built-in algorithms only preempt within the preemptor's cohort tree.
  - A selector that reaches other ClusterQueues must set `quota`.
  - In each pass, the rules of a trigger tier all use the same algorithm.
    The default pass counts as a pass.
- Passes:
  - Rejects `passes[].ruleNames` entries that are not defined in `spec.rules`.

**`ClusterQueue` validating webhook:**

- Rejects creating or updating a ClusterQueue that references a standalone config (one with BuiltIn rules or `passes`) and has a `spec.preemption` policy other than `Never`.
  An omitted or empty `spec.preemption` is accepted, because every policy defaults to `Never`.
  If the config becomes standalone later, the ClusterQueue becomes inactive, with a reason that names the conflict, until one of the two is changed.
- Warns, without blocking, when global Fair Sharing is on, the referenced config has no BuiltIn rules, and the `spec.preemption` policies are `Never`.

**Mutability and feature gate:**
- All `PreemptionConfig` fields (including `algorithm`, `excludeScope`, `quota`, and `passes`) and the `kueue.x-k8s.io/preemption-config-name` annotation are mutable.
  A change applies from the next scheduling cycle.
- When `ConfigurablePreemptions` is turned off, Kueue ignores `PreemptionConfig` objects and the annotation.
  They stay stored and apply again when the gate is turned back on.
  Each ClusterQueue then preempts only through `spec.preemption`, so a ClusterQueue with all policies set to `Never` does not preempt.

**Global Fair Sharing feature gates:**
`FairSharingReevaluatePreemptionCandidates`, `FairSharingVerifyFinalTargets`, `FairSharingPreemptWithinNominal`, `FairSharingPreemptWithinClusterQueueFallback`, and `PrioritySortingWithinCohort` apply to BuiltIn rules as they apply to `spec.preemption`.
They do not apply to the candidates of Configurable rules.

**Mixed cohorts:**
A cohort can mix `ClusterQueue`s using `spec.preemption` and `ClusterQueue`s using `PreemptionConfig` (for example, during migration).
Quota, DRS accounting, and admission order remain shared across the cohort.
To avoid cross-CQ preemption loops, use the BuiltIn rules and passes of the [mapping file](SPEC_PREEMPTION_TRANSLATION.md), or strict lower-priority selectors.

#### Expressing `spec.preemption` in a `PreemptionConfig` (since v0.22)

Every `spec.preemption` setting has an equivalent `PreemptionConfig` made of BuiltIn rules, listed in [SPEC_PREEMPTION_TRANSLATION.md](SPEC_PREEMPTION_TRANSLATION.md).
An admin can therefore move a ClusterQueue to a `PreemptionConfig` without changing how it preempts, apart from the [known differences](#known-differences-from-specpreemption), and then narrow the rules or add Configurable ones.

- **No automatic translation:** Kueue does not generate a `PreemptionConfig` from `spec.preemption`, which keeps working as today and stays the simple form for ClusterQueues that need no selectors.
- **Moving a ClusterQueue:** Create the `PreemptionConfig` from the mapping file, then set the annotation and the `spec.preemption` policies to `Never` in one update.
- **Sharing:** ClusterQueues with the same policy can reference one `PreemptionConfig`.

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

Victims of BuiltIn rules are the exception: they keep the reason and message of `spec.preemption` (for example `InClusterQueue` or `InCohortReclamation`), so conditions, events, and metrics do not change when a ClusterQueue moves its policy into a `PreemptionConfig`.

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
   - Tests for each candidate selector.
2. New preemptions are only considered when the feature gate is enabled.
3. New preemption candidates are appended after candidates from pre-existing preemption mechanisms (or run standalone when `spec.preemption` policies are `Never`), are ordered using the default preemption ordering rules, and never include workloads already selected by pre-existing preemption mechanisms.
4. Triggers are extended incrementally in tiers until workload is schedulable, first `Always` then `InsufficientQuota`, and finally `QuotaFeasibleAndInsufficientTopology`.
5. `BuiltIn` rules (`algorithm: BuiltIn`):
   - Existing classical, hierarchical, and Fair Sharing preemption test tables also run with the equivalent `PreemptionConfig` from [SPEC_PREEMPTION_TRANSLATION.md](SPEC_PREEMPTION_TRANSLATION.md) instead of `spec.preemption`. Cases affected by a [known difference](#known-differences-from-specpreemption) document that difference alongside their expected outcome rather than being skipped.
   - Candidate selectors filter out non-matching workloads without changing the built-in ordering or preemption reasons of the remaining candidates, and `timeConstraints` still compute the requeue retry time.
   - Within a pass, trigger tiers are evaluated in order and a `BuiltIn` tier can come either before or after a `Configurable` tier. A `BuiltIn` rule in a later tier runs only when its trigger holds, evaluating the remaining candidates in built-in order against the snapshot with earlier tiers' selected candidates removed.
   - Victims of `BuiltIn` rules keep the existing `spec.preemption` reasons and messages, and continue to support partial preemption.
6. Admission webhooks (`PreemptionConfig` and `ClusterQueue`):
   - Reject invalid `excludeScope` / `scope` pairs and `quota` without a cross-ClusterQueue cohort scope.
   - Reject BuiltIn rules with `scope: AnyClusterQueue`, with a selector for other ClusterQueues without `quota`, or sharing a trigger tier with a Configurable rule in the same pass.
   - Reject a ClusterQueue that references a `PreemptionConfig` using `BuiltIn` rules or `spec.passes` together with a `spec.preemption` policy other than `Never`, and mark an existing ClusterQueue inactive if its referenced config is later updated to add them.
   - Emit a non-blocking warning when global Fair Sharing is on, `spec.preemption` is `Never`, and the config has no BuiltIn rules.
7. Isolated passes (`spec.passes`):
   - Passes run in order, and the first one after which the workload fits and the pass-level constraints are satisfied is used; a failed pass rolls back its simulated evictions before the next pass starts.
   - `preemptorBorrowing: Forbidden` fails a pass that leaves the preemptor ClusterQueue above its nominal quota (under both classical and Fair Sharing preemption), and `Allowed` does not.
   - Omitting `spec.passes` runs all rules in a single pass with `preemptorBorrowing: Allowed`.
   - Validation rejects `ruleNames` entries that do not exist in `spec.rules` or repeat within a pass, and duplicate pass names.

The majority of the code will be in the `pkg/scheduler/preemption` package; configurable preemption logic lives in its `config` subpackage, with webhook validation in `pkg/webhooks`.

Small parts of the implementation like integration with the scheduler itself will be done in other packages and accompanied with appropriate unit tests.

#### Integration tests

1. New configurable preemptions are used when the `ConfigurablePreemptions` feature gate is enabled and a preemption config is specified for a ClusterQueue (old preemptions are covered by existing tests).
2. Pre-made config tests satisfying the main user stories — defrag, hero jobs, Fair Sharing and classical preemption through BuiltIn rules (`spec.preemption` policies set to `Never`), non-borrowing reclaim through a pass with `preemptorBorrowing: Forbidden`, hierarchical reclaim (`quota: BorrowingFromPreemptorSubtree`), and `LowerOrNewerEqualPriority` through `timeConstraints.sinceQueueOrder`.
3. Mixed-cohort integration tests with standard `spec.preemption` ClusterQueues and `PreemptionConfig` ClusterQueues sharing a cohort (both flat and hierarchical).
4. Admission webhook integration tests covering global Fair Sharing enabled vs. disabled.
5. The existing preemption and Fair Sharing integration suites run with the equivalent `PreemptionConfig` instead of `spec.preemption`.
6. Moving a ClusterQueue from `spec.preemption` to the equivalent `PreemptionConfig` (setting the annotation and `spec.preemption` policies to `Never` in one update) preserves its preemption behavior.
7. Performance benchmark (`test/performance/scheduler/`): compare a `PreemptionConfig` made of BuiltIn rules against `spec.preemption` (classical and Fair Sharing) on large flat and hierarchical cohorts, to ensure no significant latency or throughput regression.

#### e2e tests

1. Cluster admin can create a preemption config and use it to preempt workloads.
2. Batch users cannot modify the preemption config, but their workloads follow rules defined in configs attached to the CQ.
3. Different CQs can use different preemption configs.
4. Preexisting classical/fair sharing preemptions can be mixed with new preemption configs.

### Graduation Criteria

#### Alpha

- `PreemptionConfig` CRD is implemented with preemption rules.
- `ClusterQueue` references `PreemptionConfig` via the `kueue.x-k8s.io/preemption-config-name` annotation, without introducing a new field to `ClusterQueueSpec`.
- `ClusterQueue.spec.preemption` declarative defaulting (`+kubebuilder:default={}`) is preserved intact.
- Configurable preemption candidates (`PreemptionConfig`) are appended after the classical/fair sharing preemption candidates (`spec.preemption`), allowing users to use both or selectively stop candidates from either mechanism.
- Workloads can be preempted according to rules defined in the preemption config.
- Workloads that are preempted have the rule that triggered the preemption added in the eviction condition.
- Lazy defragmentation use cases are covered by `Configurable` rules.
- Classical and Fair Sharing preemption use cases are covered by `BuiltIn` rules (`algorithm: BuiltIn`).
- Isolated preemption passes (`spec.passes` with `preemptorBorrowing`) are implemented.
- Cohort borrowing selectors (`quota: BorrowingFromSharedCohort` and `quota: BorrowingFromPreemptorSubtree`) are implemented.
- Queue-order time constraints (`timeConstraints.sinceQueueOrder`) and candidate priority upper bounds (`priority.maxValue`) are implemented.
- Scheduler performance benchmarks compare `BuiltIn` rules against `spec.preemption`.

#### Beta

- Feature parity: `PreemptionConfig` covers all existing classical and fair sharing preemption use cases (reclaim within cohort, within ClusterQueue, borrowing preemption, fair sharing), alongside defragmentation and hero jobs.
- Mutual exclusivity: `PreemptionConfig` and classical `preemption` become mutually exclusive; appending configurable candidates after classical/fair sharing candidates is replaced by exclusive strategy execution.
- API promotion: `PreemptionConfig` reference is promoted to a formal field in `ClusterQueueSpec`, and the Alpha annotation is deprecated and designated for removal.
- No significant performance regression for `spec.preemption` policies expressed with BuiltIn rules.
- Each [difference from `spec.preemption`](#known-differences-from-specpreemption) is closed or explicitly accepted.
  The fixed order of passes is reviewed again with user feedback, together with [conditional passes](#passes-and-quota-conditions).
- [Fair Sharing checks on Configurable rules](FUTURE_WORK.md#fair-sharing-checks-on-configurable-rules) are reviewed again with user feedback.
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

**Step 3.** Add built-in algorithm rules and cohort borrowing in Alpha:
- Built-in algorithm rules (`algorithm: BuiltIn`), which send their candidates through classical or Fair Sharing preemption.
- Scope exclusion (`excludeScope`).
- Cohort borrowing selectors (`quota: BorrowingFromSharedCohort` and `quota: BorrowingFromPreemptorSubtree`).
- Isolated preemption passes (`spec.passes`) with `preemptorBorrowing`.
- Queue-order time constraint (`timeConstraints.sinceQueueOrder`).
- Absolute priority bound for candidates (`priority.maxValue`).
- Admission webhooks (`PreemptionConfig` and `ClusterQueue`) for selector, rule, and pass validation.
- Performance benchmark comparing BuiltIn rules against `spec.preemption`.

**Step 4.** Close or accept the [known differences from `spec.preemption`](#known-differences-from-specpreemption), enforce mutual exclusivity between strategies, introduce a formal API field on `ClusterQueueSpec` for Beta, and deprecate/retire the Alpha annotation.

**Step 5.** Implement deferred extensions such as custom candidate ordering, Fair Sharing checks on Configurable rules, and minimum trigger duration (tracked in [Future Work](FUTURE_WORK.md)).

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

   An absolute upper bound, `priority.maxValue`, was nevertheless added in v0.22 for a different need: expressing `borrowWithinCohort.maxPriorityThreshold` when `spec.preemption` is expressed in a `PreemptionConfig` (see [Expressing `spec.preemption` in a `PreemptionConfig`](#expressing-specpreemption-in-a-preemptionconfig-since-v022)).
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
   - _Drawbacks_: Hardcoded label values stop one `PreemptionConfig` from being shared across ClusterQueues, cannot be validated statically for `quota`, and cannot express relative `WithinParentCohort` or `WithinLocalQueue` exclusions.
   - _Advantages_: No new API field.

### Reusing the Built-in Algorithms

Other ways to give a `PreemptionConfig` the behavior of `spec.preemption` were considered before `algorithm: BuiltIn`:

1. **Expressing classical and Fair Sharing preemption with generic selectors** (a `fairSharing` selector, DRS candidate ordering, checks re-evaluated after every pick, and an automatic translation of `spec.preemption` into such a config):
   - _Drawbacks_:
     - Exact parity needs still more API: differences from `spec.preemption` remained, such as the order of the classical attempts, the within-nominal check of Fair Sharing in hierarchical cohorts, and partial preemption.
     - A new candidate engine would have to prove performance on par with the built-in algorithms.
     - Three engines (classical, Fair Sharing, and configurable) would be maintained side by side until the first two could be removed.
   - _Advantages_: One engine in the end, and Fair Sharing checks that combine with any rule (kept in [Future Work](FUTURE_WORK.md#fair-sharing-checks-on-configurable-rules)).
2. **Copying `ClusterQueue.spec.preemption` into the config** (a `baselinePolicy` field with optional candidate filters):
   - _Drawbacks_: Two vocabularies for the same thing (`LowerOrNewerEqualPriority` and `maxPriorityThreshold` next to selectors), and one filter list cannot narrow a single policy (for example only `reclaimWithinCohort`, [Issue #12046](https://github.com/kubernetes-sigs/kueue/issues/12046)).
   - _Advantages_: Nothing to map when a ClusterQueue moves to a `PreemptionConfig`.
3. **A separate list for built-in rules** (`standardRules` next to `rules`):
   - _Drawbacks_: Rule names would have to be unique across two lists, and passes would reference two sources.
   - _Advantages_: The order between built-in and configurable candidates is visible in the structure.
4. **BuiltIn rules only with the `Always` trigger**:
   - _Drawbacks_: Extra validation that only narrows the API, and built-in preemption cannot be staged, for example to evict with a BuiltIn rule only when an earlier tier did not free enough quota.
   - _Advantages_: Matches `spec.preemption`, which has no triggers, and leaves less to define.
5. **Ignoring `spec.preemption` next to a config with BuiltIn rules or passes** (a warning instead of a rejection):
   - _Drawbacks_: `spec.preemption` could be set without being applied, and a warning cannot be turned into a rejection later without breaking such ClusterQueues.
   - _Advantages_: Moving a ClusterQueue takes one step, and it falls back to `spec.preemption` when the annotation is removed or the feature gate is turned off.
6. **BuiltIn tiers always before Configurable tiers** (on top of one algorithm per tier):
   - _Drawbacks_: Prevents configurations that intentionally try `Configurable` candidates before falling back to `BuiltIn` rules, and adds extra validation that narrows the API even though trigger tiers already define the evaluation order.
   - _Advantages_: Matches the evaluation order of appended mode (`spec.preemption` before `PreemptionConfig`), avoiding unexpected ordering changes when migrating from appended mode.

### Passes and Quota Conditions

Other places for the borrowing and hierarchical reclaim conditions were considered:

1. **Hierarchical reclaim as a value of the pass** (one pass-level enum: borrowing allowed, within nominal quota on every level, within nominal quota on at least one level):
   - _Drawbacks_: Violates single responsibility by overloading a pass-level constraint field with candidate selection. As a result, a pass can hold either hierarchical reclaim candidates or `borrowWithinCohort` candidates, whereas classical preemption considers both in one attempt—so when a preemptor needs one victim of each kind, neither pass succeeds and the workload stays pending.
   - _Advantages_: One field instead of a selector and a pass field.
2. **One rule for `quota: BorrowingFromSharedCohort` and `quota: BorrowingFromPreemptorSubtree`**:
   - _Drawbacks_: Violates single responsibility of the `quota` selector: the same selector value would mean two different candidate sets depending on the pass (hierarchical reclaim candidates in the borrowing pass vs. every borrower in the non-borrowing pass).
   - _Advantages_: One rule fewer in every classical config.
3. **`preemptorBorrowing` on the rule**:
   - _Drawbacks_: Violates single responsibility of rules by placing an attempt-wide post-preemption state constraint on a candidate-selection rule, even though whether the preemptor ClusterQueue borrows depends on all victims of the attempt rather than on one rule's candidates. The pass-level field is enough once hierarchical reclaim is a selector.
   - _Advantages_: The default classical config would need no passes.
4. **Hierarchical reclaim inside the built-in algorithm** (no `BorrowingFromPreemptorSubtree` selector):
   - _Drawbacks_: Blurs the separation between candidate selection and algorithm execution: `quota: BorrowingFromSharedCohort` would select different workloads depending on the pass, and hierarchical reclaim could not be narrowed on its own.
   - _Advantages_: One rule fewer, and a config cannot leave out hierarchical reclaim by mistake.
5. **Conditional passes** (skip or reorder passes based on the state at the start of the search):
   - _Drawbacks_: More API for a difference that affects one state of the default `borrowWithinCohort` (see [Known Differences](#known-differences-from-specpreemption)).
   - _Advantages_: Closes that difference.
     It is reviewed again for Beta.
6. **Struct for `candidateSelectors[].quota`** (`quota: {candidate: Borrowing, preemptorWithinNominal: CohortSubtree | Cohort | ClusterQueue}`):
   - _Drawbacks_: Adds nesting while only one candidate-side value is needed today, and a bare `Borrowing` value would still clash in meaning with pass-level `preemptorBorrowing` (which checks only the preemptor ClusterQueue's nominal quota, not ancestor Cohorts).
   - _Advantages_: Decomposes the candidate borrowing check from the preemptor nominal-quota scope so each side can evolve independently.
7. **Naming the pass constraint `preemptorQuota: Any | WithinNominal` instead of `preemptorBorrowing: Allowed | Forbidden`**:
   - _Drawbacks_: Less aligned with existing Kueue API borrowing terminology (`borrowWithinCohort`, `borrowingLimit`) and less natural for expressing future hierarchical borrowing constraints.
   - _Advantages_: Avoids mentioning borrowing on the pass while `quota` mentions it on the selector.
     Using `BorrowingFromSharedCohort` and `BorrowingFromPreemptorSubtree` on `quota` removes that ambiguity, and `preemptorBorrowing` can later be extended with hierarchical values (for example, allowing the preemptor ClusterQueue to exceed its own nominal quota when reclaiming quota while maintaining an ancestor Cohort subtree's nominal quota).

## Future Work Ideas

Future work ideas are described in distinct [Future Work](FUTURE_WORK.md) document.

