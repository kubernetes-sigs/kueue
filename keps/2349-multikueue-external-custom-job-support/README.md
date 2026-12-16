# KEP-2349: MultiKueue external custom Job support

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [Terminology](#terminology)
  - [User Stories](#user-stories)
    - [Story 1: Tekton PipelineRuns cannot run through MultiKueue](#story-1-tekton-pipelineruns-cannot-run-through-multikueue)
    - [Story 2: a custom Job without <code>spec.managedBy</code> needs a Kueue fork to use MultiKueue](#story-2-a-custom-job-without-specmanagedby-needs-a-kueue-fork-to-use-multikueue)
    - [Story 3: an external Job controller needs to know which worker cluster was chosen](#story-3-an-external-job-controller-needs-to-know-which-worker-cluster-was-chosen)
  - [Constraints](#constraints)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [Risks](#risks)
    - [Mitigations](#mitigations)
    - [A Job can run twice if its own controller also runs on the manager cluster](#a-job-can-run-twice-if-its-own-controller-also-runs-on-the-manager-cluster)
    - [Jobs are not created, or are created on the wrong cluster, if the external Job controller is wrong](#jobs-are-not-created-or-are-created-on-the-wrong-cluster-if-the-external-job-controller-is-wrong)
    - [The external Job controller can read worker cluster credentials](#the-external-job-controller-can-read-worker-cluster-credentials)
- [Design Details](#design-details)
  - [Configurable MultiKueue Adapters](#configurable-multikueue-adapters)
    - [Job Flow for the Generic Adapter](#job-flow-for-the-generic-adapter)
  - [Controller type for external frameworks](#controller-type-for-external-frameworks)
    - [API](#api)
    - [Validation](#validation)
    - [Handling](#handling)
    - [Interactions with other features](#interactions-with-other-features)
    - [Job flow for the External controller type](#job-flow-for-the-external-controller-type)
    - [Requirements for the external Job controller](#requirements-for-the-external-job-controller)
    - [Reaching the worker cluster](#reaching-the-worker-cluster)
  - [Test Plan](#test-plan)
      - [Prerequisite testing updates](#prerequisite-testing-updates)
    - [Unit Tests](#unit-tests)
    - [Integration tests](#integration-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha](#alpha)
    - [Beta](#beta)
    - [GA](#ga)
    - [External controller type](#external-controller-type)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary
This KEP introduces a mechanism to support MultiKueue for custom Jobs. This is achieved by introducing a configurable system that allows administrators to choose between a built-in generic MultiKueue adapter or an external controller for managing custom job types.

## Motivation

Many Kueue adopters have specific CustomResources which might not be public.
Kueue should give a possibility to manage such custom Jobs across multiple clusters.

### Goals

Give a possibility for external controllers to manage custom Jobs in a MultiKueue environment.

- Run custom Jobs that fit the built-in generic adapter with configuration only.
- Run custom Jobs that do not fit the generic adapter, such as Jobs without `spec.managedBy`
  or a status subresource, with an external Job controller and the one built-in MultiKueue admission check.

### Non-Goals

This KEP does not aim to generalize the Workload synchronization mechanism for kueue-external-controller.
Even after this feature is supported, the Workload resource synchronization is handled by kueue-controller-manager (MultiKueue).

This KEP does not provide a Go library for external Job controllers.
An external Job controller is written against the Workload API.

## Proposal

This KEP proposes extending MultiKueue to support custom jobs through a configurable mechanism. Administrators will be able to define, for each custom job type (identified by its GroupVersionKind), whether it should be handled by a built-in generic adapter or by an external, multi-cluster-aware controller.

This configuration will be managed via a configmap. Based on this configuration, MultiKueue will either use its generic adapter for a given GVK or expect an external controller to manage the job's lifecycle across clusters, in which case the external controller creates the Job on the worker and copies its status back,
while MultiKueue syncs the `Workload` object and deletes the origin-labeled worker Job on eviction or deletion.

### Terminology

- **External Job controller**: a controller, not part of Kueue, that runs on the manager cluster
  and knows how to run one custom Job type on worker clusters.
  It is supplied by the owner of that Job type.

### User Stories

#### Story 1: Tekton PipelineRuns cannot run through MultiKueue

As a cluster administrator I would like to have the ability to schedule Jobs
which aren't natively supported by Kueue, eg Tekton.

```yaml
multiKueue:
  externalFrameworks:
  - name: "PipelineRun.v1.tekton.dev"
```

#### Story 2: a custom Job without `spec.managedBy` needs a Kueue fork to use MultiKueue

As the owner of a custom Job type, I cannot add `spec.managedBy` or a status subresource to my CRD.
The generic adapter rejects my Jobs, so today I maintain a fork of Kueue with my own adapter.
I want to write an external Job controller that creates my Job on the worker cluster and copies its status back,
while MultiKueue keeps choosing the worker cluster.

```yaml
multiKueue:
  externalFrameworks:
  - name: "MyJob.v1.example.com"
    controllerType: External
```

This needs the `MultiKueueExternalControllerType` feature gate, which is disabled by default in Alpha.

#### Story 3: an external Job controller needs to know which worker cluster was chosen

As the author of an external Job controller, I want MultiKueue to tell me the selected worker cluster,
so that I create my Job there and nowhere else.
I read it from the local Workload:

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: Workload
status:
  clusterName: worker1
```

### Constraints

- Fixed Transformation: The generic adapter is limited to a fixed, non-configurable transformation logic.

### Risks and Mitigations

#### Risks

 Configmaps are unstructured by default. They don't provide validation by default unlike CRD. User could make typo mistakes or give invalid syntax in configmap.

#### Mitigations

Configmaps that are not correct should be logged with errors like "Invalid GVK format". We could have a CLI command to validate the adapter logic.

#### A Job can run twice if its own controller also runs on the manager cluster

With `controllerType: External`, Kueue does not check `spec.managedBy` on the local Job.
When the admission check is Ready, the Job type's Kueue integration on the manager unsuspends the local Job,
as it does for any admitted Job.
If the Job type's own controller runs on the manager cluster, the Job runs there as well as on the worker.
The documentation will say that the external Job controller is responsible for preventing this,
for example by not running the Job type's own controller on the manager cluster.

#### Jobs are not created, or are created on the wrong cluster, if the external Job controller is wrong

MultiKueue marks the admission check Ready when the worker admits the Workload,
whether or not the external Job controller has created the Job.
A missing or slow external Job controller leaves the Workload admitted with no Job running.
This affects only Jobs of the GVK the administrator configured as `External`.

#### The external Job controller can read worker cluster credentials

To reach a worker, the external Job controller reads the same credentials as MultiKueue
(see [Reaching the worker cluster](#reaching-the-worker-cluster)).
For `Secret` locations it needs read access to Secrets in the Kueue namespace,
which hold the credentials of every worker cluster.
The documentation will recommend a Role limited to the Secrets named in MultiKueueCluster objects,
or ClusterProfiles, which do not need Secret access in the Kueue namespace.

## Design Details

### Configurable MultiKueue Adapters

To support external frameworks, the MultiKueue configuration API will be extended. Administrators will be able to list custom job GVKs that should be handled by a built-in generic adapter.

The following definitions will be added to the `apis/config/v1beta1` package:

```go
// MultiKueue specifies the multikueue configuration options.
type MultiKueue struct {
   .....
	// ExternalFrameworks is the list of the external frameworks to be supported by the generic MultiKueue adapter.
	// +optional
	ExternalFrameworks []MultiKueueExternalFramework `json:"externalFrameworks,omitempty"`
}

// MultiKueueExternalFramework defines a framework that is not built-in.
type MultiKueueExternalFramework struct {
	// Name is the GVK of the resource that are
    // is managed by external controllers
    // the expected format is `Kind.version.group.com`.
	Name string `json:"name"`
}
```

This change will be reflected in the `kueue-manager-config` configmap.

Example YAML configuration:

```yaml
     # In the multiKueue Kueue Config
     multiKueue:
       externalFrameworks:
         - name: "PipelineRun.v1.tekton.dev"
```

For every entry in `multiKueue.externalFrameworks`, we register a generic MultiKueue adapter. This adapter performs a default set of operations to manage the job on a worker cluster. It assumes a `.spec.managedBy` field in the custom job and will handle removing it before creation on the worker, as well as syncing the `/status` field back from the worker to the management cluster.

The adapter implements the [MultiKueueAdapter interface](https://github.com/kubernetes-sigs/kueue/blob/22e4502335b0116300b3dcc63d237cf8b7ac759a/pkg/controller/jobframework/interface.go#L235C5-L235C6) as follows:
- *IsJobManagedByKueue*: Reads the local job object and uses a default JSONPath (`.spec.managedBy`) to verify it's managed by MultiKueue.
- *SyncJob (Create)*: Clones the local job object, removes the `.spec.managedBy` field, adds the standard MultiKueue labels (`prebuilt-workload`, `multikueue-origin`), and creates the resulting object on the worker cluster.
- *SyncJob (Status Sync)*: Fetches the local and remote job objects and syncs the `/status` field from the remote object to the local one.

A significant benefit of this approach is the potential to replace the implementation of several built-in adapters (e.g., `JobSet`, `RayJob`, `RayCluster`) by registering the generic adapter for their GVKs. This would lead to a reduction in specialized code and improve maintainability.

However, the generic adapter is not a universal solution. It cannot replace adapters for workloads that have unique lifecycle management mechanisms. This is important for maintainers of external frameworks to consider when choosing an implementation path. Notable exceptions include:

- **Job**: The current adapter relies on the `MultiKueueBatchJobWithManagedBy` environment variable. This is a temporary limitation until the `JobManagedBy` feature in Kubernetes reaches General Availability.
- **Pod**: The Pod adapter uses `schedulingGates` instead of the `managedBy` field. Extending the generic adapter to support this mechanism is out of scope for this KEP.

#### Job Flow for the Generic Adapter
   1. User: Submits the custom job (e.g., PipelineRun) with `queue-name` and `managedBy` fields to the management cluster.
   2. An external controller creates a `Workload` object for the job.
   3. MultiKueue admits the workload once quota is available in a worker, assigning it to that worker cluster.
   4. MultiKueue's Generic Adapter clones the job, applies default transformations (like removing `managedBy`), and creates it on the worker cluster.
   5. The Generic Adapter periodically fetches the job's status from the worker and applies it to the original job on the management cluster.
   6. When the original job is deleted, the MultiKueue adapter removes the corresponding job from the worker cluster.

### Controller type for external frameworks

Each entry in `multiKueue.externalFrameworks` gets a controller type.
`Generic` keeps the behavior described above.
`External` leaves creating the Job on the worker cluster, and copying its status back, to an external Job controller.

#### API

```go
// MultiKueueControllerType selects which component runs a custom Job on worker clusters.
type MultiKueueControllerType string

const (
	// MultiKueueControllerTypeGeneric means the built-in generic MultiKueue adapter
	// creates the Job on the worker cluster and copies its status back.
	MultiKueueControllerTypeGeneric MultiKueueControllerType = "Generic"
	// MultiKueueControllerTypeExternal means an external Job controller
	// creates the Job on the worker cluster and copies its status back.
	MultiKueueControllerTypeExternal MultiKueueControllerType = "External"
)

// MultiKueueExternalFramework defines a framework that is not built-in.
type MultiKueueExternalFramework struct {
	// Name is the GVK of the resource that are
	// managed by external controllers
	// the expected format is `kind.version.group`.
	Name string `json:"name"`

	// ControllerType selects which component runs Jobs of this GVK on worker clusters.
	// "Generic" uses the built-in generic MultiKueue adapter, which requires
	// `spec.managedBy` and the status subresource on the Job.
	// "External" means an external Job controller creates the Job on the worker cluster
	// and copies its status back; MultiKueue dispatches and syncs the Workload,
	// and deletes the worker Job when the Workload is evicted or deleted.
	// Defaults to "Generic" when unset.
	// +optional
	ControllerType MultiKueueControllerType `json:"controllerType,omitempty"`
}
```

#### Validation

The Kueue configuration is rejected, and kueue-controller-manager does not start, when:

- `controllerType` is set to a value other than `Generic` or `External`;
- `controllerType` is `External` and the `MultiKueueExternalControllerType` feature gate is disabled;
- `controllerType` is `External` and the `MultiKueueAdaptersForCustomJobs` feature gate is disabled.

The field is read at startup. Changing it takes a restart of kueue-controller-manager.

#### Handling

For `Generic`, nothing changes.

For `External`, MultiKueue:

- treats the local Job as managed by Kueue without reading `spec.managedBy`;
- does not create or update the Job on the worker cluster, and does not copy the Job status;
- still copies the Workload to the worker clusters, selects one, and sets the local Workload's
  `status.clusterName` and admission check state when the worker admits it;
- still deletes the worker Job when it removes the Workload copy because the Workload was evicted,
  moved to another cluster, or deleted, and in periodic garbage collection.
  It deletes only a Job with the manager Job's name and namespace
  and the `kueue.x-k8s.io/multikueue-origin` label of this manager;
- does not delete the worker Job after the Job finishes.
  It removes only the Workload copy, so the external Job controller can still copy the final status.

Users see the same Workload conditions, events and metrics as for the `Generic` type.

If either feature gate is disabled while an entry has `controllerType: External`,
kueue-controller-manager does not start (see Validation).
Falling back to `Generic` would make MultiKueue and the external Job controller both create the Job.

#### Interactions with other features

- `MultiKueueAdaptersForCustomJobs` (Beta, enabled by default): `External` entries need it,
  because adapters for custom Jobs are registered only when it is enabled.
- Elastic Workloads (`ElasticJobsViaWorkloadSlices`): not covered in Alpha.
  The `External` type is tested only with Workloads that are not elastic.

#### Job flow for the External controller type

1. A user submits a custom Job with the `kueue.x-k8s.io/queue-name` label on the manager cluster.
2. The Job type's Kueue integration creates a Workload for it.
3. MultiKueue copies the Workload to the worker clusters.
   When a worker admits it, MultiKueue sets the local Workload's `status.clusterName` and marks the admission check Ready.
4. The external Job controller creates the Job on that worker cluster,
   with the same name and namespace as the manager Job,
   the `kueue.x-k8s.io/queue-name` label copied from the manager Job,
   the `kueue.x-k8s.io/prebuilt-workload-name` label set to the Workload name,
   and the `kueue.x-k8s.io/multikueue-origin` label copied from the Workload copy on the worker.
   The `queue-name` label is needed because with the default `manageJobsWithoutQueueName: false`
   the worker's Kueue ignores a Job without it.
   The generic adapter gets these labels by cloning all labels of the manager Job.
5. The worker's Kueue admits the Job through the copied Workload.
6. The external Job controller copies the Job status from the worker to the manager cluster.
7. When the Job finishes, MultiKueue copies the Finished condition to the local Workload
   and removes the Workload copy from the worker.
8. The external Job controller copies the final Job status, then deletes the Job on the worker.

#### Requirements for the external Job controller

- Create the Job only on the cluster named in `status.clusterName`, after the admission check is Ready.
- Give the worker Job the manager Job's name and namespace, and the three labels from step 4.
  MultiKueue finds the worker Job by that name when it deletes it.
- Copy status from the worker Job to the manager Job.
- After the Job finishes, delete the worker Job once its final status is copied.
- Delete a worker Job it created whose Workload copy no longer exists, unless the local Workload is Finished,
  for example one created just after an eviction.
  MultiKueue garbage collection cannot find such a Job, because it starts from the Workload copies.
  When the local Workload is Finished, the copy is gone by design, and the previous rule applies instead.
- Do not let the Job run on the manager cluster.
- Install the Job type's Kueue integration on the worker clusters, as for the `Generic` type.

#### Reaching the worker cluster

`status.clusterName` is the name of a MultiKueueCluster object.
The external Job controller reads that object and connects the way MultiKueue does:

- `kubeConfig` with `locationType: Secret`: it reads the `kubeconfig` key of that Secret in the Kueue namespace.
- `clusterProfileRef`: it reads the ClusterProfile and gets credentials through a credential provider,
  as MultiKueue does.
- `kubeConfig` with `locationType: Path`: the file is on the kueue-controller-manager's disk.
  The external Job controller must mount the same file; otherwise this location is not supported for `External`.

The origin value comes from the `kueue.x-k8s.io/multikueue-origin` label on the Workload copy in the worker,
so the external Job controller does not need to read the Kueue configuration.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.
- We will test the configmap parsing and validation logic.
- We will test the generic adapter logic.

##### Prerequisite testing updates

#### Unit Tests

Target is to keep same level or increase the coverage for all of the modified packages.
Cover the critical part of newly created code.

- `<package>`: `<date>` - `<test coverage>`

#### Integration tests

- A test will be added that creates a `ConfigMap` with rules for a mock GVK.
- We will then create a `Workload` for that mock GVK and verify that the reconciler correctly applies the creation and status sync logic for the generic adapter.
- A test will verify that a `Workload` for an unconfigured GVK is correctly rejected.

For `controllerType: External`:

| Behavior | Level |
|---|---|
| `controllerType` values and both feature gate checks are validated | unit |
| the local Job is treated as managed by Kueue without `spec.managedBy` | unit |
| MultiKueue copies the Workload and sets `status.clusterName`, but creates no Job on the worker | integration |
| on eviction, MultiKueue deletes the worker Job with the manager Job's name and its origin label, and leaves one without the label | integration |
| after the Job finishes, MultiKueue removes the Workload copy but keeps the worker Job | integration |
| after the Job finishes, the worker Job stays until the test controller copies the final status, even when that copy is delayed | integration |
| `Generic` entries behave as before when the gate is enabled | integration |

The integration tests play the external Job controller in the test code.
There are no e2e tests in Alpha, because they would need a real external Job controller.

### Graduation Criteria

#### Alpha
- **Milestone:** v0.14
- **Feature Gate:** `MultiKueueAdaptersForCustomJobs`
- Implementation is behind a feature gate.
- The generic adapter for custom jobs is implemented.

#### Beta
- **Milestone:** v0.15
- All major reported bugs are fixed.
- The feature gate is enabled by default.
- Re-evaluate the need for supporting custom patches (for different placement of managedBy or status).
- Re-visit whether support for specifying location of managedBy field is required.
- Re-evaluate the need for ControllerType field under External Frameworks struct

#### GA

- All reported bugs are fixed.
- The feature gate is removed.

#### External controller type

The `External` controller type has its own feature gate, `MultiKueueExternalControllerType`,
and graduates separately.

- **Alpha (v0.22):** the gate is disabled by default.
  The `External` type, its validation, and the documentation for external Job controller authors are in place.
- **Beta:** the gate is enabled by default.
  At least one external Job controller has been run with it and its reported bugs are fixed.
  Must-have: decide whether the admission check turns Ready only after the Job exists on the worker.
  If Ready waits for the Job, add tests that Ready is set only after the worker Job exists.
  If Ready stays independent of the Job, document how users detect an admitted Workload with no Job
  and release its quota, and add tests for that path.
- **GA:** the gate is removed.


## Implementation History

* 2024-06-20 First draft
* 2025-07-15 Second draft
* 2025-11-11 Beta graduation
* 2026-12-17 Third draft: add `controllerType: External`


## Drawbacks


## Alternatives

1. Dedicated API for MultiKueue communication between admission check controller and abstraction layer controller.

Reasons to defer:
- overall complexity, requires a communication protocol like gRPC between MultiKueue AdmissionChecks and external controllers. 
- more difficult to debug as multiple layers are involved.
- requires to maintain compatibility between independently compiled binaries.

2. Don't do any code changes, a custom controller can: Instead of having MultiKueue cluster associated with controller name, change the Multikueue cluster status to use a custom active condition for old controllers (controller name) that use it.

Reasons to defer:
- The complexity of the external controllers which now need to essentially do the role of the MultiKueue Admission Checks, eg. managing the AC state, loading and using secrets

3. Introduce ability to create Multikueue Admission Check controllers with custom set of adapters.

Reasons to defer:
- it is much harder to use by users as they need to enlist multiple MultiKueue Amission Checks per CQ as initially proposed in https://github.com/kubernetes-sigs/kueue/pull/2458/files#diff-359284c3c284a904713acde8d57992e7dd5020400b955f25b990b7a35b712ae4R173-R175
- The external admission checks would need to largely repeat the code of the MultiKueue built-in controller
- Since the solution involves another big controller it is harder to maintain

4. Using AppWrapper: Using AppWrapper was considered as an alternative. However, this approach has several drawbacks for certain loads.

Reasons to defer:
   - Job requiring status synchronization: There is no out-of-the-box way to propagate the status of the wrapped resource from the worker cluster back to the management cluster. This would require writing a custom controller to handle status synchronization.
   - Abstraction Layer: It introduces an additional layer of abstraction. Users would need to wrap their custom resources (like Tekton PipelineRun) in an AppWrapper, which complicates the user experience.
   - PodSpec Requirement: AppWrapper might not be suitable for all custom resources, especially those that do not expose a PodSet in their spec.
   - Complexity: While a controller could be built to address some of these issues, it would increase the complexity of the overall solution, particularly for CI/CD use cases.

5. Two boolean fields instead of a controller type

Add `disableSyncing` (skip creating and syncing the Job on the worker)
and `managedByKueue` (treat the Job as managed by Kueue without `spec.managedBy`)
to each external framework entry.

Reasons to defer:
- The two fields are only useful together: a Job without `spec.managedBy` that MultiKueue syncs cannot work.
- An enum leaves room for another controller type later; two booleans do not.
- The `External` controller type covers both cases with one field.
