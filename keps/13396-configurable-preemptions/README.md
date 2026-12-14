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
  - [Notes](#notes)
  - [Constraints](#constraints)
  - [Caveats](#caveats)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [Cascading preemptions due to misconfiguration](#cascading-preemptions-due-to-misconfiguration)
    - [Performance degradation](#performance-degradation)
    - [Security considerations](#security-considerations)
- [Design Details](#design-details)
  - [Proposed API PreemptionConfig](#proposed-api-preemptionconfig)
    - [Default Candidate Ordering](#default-candidate-ordering)
    - [Workload Requeuing When No Candidates Are Available](#workload-requeuing-when-no-candidates-are-available)
  - [Integration](#integration)
  - [Performance Optimizations](#performance-optimizations)
    - [Skipping Candidates That Cannot Help](#skipping-candidates-that-cannot-help)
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
This enables declarative preemption policies for scenarios unsupported by existing heuristics, including topology defragmentation, mission-critical "hero" workloads, and business SLA constraints.
With `PreemptionConfig`, administrators can configure explicit triggers (quota or topology constraints) and candidate selectors (such as priority relations, priority class selectors, queue relations, workload label selectors, and custom numeric labels, with quota-based candidate selectors, minimal trigger duration, custom ordering, per-selector per-CQ priority queues). In the initial iteration, candidate evaluation reuses the default ordering rules from classical/fair sharing preemption. In Alpha, `PreemptionConfig` is referenced via an annotation on the `ClusterQueue` (`kueue.x-k8s.io/preemption-config-name`), keeping the defaulting of `spec.preemption` intact; configurable preemption candidates are appended after the classical/fair sharing preemption candidates. For Beta+, as `PreemptionConfig` achieves full feature parity with classical/fair sharing preemption, both strategies will become mutually exclusive via a formal API field, and the annotation will be retired.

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

In the initial iteration, to allow seamless integration with existing logic, configurable preemption candidates are appended after the classical/fair sharing preemption candidates (see [Integration](#integration)). Configurable candidates use the default ordering rules for classical preemption and fair sharing. Configurable candidate ordering and advanced candidate organization (such as Per-Selector, Per-ClusterQueue priority queues) are deferred to [Future Work](FUTURE_WORK.md).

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

Requested functionalities from the community can be satisfied with the following configurations (with quota-based selectors in item 3 deferred to [Future Work](FUTURE_WORK.md)):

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

3. **Priority threshold for reclaim within Cohort ([Issue #12046](https://github.com/kubernetes-sigs/kueue/issues/12046)):** _(Deferred to [Future Work](FUTURE_WORK.md#quota-based-candidate-selectors-preemptionconfigquotaconstraint))_
   Reclaim borrowed capacity within the cohort only from candidates matching a specific priority class using `priorityClassSelector`:

   ```yaml
   spec:
     rules:
       - name: reclaim-cohort-quota-from-low-priority
         activationPolicy:
           trigger: "InsufficientQuota"
         candidateSelectors:
           - scope: "WithinParentCohort"
             quota: "BorrowingCapacityFromPreemptor"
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
   Use a configuration with two rules: candidates within the same ClusterQueue (`WithinClusterQueue`) compare priorities using `Boosted` mode, while cross-queue candidates (`WithinParentCohort` or `WithinCohortTree`) compare priorities using `Base` mode.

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
             priority:
               mode: "Base"
               comparison: "LessThan"
   ```

> [!NOTE]
> As the same cluster queue is also considered `WithinParentCohort`, this config will allow preempting within the same cluster queue based on both boosted and base priorities. This should be enough for many boosting use cases, but if it is required to only preempt using boosted priority (disallowing selection with base priorities `WithinClusterQueue`), this would require an extension to add scopes excluding the same cluster queue.

##### Support declarative priority class selection (since v0.21)

In Kueue v0.20, filtering preemption candidates or preemptors by priority class required using `labelSelector` (or `preemptorSelector`) matching the `kueue.x-k8s.io/priority-class` label, which had several requirements and limitations:
- The `kueue.x-k8s.io/priority-class` label had to be added to the list of copied labels (`labelKeysToCopy`) in the Kueue configuration.
- Only `WorkloadPriorityClass` was supported under `kueue.x-k8s.io/priority-class`. Kueue does not populate this label for Pod `PriorityClass`; to filter by Pod `PriorityClass`, a custom label had to be used and included in `labelKeysToCopy` (Kueue will not support Pod `PriorityClass` in the `kueue.x-k8s.io/priority-class` label).

Starting in v0.21, `priorityClassSelector` and `preemptorPriorityClassSelector` provide declarative priority class selection matched directly against `Workload.spec.priorityClassRef` (supporting both `WorkloadPriorityClass` and Pod `PriorityClass` via `sourceRef` and `nameExpressions`) without requiring label propagation in the Kueue configuration. `labelSelector` remains supported as it enables many other use cases, e.g., filtering workloads by custom user labels.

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
}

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
type PreemptionConfigPreemptionCandidateSelector struct {
  // scope specifies the queue or cohort relation boundary of candidates to the preemptor workload.
  //
  // +kubebuilder:validation:Required
  Scope PreemptionConfigPreemptionQueueScope `json:"scope"`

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

#### Default Candidate Ordering

In the initial iteration, candidate workloads are evaluated and ordered using the default ordering rules for classical preemption and fair sharing (reusing the logic from [`pkg/scheduler/preemption/common/ordering.go`](https://github.com/kubernetes-sigs/kueue/blob/24f6f99135979076a8d56ca7fc407990b98c66af/pkg/scheduler/preemption/common/ordering.go#L34-L41)):

Configurable candidate ordering via an `Ordering` field is deferred to [Future Work](FUTURE_WORK.md#configurable-candidate-ordering).

#### Workload Requeuing When No Candidates Are Available
If a workload cannot be admitted due to current preemption config (for example `timeConstraints.execution.minSeconds`), the candidate-finder computes a retry time indicating when candidate searching can be retried. When this timestamp elapses, Kueue moves the workload from the inadmissible queue back to the active queue, so scheduling can proceed.

The computed timestamp corresponds to the minimum of the encountered constraints until candidate searching halts, rather than the limit whose expiration would fully unblock the workload. The primary goal of this timestamp is to ensure that the candidate search will be able to make forward progress or have an opportunity to consider additional candidates. The computed timestamp is generally earlier than or equal to the actual time when the workload can be fully scheduled. This heuristic does not attempt to calculate exact, optimal unblocking times, as the state of the system can change in the meantime.

### Integration

To minimize modifications to existing scheduling and preemption logic in the initial iteration, configurable preemption candidates are appended after the classical/fair sharing preemption candidates:

1. **Classical/fair sharing candidates first**: The existing classical or fair sharing algorithm (selected by the global Kueue configuration) yields its candidates in its usual order, unchanged.
2. **Configurable candidates appended at the end**: Candidates from `PreemptionConfig` rules are appended tier by tier (`Always`, then `InsufficientQuota`, then `QuotaFeasibleAndInsufficientTopology`; see [Proposed API PreemptionConfig](#proposed-api-preemptionconfig)). Within each tier, candidates are deduplicated by UID and ordered using the default ordering rules.
3. **No double selection**: Each yielded candidate is removed from the scheduling snapshot, so workloads already selected by classical/fair sharing preemption are never selected again by `PreemptionConfig` rules.
4. **Per attempt**: For classical preemption, which may run separate attempts with and without borrowing, configurable candidates are appended at the end of each attempt. For fair sharing, they are appended after all fair sharing strategies have been tried.
5. **Minimal set**: Once the preemptor fits, the usual reverse-order backfilling runs over the full sequence of selected candidates to keep the set of preempted workloads minimal.

As a result, `PreemptionConfig` candidates complement classical/fair sharing preemption instead of competing with it: a configurable candidate is never preferred over a classical/fair sharing candidate, even if the default ordering would place it earlier.

This approach changes the existing preemption and scheduling codebase as little as possible during Alpha. More advanced candidate data structures—specifically organizing candidates into **Per-Selector, Per-ClusterQueue Priority Queues**—are deferred to [Future Work](FUTURE_WORK.md#optimized-dynamically-adjusted-candidate-generation).

### Performance Optimizations

#### Skipping Candidates That Cannot Help

For a preemptor using TAS, evaluating the candidates one by one can cost one TAS placement search per candidate. As an opt-in optimization, before evaluating them, Kueue can check whether the preemptor fits with the candidates of all the tiers preempted at once. If it does not, Kueue skips the candidates of all the tiers. If it does, the check adds one TAS placement search to the one-by-one evaluation that follows. Two feature gates (both Alpha, disabled by default) control this shortcut.

With the `ConfigurablePreemptionsTopologyMonotonicFastFail` feature gate, Kueue takes the shortcut only when it evidently does not change the preemption targets. This is when the TAS fit of the preemptor is evidently monotonic in free capacity: a preemptor that fits with some of the candidates preempted also fits with all of them preempted. This is when all of the following hold:

- The preemptor has a single PodSet using TAS, so no PodSet is placed on the capacity that another one left.
- The PodSet consists of whole slices, within a single slice layer.
- The topology declares the `kubernetes.io/hostname` level.
- No other placement rule applies: topology spreading, balanced placement for a preferred level, replacement of unhealthy nodes or of a Workload slice, DRA device feasibility, or WAS integration (the `SchedulerLibraryIntegration` feature gate, i.e. either shallow or deep integration).

Under these conditions, the placement search succeeds if and only if enough slices fit in the topology domains, and preempting a workload never lowers that number.

The `ConfigurablePreemptionsTopologyGeneralFastFail` feature gate, which requires `ConfigurablePreemptionsTopologyMonotonicFastFail`, extends the shortcut to every preemptor using TAS. The TAS placement search is greedy, so for other preemptors it can fail with all the candidates preempted while succeeding with only some of them. With the feature gate enabled, such a preemptor misses that preemption.

The check ignores the conditions of the tiers and `PreemptionLimits`: it considers the state with the candidates of all the tiers preempted, even if those conditions or the limits do not allow reaching that state. Thus, when the TAS fit is monotonic, a negative answer means that no subset of the candidates makes the preemptor fit, with or without the limits. In that case, Kueue neither reports a limit as blocking the preemptor nor retries the preemptor when the limit allows preemptions again. Kueue still computes the retry time from the `timeConstraints` of all the tiers.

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
   - Tests for each candidate selector.
2. New preemptions are only considered when the feature gate is enabled.
3. New preemption candidates are appended after candidates from pre-existing preemption mechanisms, are ordered using the default preemption ordering rules (reusing classical preemption and fair sharing ordering logic), and never include workloads already selected by pre-existing preemption mechanisms.
4. Triggers are extended incrementally in tiers until workload is schedulable, first `Always` then `InsufficientQuota`, and finally `QuotaFeasibleAndInsufficientTopology`.
5. [Skipping candidates that cannot help](#skipping-candidates-that-cannot-help):
   - The shortcut is applied correctly (skips the one-by-one evaluation only when preempting all candidates across all tiers would lead to no fit).
   - The shortcut is applied only when the two controlling feature gates and the evident monotonicity of the preemptor allow it.
   - The shortcut is skipped for fewer than two candidates, and is taken regardless of the conditions of the tiers and of `PreemptionLimits`.

The majority of the code will be in the `pkg/scheduler/preemption` package; a new subpackage with configurable preemptions will be created there.

Small parts of the implementation like integration with the scheduler itself will be done in other packages and accompanied with appropriate unit tests.

#### Integration tests

1. New configurable preemptions are used when the `ConfigurablePreemptions` feature gate is enabled and a preemption config is specified for a ClusterQueue (old preemptions are covered by existing tests).
2. Pre-made config tests satisfying the main user stories — defrag and hero jobs.
3. Dedicated preemption performance test suite — to compare the performance of the new implementation with the existing implementation for identical configurations.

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
- Lazy defragmentation use case is covered by available configuration rules.

#### Beta

- Feature parity: `PreemptionConfig` covers all existing classical and fair sharing preemption use cases (reclaim within cohort, within ClusterQueue, borrowing preemption, fair sharing), alongside defragmentation and hero jobs.
- Mutual exclusivity: `PreemptionConfig` and classical `preemption` become mutually exclusive; appending configurable candidates after classical/fair sharing candidates is replaced by exclusive strategy execution.
- API promotion: `PreemptionConfig` reference is promoted to a formal field in `ClusterQueueSpec`, and the Alpha annotation is deprecated and designated for removal.
- No significant performance regression for existing preemptions translated to new preemption configs.
- All of the [Open Challenges](FUTURE_WORK.md#open-challenges) regarding dynamic DRS state re-evaluation and backfilling fairness are addressed.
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

**Step 3.** Implement fair sharing, borrowing based rules, and custom candidate ordering.

Create performance test suite for preemptions to validate current implementation.

**Step 4.** Reimplement existing classical and fair sharing rules using the new API to achieve full feature parity, enforce mutual exclusivity between strategies, introduce a formal API field on `ClusterQueueSpec` for Beta, and retire the Alpha annotation.

**Step 5.** Implement minimum trigger duration (`minTriggerRequiredDuration`).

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

## Future Work Ideas

Future work ideas are described in distinct [Future Work](FUTURE_WORK.md) document.