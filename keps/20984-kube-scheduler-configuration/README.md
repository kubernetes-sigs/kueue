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
    - [Cluster-wide ConfigMap read permission](#cluster-wide-configmap-read-permission)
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

With `SchedulerLibraryIntegration` enabled, Kueue embeds `kube-scheduler` (through `sigs.k8s.io/scheduler-library`) to simulate pod placement during admission. Right now `pkg/cache/scheduler/was/simulator_factory.go` builds the `KubeSchedulerConfiguration` in Go with a fixed set of plugins and plugin configuration (such as `LeastAllocated` for `NodeResourcesFit`).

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
- Changing any behavior when `SchedulerLibraryIntegration` is disabled.

## Proposal

Add an optional `kubeScheduler` field to `apis/config/v1beta2.Configuration` containing a `configMap` reference (`name`, optional `namespace`, optional `key`). At startup, Kueue fetches the ConfigMap, decodes and validates the `KubeSchedulerConfiguration`, and passes it to `schedLibSimulator.NewSchedulingSimulator`.

### User Stories

#### Story 1: Matching custom plugin settings in kube-scheduler

A cluster runs `kube-scheduler` with `NodeResourcesFit` set to `MostAllocated` (or a custom `NodeAffinity` `addedAffinity`) stored in a ConfigMap `scheduler-config` in `kube-system`. The admin points Kueue at that ConfigMap so admission-time simulation uses the same scoring and filtering rules:

```yaml
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
kubeScheduler:
  configMap:
    name: scheduler-config
    namespace: kube-system
    key: config.yaml
```

#### Story 2: Multiple scheduler profiles

A cluster exposes two `kube-scheduler` profiles in one `KubeSchedulerConfiguration`: `default-scheduler` and `custom-scheduler`. Workloads pick a profile through `pod.spec.schedulerName`. Kueue loads both profiles at startup and evaluates each simulated pod against the profile it requests.

### Notes/Constraints/Caveats

By default, OSS Kueue builds two internal profiles (`#19152`): `feasibilityProfileScheduler` for `FindFeasibleNodes` (without `NodeResourcesFit`, so DRA and extended resources are not rejected early) and `placementProfileScheduler` for `ScheduleWorkload` (with `NodeResourcesFit`, `TopologyAware`, and `DefaultPreemption`). Standard `kube-scheduler` defaulting enables `NodeResourcesFit` on user-supplied profiles. See [Profile routing and dual-profile interaction](#profile-routing-and-dual-profile-interaction) below.

Today `newWASSimulatorFactory` backs `NewSchedulingSimulator` with a fake `SharedInformerFactory` (`fake.NewClientset()`) so the simulator does not open extra API watches. Informer-backed plugins such as `VolumeBinding` will not see cluster PVCs or PVs unless disabled in the supplied configuration (or until real informers are wired in).

`schedLibSimulator.NewSchedulingSimulator` currently forwards `cfg.Profiles` and `cfg.Parallelism`, not `cfg.Extenders`. Any `extenders` entry in the ConfigMap will have no effect until `scheduler-library` supports extenders or Kueue rejects non-empty `extenders` at startup.

### Risks and Mitigations

#### Cluster-wide ConfigMap read permission

Allowing `kubeScheduler.configMap.namespace` to point to any namespace requires `get` on `configmaps` in Kueue's `ClusterRole` (`manager-role`). Only `get` is granted (no `list` or `watch`). If reviewers prefer avoiding cluster-wide `configmaps` RBAC, we can either restrict the ConfigMap to Kueue's own namespace with a namespaced `Role`, or switch to a mounted file path (`kubeScheduler.configFile`, see [Alternatives](#alternatives)).

#### Invalid or incompatible scheduler configuration

A typo or unknown plugin argument in the ConfigMap could silently alter scheduling decisions. Kueue decodes the YAML with `k8s.io/kubernetes/pkg/scheduler/apis/config/scheme`'s strict `UniversalDecoder` and runs `validation.ValidateKubeSchedulerConfiguration`. Missing ConfigMaps, missing keys, decode errors, or validation failures stop Kueue startup immediately.

## Design Details

### API

Add `KubeScheduler` to `Configuration` in `apis/config/v1beta2/configuration_types.go`:

```go
type Configuration struct {
    // ... existing fields ...

    // KubeScheduler configures kube-scheduler integration options.
    // This is an alpha-level field and requires the SchedulerLibraryIntegration
    // feature gate.
    // +optional
    KubeScheduler *KubeSchedulerOptions `json:"kubeScheduler,omitempty"`
}

// KubeSchedulerOptions configures the kube-scheduler library integration.
type KubeSchedulerOptions struct {
    // ConfigMap references a ConfigMap containing a KubeSchedulerConfiguration
    // YAML document used by the scheduling simulator.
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

In `apis/config/v1beta2/defaults.go`, when `cfg.KubeScheduler` and `cfg.KubeScheduler.ConfigMap` are non-nil:

- `Namespace` defaults to `*cfg.Namespace`.
- `Key` defaults to `"config.yaml"` (`DefaultKubeSchedulerConfigMapKey`).

In `pkg/config/validation.go`, when `cfg.KubeScheduler` and `cfg.KubeScheduler.ConfigMap` are non-nil:

- `name` is required and must pass `IsDNS1123Subdomain`.
- `namespace`, if set, must pass `IsDNS1123Label`.
- `key`, if set, must pass `IsConfigMapKey`.

### Startup Loading

In `cmd/kueue/app/server.go`:

- When `SchedulerLibraryIntegration` is enabled, pass `was.WithSchedulerConfigMap(cfg.KubeScheduler.ConfigMap)` to `was.NewWASSimulatorFactory`.
- When `SchedulerLibraryIntegration` is disabled and `kubeScheduler.configMap` is set, log an info message stating that the field has no effect.

In `pkg/cache/scheduler/was/simulator_factory.go`:

1. Create a typed Kubernetes client from `restConfig` and fetch the ConfigMap once at startup.
2. Read `cm.Data[key]` and return an error if the ConfigMap or key is missing.
3. Decode the YAML with `scheme.Codecs.UniversalDecoder().Decode`, verify the result is `*schedulerconfig.KubeSchedulerConfiguration`, set `cfg.APIVersion = gvk.GroupVersion().String()`, and run `validation.ValidateKubeSchedulerConfiguration(cfg)`.
4. Pass `cfg` to `newWASSimulatorFactory(ctx, restConfig, cfg)`, which constructs `schedLibSimulator.SchedulingSimulator` (added in `#18225`).

### Profile routing and dual-profile interaction

In `pkg/cache/scheduler/was/scheduler_simulator.go`:

- When `kubeScheduler.configMap` is unset, `FindFeasibleNodes` continues to use `feasibilityProfileScheduler` and `ScheduleWorkload` continues to use `placementProfileScheduler`.
- When `kubeScheduler.configMap` is set, `wasSimulator` stores the loaded profile names (`customProfiles`) and resolves `pod.Spec.SchedulerName` before calling `CanSchedulePod` or `ScheduleWorkload`:
  1. Empty `schedulerName` becomes `default-scheduler`.
  2. If the name is in `customProfiles`, use it.
  3. Otherwise, if `default-scheduler` is in `customProfiles`, fall back to `default-scheduler`.
  4. Otherwise, pass the name through so `scheduler-library` returns a missing-profile error.

Open question for review: should `FindFeasibleNodes` run the user's profile as-is, or should Kueue derive a feasibility clone of each user profile with `NodeResourcesFit` disabled to preserve `#19152` for DRA and extended resources?

### RBAC

- Add `// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get` in `pkg/config/config.go`.
- Regenerate `config/components/rbac/role.yaml` and update `charts/kueue/templates/rbac/role.yaml` to match.
- Add `/configmaps` to `excluded_resources` in `hack/testing/rbac/verify.sh` because ConfigMaps are only read internally by Kueue and do not need editor or viewer ClusterRoles.

### Interactions

The field is gated on `SchedulerLibraryIntegration` (Alpha). When the gate is off, validation still runs on `kubeScheduler.configMap`, and startup ignores it with a log message.

With `SchedulerLibraryDeepIntegration` and TAS, operators supplying a custom config need `GangScheduling` and `TopologyAware` enabled in their profiles.

In MultiKueue setups, this setting applies locally to each Kueue instance (typically worker clusters) running `SchedulerLibraryIntegration`. No manager-to-worker API changes are needed.

ClusterQueue and Cohort Fair Sharing are unaffected. In-simulator preemption uses the `DefaultPreemption` plugin configured in the active profile.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes
necessary to implement this enhancement.

#### Prerequisite testing updates

None.

#### Unit tests

- `apis/config/v1beta2`: defaulting of `namespace` and `key` (`TestSetDefaults_KubeSchedulerConfigMap`).
- `pkg/config`: validation of `name`, `namespace`, and `key` (`TestValidateKubeScheduler`), plus YAML loading in `config_test.go`.
- `pkg/cache/scheduler/was`:
  - `TestLoadSchedulerConfigFromConfigMap`: upstream defaults, multi-profile config with `pluginConfig`, missing ConfigMap, missing key, unknown fields, and invalid values.
  - `TestSchedulerProfilesRouting`: `FindFeasibleNodes` and `ScheduleWorkload` routing across `default-scheduler`, a custom profile, empty `schedulerName`, and an unregistered `schedulerName`.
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
- API reference docs regenerated (`site/content/en/docs/reference/kueue-config.v1beta2.md`).

#### Beta

- Dual-profile (`FindFeasibleNodes` vs `ScheduleWorkload`) and unsupported plugin/extender behavior finalized based on user feedback.
- User documentation added under `site/content/en/docs/`.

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
