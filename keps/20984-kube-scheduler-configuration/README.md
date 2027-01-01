# KEP-20984: Custom Scheduler Configuration for WAS Simulator

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: Matching custom plugin settings in kube-scheduler](#story-1-matching-custom-plugin-settings-in-kube-scheduler)
    - [Story 2: Multiple scheduler profiles](#story-2-multiple-scheduler-profiles)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [Cluster-wide ConfigMap read permission and writer trust](#cluster-wide-configmap-read-permission-and-writer-trust)
    - [Invalid or incompatible scheduler configuration](#invalid-or-incompatible-scheduler-configuration)
- [Design Details](#design-details)
  - [API](#api)
  - [Defaults and Validation](#defaults-and-validation)
  - [Startup Loading](#startup-loading)
  - [Profile routing and dual-profile interaction](#profile-routing-and-dual-profile-interaction)
  - [RBAC](#rbac)
  - [Interactions](#interactions)
  - [Test Plan](#test-plan)
    - [Prerequisite testing updates](#prerequisite-testing-updates)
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
  - [Mounted file path (<code>kubeScheduler.configFile</code>)](#mounted-file-path-kubeschedulerconfigfile)
  - [Top-level <code>schedulerConfigMap</code> field](#top-level-schedulerconfigmap-field)
  - [CLI flag (<code>--kube-scheduler-config</code>)](#cli-flag---kube-scheduler-config)
  - [Inline <code>KubeSchedulerConfiguration</code> in Kueue <code>Configuration</code>](#inline-kubeschedulerconfiguration-in-kueue-configuration)
<!-- /toc -->

## Summary

This KEP adds a `kubeScheduler` section with a `configMap` reference to Kueue's `v1beta2.Configuration` API. When `SchedulerLibraryIntegration` is enabled, Kueue loads a `KubeSchedulerConfiguration` YAML document from that ConfigMap at startup and uses its profiles in the scheduling simulator instead of the hardcoded built-in profiles.

## Motivation

With `SchedulerLibraryIntegration` enabled, Kueue embeds `kube-scheduler` (through `sigs.k8s.io/scheduler-library`) to simulate pod placement during admission. Right now Kueue builds the simulator's `KubeSchedulerConfiguration` in Go with a fixed set of plugins and plugin configuration (such as `LeastAllocated` for `NodeResourcesFit`).

Clusters often run `kube-scheduler` with different plugin arguments (such as `MostAllocated` in `NodeResourcesFit`, or `addedAffinity` in `NodeAffinity`), disabled plugins, or multiple named profiles selected via `pod.spec.schedulerName`. Because Kueue cannot read that configuration, admission-time simulation can disagree with `kube-scheduler` once pods are created.

### Goals

- Let admins pass a `KubeSchedulerConfiguration` (`kubescheduler.config.k8s.io/v1`) to the WAS simulator through Kueue's `v1beta2.Configuration`.
- Group the setting under `kubeScheduler` in `Configuration` so future simulator options do not clutter the top level.
- Validate the ConfigMap reference and decode the scheduler YAML strictly at startup, failing fast on errors.
- Route simulated pods to the profile matching `pod.spec.schedulerName`, with fallback to `default-scheduler`.
- Keep the existing built-in profiles unchanged when `kubeScheduler.configMap` is unset.

### Non-Goals

- Reloading the scheduler ConfigMap while Kueue is running.
- Loading external Go scheduler plugins dynamically from YAML. Downstream builds that register out-of-tree plugins in Go via `scheduler-library` can still configure them through the same YAML, while OSS Kueue only includes in-tree plugins.
- Changing scheduling or admission behavior when `SchedulerLibraryIntegration` is disabled (invalid `kubeScheduler.configMap` syntax is still rejected at startup as part of normal config validation).

## Proposal

Add an optional `kubeScheduler` field to `apis/config/v1beta2.Configuration` containing a `configMap` reference (`name`, optional `namespace`, optional `key`). At startup, Kueue fetches the ConfigMap, decodes and validates the `KubeSchedulerConfiguration`, and passes it to `schedLibSimulator.NewSchedulingSimulator`.

### User Stories

#### Story 1: Matching custom plugin settings in kube-scheduler

A cluster runs `kube-scheduler` with `NodeResourcesFit` set to `MostAllocated` (or a custom `NodeAffinity` `addedAffinity`) stored in a ConfigMap `scheduler-config` in `kube-system`. The admin enables `SchedulerLibraryIntegration` (plus `SchedulerLibraryDeepIntegration` and the `ClusterQueue` annotation `kueue.x-k8s.io/scheduling-assignment-planner: KubeSchedulerDeepIntegration` for placement and scoring) and points Kueue at that ConfigMap:

```yaml
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
featureGates:
  SchedulerLibraryIntegration: true
  SchedulerLibraryDeepIntegration: true
kubeScheduler:
  configMap:
    name: scheduler-config
    namespace: kube-system
    key: config.yaml
```

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: cluster-queue
  annotations:
    kueue.x-k8s.io/scheduling-assignment-planner: KubeSchedulerDeepIntegration
spec:
  namespaceSelector: {}
  resourceGroups:
  - coveredResources: ["cpu", "memory"]
    flavors:
    - name: default-flavor
      resources:
      - name: cpu
        nominalQuota: 100
      - name: memory
        nominalQuota: 100Gi
```

#### Story 2: Multiple scheduler profiles

A cluster exposes two `kube-scheduler` profiles in one `KubeSchedulerConfiguration`: `default-scheduler` and `custom-scheduler`. Workloads pick a profile through `pod.spec.schedulerName`. With `SchedulerLibraryIntegration` enabled and `kubeScheduler.configMap` configured, Kueue loads both profiles at startup and evaluates each simulated pod against the profile it requests:

```yaml
apiVersion: kubescheduler.config.k8s.io/v1
kind: KubeSchedulerConfiguration
profiles:
- schedulerName: default-scheduler
- schedulerName: custom-scheduler
  pluginConfig:
  - name: NodeAffinity
    args:
      addedAffinity:
        requiredDuringSchedulingIgnoredDuringExecution:
          nodeSelectorTerms:
          - matchExpressions:
            - key: pool
              operator: In
              values: ["custom"]
```

### Notes/Constraints/Caveats

By default, OSS Kueue builds two internal profiles (`#19152`): `feasibilityProfileScheduler` for `FindFeasibleNodes` (without `NodeResourcesFit`, so DRA and extended resources are not rejected early) and `placementProfileScheduler` for `ScheduleWorkload` (with `NodeResourcesFit`, `TopologyAware`, and `DefaultPreemption`). Standard `kube-scheduler` defaulting enables `NodeResourcesFit` on user-supplied profiles. See [Profile routing and dual-profile interaction](#profile-routing-and-dual-profile-interaction) below.

Today the simulator factory backs `NewSchedulingSimulator` with a fake `SharedInformerFactory` so the simulator does not open extra API watches. In Alpha, Kueue accepts validated user profiles as-is and does not wire additional informers; operators running PVC-backed workloads must disable informer-backed plugins such as `VolumeBinding` in the supplied configuration until real informers or plugin filtering are added in Beta.

`schedLibSimulator.NewSchedulingSimulator` currently forwards `cfg.Profiles` and `cfg.Parallelism`, not `cfg.Extenders`. In Alpha, Kueue rejects non-empty `extenders` at startup instead of silently ignoring them.

### Risks and Mitigations

#### Cluster-wide ConfigMap read permission and writer trust

Allowing `kubeScheduler.configMap.namespace` to point to any namespace requires `get` on `configmaps` in Kueue's `ClusterRole` (`manager-role`). Only `get` is granted (no `list` or `watch`). Anyone with write access to the referenced ConfigMap can alter instance-wide simulation rules on the next restart or block startup with invalid YAML, so write permissions on that ConfigMap should be restricted to cluster admins. If reviewers prefer avoiding cluster-wide `configmaps` RBAC, we can either restrict the ConfigMap to Kueue's own namespace with a namespaced `Role`, or switch to a mounted file path (`kubeScheduler.configFile`, see [Alternatives](#alternatives)).

#### Invalid or incompatible scheduler configuration

A typo or unknown plugin argument in the ConfigMap could silently alter scheduling decisions. Kueue decodes the YAML with `k8s.io/kubernetes/pkg/scheduler/apis/config/scheme`'s strict `UniversalDecoder` and runs `validation.ValidateKubeSchedulerConfiguration`. Missing ConfigMaps, missing keys, decode errors, or validation failures stop Kueue startup immediately.

## Design Details

### API

Add `KubeScheduler` to `Configuration` in `apis/config/v1beta2`:

```go
type Configuration struct {
    // ... existing fields ...

    // KubeScheduler configures kube-scheduler integration options.
    // This is an alpha-level field and requires the SchedulerLibraryIntegration
    // feature gate. If unset, Kueue uses the built-in simulator profiles.
    // +optional
    KubeScheduler *KubeSchedulerOptions `json:"kubeScheduler,omitempty"`
}

// KubeSchedulerOptions configures the kube-scheduler library integration.
type KubeSchedulerOptions struct {
    // ConfigMap references a ConfigMap containing a KubeSchedulerConfiguration
    // YAML document used by the scheduling simulator. If unset, Kueue uses
    // the built-in simulator profiles.
    // +optional
    ConfigMap *ConfigMapReference `json:"configMap,omitempty"`
}

// ConfigMapReference identifies a key within a ConfigMap.
type ConfigMapReference struct {
    // Name is the name of the ConfigMap.
    // +required
    Name string `json:"name"`

    // Namespace is the namespace of the ConfigMap.
    // Defaults to Kueue's namespace if empty.
    // +optional
    Namespace string `json:"namespace,omitempty"`

    // Key is the data key in the ConfigMap containing the KubeSchedulerConfiguration YAML.
    // Defaults to "config.yaml" if empty.
    // +optional
    Key string `json:"key,omitempty"`
}
```

### Defaults and Validation

When `kubeScheduler.configMap` is set, defaulting fills in:

- `namespace`: defaults to Kueue's configured namespace.
- `key`: defaults to `"config.yaml"`.

Configuration validation enforces:

- `name` is required and must be a valid DNS-1123 subdomain.
- `namespace`, if set, must be a valid DNS-1123 label.
- `key`, if set, must be a valid ConfigMap key.

### Startup Loading

At startup, `kueue-controller-manager` handles `kubeScheduler.configMap` according to the feature gate:

- When `SchedulerLibraryIntegration` is enabled, Kueue loads the referenced ConfigMap into the scheduling simulator.
- When `SchedulerLibraryIntegration` is disabled and `kubeScheduler.configMap` is set, the reference is still validated, the ConfigMap is not fetched, and Kueue logs an info message stating that the field has no effect.

When loading the ConfigMap:

1. Fetch the ConfigMap once at startup via the Kubernetes API.
2. Read the configured data key and return an error if the ConfigMap or key is missing.
3. Decode the YAML strictly with `kube-scheduler`'s config decoder, verify it is a `KubeSchedulerConfiguration`, validate it with `kube-scheduler`'s config validator, and reject non-empty `extenders`.
4. Initialize the `scheduler-library` simulator with the loaded configuration. In Alpha, Kueue does not filter out informer-backed plugins such as `VolumeBinding` and continues using the existing fake informer factory.

### Profile routing and dual-profile interaction

- When `kubeScheduler.configMap` is unset, `FindFeasibleNodes` continues to override `schedulerName` with `feasibilityProfileScheduler` and `ScheduleWorkload` continues to override it with `placementProfileScheduler`.
- When `kubeScheduler.configMap` is set, those built-in profile overrides are bypassed. Instead, the simulator resolves `pod.Spec.SchedulerName` against the loaded profiles before evaluating feasibility or placement:
  1. Empty `schedulerName` becomes `default-scheduler`.
  2. If the name matches a loaded profile, use it.
  3. Otherwise, if `default-scheduler` is loaded, fall back to `default-scheduler`.
  4. Otherwise, pass the name through so `scheduler-library` returns a missing-profile error.

In Alpha, both `FindFeasibleNodes` and `ScheduleWorkload` use the resolved user profile as-is. Disabling `NodeResourcesFit` in a custom profile avoids `#19152` rejections during `FindFeasibleNodes` for DRA or extended resources, but it also removes `NodeResourcesFit` from `ScheduleWorkload` placement, so deep-integration users should keep `NodeResourcesFit` enabled. Supporting separate feasibility and placement profiles (or cloning profiles without `NodeResourcesFit` for feasibility) is deferred to Beta. If a Workload's PodSets use different `schedulerName` values, each pod keeps its own resolved name in `ScheduleWorkload` so `scheduler-library` evaluates it with the matching profile.

This KEP relies on `sigs.k8s.io/scheduler-library` (currently Alpha in `go.mod`), which supports in-tree plugins and multi-profile routing through `NewSchedulingSimulator` (without extenders or real informers).

### RBAC

- Grant `get` on core `configmaps` in Kueue's `manager-role` ClusterRole for both Kustomize and Helm manifests.
- Exclude `configmaps` from editor/viewer ClusterRole generation checks, since ConfigMaps are only read internally by Kueue.

### Interactions

The field is gated on `SchedulerLibraryIntegration` (Alpha). When the gate is off, validation still runs on `kubeScheduler.configMap`, and startup ignores it with a log message.

With `SchedulerLibraryDeepIntegration` and TAS, operators supplying a custom config need `GangScheduling` and `TopologyAware` enabled in their profiles.

In MultiKueue setups, this setting applies locally to each Kueue instance (typically worker clusters) running `SchedulerLibraryIntegration`. No manager-to-worker API changes are needed.

ClusterQueue and Cohort Fair Sharing are unaffected. In-simulator preemption uses the `DefaultPreemption` plugin configured in the active profile.

With `SchedulingEquivalenceHashing` enabled, two Workloads with identical pod specs can still have different feasibility if they use different `schedulerName` profiles (for example, one profile adds `NodeAffinity` `addedAffinity`). To prevent a `NoFit` on one profile from moving a fitting Workload on another profile to inadmissible, the scheduling-equivalence hash will include `schedulerName` when it is set to a non-default value. Persisted pod role hashes remain unchanged for all pods (including pods with a non-default `schedulerName`), and Workloads with an empty `schedulerName` or `default-scheduler` keep their existing equivalence hash.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes
necessary to implement this enhancement.

#### Prerequisite testing updates

None.

#### Unit tests

- `apis/config/v1beta2`: defaulting of `namespace` and `key` (`TestSetDefaults_KubeSchedulerConfigMap`).
- `pkg/config`: validation of `name`, `namespace`, and `key` (`TestValidateKubeScheduler`, including when `SchedulerLibraryIntegration` is disabled), plus YAML loading in `config_test.go`.
- `pkg/cache/scheduler/was`:
  - `TestLoadSchedulerConfigFromConfigMap`: upstream defaults, multi-profile config with `pluginConfig`, missing ConfigMap, missing key, unknown fields, invalid values, and non-empty `extenders`.
  - `TestSchedulerProfilesRouting`: `FindFeasibleNodes` and `ScheduleWorkload` routing across `default-scheduler`, a custom profile, empty `schedulerName`, and an unregistered `schedulerName`.
- `pkg/workload`: verify the scheduling-equivalence hash distinguishes non-default `schedulerName` values while keeping hashes unchanged for empty or `default-scheduler`, and confirm `pkg/util/pod` role hashes stay unchanged for all pods.
- Verify `-tags exclude_scheduler_library` still compiles cleanly.

#### Integration tests

- Start Kueue with a real `ConfigMap` containing a custom `KubeSchedulerConfiguration` (for example a `NodeAffinity` `addedAffinity` rule) and verify workload admission respects the loaded profile.
- Verify startup fails cleanly when the referenced ConfigMap is missing or contains invalid YAML.

#### e2e tests

Not required for Alpha; unit and integration tests cover ConfigMap loading, validation, and profile routing.

### Graduation Criteria

This API graduates alongside `SchedulerLibraryIntegration`.

#### Alpha

- `kubeScheduler.configMap` API, defaults, validation, startup loading, and profile routing implemented behind `SchedulerLibraryIntegration`.
- Unit and integration tests passing.
- API reference docs regenerated (`site/content/en/docs/reference/kueue-config.v1beta2.md`) and user docs with examples added under `site/content/en/docs/` (covering required feature gates, startup-only loading, and supported plugin settings).

#### Beta

- `SchedulerLibraryIntegration` enabled by default with reported Alpha bugs fixed.
- Dual-profile (`FindFeasibleNodes` vs `ScheduleWorkload`) and unsupported plugin/extender behavior finalized based on user feedback.

#### Stable

- `SchedulerLibraryIntegration` reaches GA with no open compatibility issues for custom scheduler configs.

## Implementation History

- 2026-12-11: Initial KEP draft and PoC PR (#20968).

## Drawbacks

- Grants `get` on `configmaps` to Kueue's `ClusterRole` if API-based ConfigMap reads are kept instead of a mounted file.
- Operators supplying a custom `KubeSchedulerConfiguration` must keep required simulator plugins enabled and disable informer-backed plugins that are not yet backed by real informers in the simulator.

## Alternatives

### Mounted file path (`kubeScheduler.configFile`)

Instead of reading a ConfigMap via the API server, `kubeScheduler` could take a local file path (such as `/etc/kueue/scheduler-config.yaml`) mounted into the Kueue Deployment from a ConfigMap volume. That avoids any RBAC changes and matches how Kueue loads `--config` and how `kube-scheduler` loads its own `--config`. The downside is that operators must edit the Deployment or Helm volume mounts in addition to Kueue's `Configuration`. Because `kubeScheduler` is already a nested struct, we can switch to `configFile` (or add it later as a mutually exclusive option) if reviewers prefer avoiding `configmaps` RBAC.

### Top-level `schedulerConfigMap` field

Putting `schedulerConfigMap` directly on `v1beta2.Configuration` avoids one level of nesting, but `Configuration` already groups subsystem settings into structs (`clientConnection`, `resources`, `visibilityServer`, `multiKueue`). Nesting under `kubeScheduler` matches that convention and leaves room for future simulator options.

### CLI flag (`--kube-scheduler-config`)

Kueue keeps feature configuration in `v1beta2.Configuration` rather than adding new manager flags.

### Inline `KubeSchedulerConfiguration` in Kueue `Configuration`

Embedding `KubeSchedulerConfiguration` directly in Kueue's `Configuration` YAML would tie Kueue's config API schema and generated reference docs to `kube-scheduler`'s versioned config types. Referencing a separate ConfigMap or file keeps the two schemas independent.
