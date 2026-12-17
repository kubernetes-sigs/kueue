## v0.20.11

Changes since `v0.20.10`:

## Actions Required Before Upgrading

### (No, really, you MUST read this before you upgrade)

- **Minor releases:** Review the `.0` release notes for each new minor version you cross; see: [`v0.19.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.19.0), [`v0.20.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.0).
- **Patch releases:** Review the patch release notes leading up to this version, but *only* within this minor release line; see: [`v0.20.1`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.1), [`v0.20.2`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.2), [`v0.20.3`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.3), [`v0.20.4`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.4), [`v0.20.5`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.5), [`v0.20.6`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.6), [`v0.20.7`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.7), [`v0.20.8`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.8), [`v0.20.9`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.9), [`v0.20.10`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.10).

## Changes by Kind

### Feature

- Temporarily reintroduce the `SchedulerLongRequeueInterval` feature gate, allowing to extend the inadmissible workload requeue interval to a fixed 10s. Users of the feature gate still have to migrate to `ConfigurableInadmissibleWorkloadRequeuer` in Kueue 0.21. (#20919, @kshalot)

### Bug or Regression

- CLI: Fixed a bug where `kueuectl list workload` failed when the user had no access to the ClusterQueue pendingworkloads visibility endpoint. The command now lists workloads with an empty `POSITION IN QUEUE` column and prints a warning. (#21217, @DevaanshPathak)
- CLI: Fixed a bug where the JOB TYPE column of `kueuectl list workload` omitted the API group, for example showing `job` instead of `job.batch`. (#20945, @boaz2026)
- ConfigurablePreemptions: Kueue now retries inadmissible workloads when their ClusterQueue adds, removes, or changes its PreemptionConfig reference. (#21190, @iluv7)
- FairSharing: Fix non-deterministic preemption victim selection with AdmissionFairSharing when the classical preemption candidate order cache is disabled. (#21051, @chengjoey)
- Fixed classical preemption missing a valid combination of same-queue preemption and cohort quota reclamation when the preempting ClusterQueue was already at nominal quota. (#21159, @iluv7)
- JobFramework: Fixed a bug where Kueue kept retrying a job start, and kept its quota, when the API server rejected the start as invalid, for example when Pod template annotations exceeded the size limit. The Workload now finishes with reason FailedToStart. Pod groups and other composable jobs keep the previous behavior. (#21185, @liurenzhang)
- KueuePopulator: Fixed a bug where a ClusterQueue without a namespaceSelector was treated as matching all namespaces instead of none, so LocalQueues were created for a ClusterQueue that admits no Workloads from those namespaces. (#21131, @dundysm)
- KueueViz: Fixed a bug where the Workloads page always showed "No" in the Preempted column and "N/A" in the Preemption Reason column, even for preempted workloads. (#21128, @unaimeds)
- MultiKueue & TAS: Fixed a bug where a ClusterQueue with a MultiKueue AdmissionCheck reported `Active` with reason `Ready` when the Topology of its TAS flavor was missing on the manager cluster, even though it could not admit any Workload. The ClusterQueue now reports `TopologyNotFound`. (#21166, @nikhil3495)
- MultiKueue: Allow quota release and reset member Pod status on the manager when a Pod group workload is evicted. (#21039, @vic-comm)
- MultiKueue: Fixed a bug where Kueue could suspend a running child job, such as the RayCluster of an autoscaled RayJob, on a worker cluster during a workload-slice replacement when `SkipChildJobSuspension` was disabled. `MultiKueueRayInTreeAutoscaling` no longer requires `SkipChildJobSuspension`. (#21172, @kevin85421)
- Pod, AppWrapper and Kubeflow Jobs: Fixed a bug where a suspended job could change its `kueue.x-k8s.io/max-exec-time-seconds` label to an invalid value, such as `0`, and then run without a maximum execution time. (#21145, @mbobrovskyi)
- PriorityBooster: Fixed a bug where the controller could overwrite a manually set priority-boost annotation if a Workload moved out of scope during reconciliation. The controller now emits PriorityBoostSet and PriorityBoostCleared only after the update succeeds. (#21062, @rishabhraj1572)
- ProvisioningRequest: Fixed a bug where, with `podSetMergePolicy` set, only the first PodSet of each merged group got the ProvisioningRequest annotations and the `podSetUpdates` node selector, so Pods of the other PodSets could schedule outside the provisioned capacity. (#21025, @thc1006)
- Scheduling: Fixed a bug where a ClusterQueue with `stopPolicy: Hold`, or one being deleted, kept the quota its Workloads borrowed from the cohort, so other ClusterQueues could not reclaim it by preemption. (#19068, @lkhun9311)
- Scheduling: Fixed a bug where a Workload waiting for its requeue backoff could be admitted before the backoff ended when its LocalQueue or ClusterQueue was added, for example after a Kueue restart. (#21154, @Jssim710)
- Scheduling: Fixed a bug where a `Workload` whose preemption gate opened while inflight in a scheduling cycle could be requeued as inadmissible and remain stuck until another cluster event occurred. (#21256, @kevin85421)
- Scheduling: Treat deleted workloads (`deletionTimestamp !=0`) as not admissible. This fixes an issue where a deleted workload waiting for its finalizers to finish could trigger unnecessary preemptions or take up quota. (#21283, @kshalot)
- TAS: Fixed a bug where balanced placement could assign fewer Pods than the PodSet count for a PodSet with a preferred topology and multi-layer slice constraints. (#21267, @dundysm)
- Workload: Fixed a bug where, with the `WorkloadValidationForPodSetMetadata` feature gate enabled (the default), a Workload that already stored invalid labels or annotations in its PodSet templates could not be evicted or deactivated, and stayed in Terminating after deletion. Kueue now validates that metadata on update only when it changes. (#21033, @panyuti-ai)

### Other (Cleanup or Flake)

- MultiKueue: optimize performance of working with multi-workload Jobs, such as LWS, by only triggering SyncJob for one of them. (#21230, @mbobrovskyi)
- TAS: Reduced scheduling cycle latency when `TASResidualPodAccounting` is enabled and many TAS Pods are bound, by updating the residual Pod usage on Pod and Workload events instead of checking every bound Pod in each cycle. (#21029, @laxmi-333)

## v0.20.10

Changes since `v0.20.9`:

## Actions Required Before Upgrading

### (No, really, you MUST read this before you upgrade)

- **Minor releases:** Review the `.0` release notes for each new minor version you cross; see: [`v0.19.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.19.0), [`v0.20.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.0).
- **Patch releases:** Review the patch release notes leading up to this version, but *only* within this minor release line; see: [`v0.20.1`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.1), [`v0.20.2`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.2), [`v0.20.3`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.3), [`v0.20.4`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.4), [`v0.20.5`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.5), [`v0.20.6`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.6), [`v0.20.7`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.7), [`v0.20.8`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.8), [`v0.20.9`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.9).

- Helm: Fixed `helm upgrade --reuse-values` keeping the previous release's image tags for the Kueue, KueueViz, Kueue Populator and Kueue Priority Booster images. The images now follow the chart's `appVersion` unless an image tag is set.                                                                                                                                                                                                                       
                                                                                                                                                                                                                                       
  If your release was installed from a chart published before this fix, `--reuse-values` keeps the old image tags. For the first upgrade, use `--reset-then-reuse-values` or set the image tags explicitly. (#20324, @mbobrovskyi)
 - Kueue-priority-booster: Fixed a bug where a negative `timeSharing.negativeBoost` raised the priority of admitted Workloads instead of lowering it. The booster now fails to start when `timeSharing.negativeBoost` is negative.
  
  If your kueue-priority-booster configuration sets a negative `timeSharing.negativeBoost`, change it to the positive value (for example, `-100000` to `100000`) before upgrading. (#20651, @boaz2026)
 - SparkApplication: Kueue now includes inline driver and executor template init containers in quota reservations for Spark 3.0 and later.
  
  Check available quota before upgrading, as new or readmitted applications may remain pending if the corrected requests exceed available quota. If a template init container was identical to a role-level one at admission, a running application can keep its previous reservation after the template request changes until the application restarts. (#20350, @rishabhraj1572)
 - WaitForPodsReady: Fixed a bug where adding `kueue.x-k8s.io/queue-name` did not check an unchanged `kueue.x-k8s.io/wait-for-pods-ready` annotation against `waitForPodsReady.maxTimeoutOnWorkload`, so an unmanaged RayJob, RayCluster, RayService, or SparkApplication could become managed with `timeoutSeconds` or `recoveryTimeoutSeconds` above the maximum.
  Before adding `kueue.x-k8s.io/queue-name` to an existing object whose annotation exceeds `waitForPodsReady.maxTimeoutOnWorkload`, lower `timeoutSeconds` and `recoveryTimeoutSeconds` to that maximum, or raise the configuration. This applies when `WorkloadLevelWaitForPodsReady` is enabled. An unchanged annotation on an object that already has a queue-name label is still accepted. (#20327, @HarshithaMS005)
 
## Changes by Kind

### Feature

- Deployment: Allowed adding the `kueue.x-k8s.io/priority-class` label to a running Deployment. Removing the label is still rejected. (#20809, @kshalot)
- Scheduling: Improved classical preemption performance when selecting candidates from many ClusterQueues with the candidate-order cache enabled. (#20796, @fat-catTW)
- WorkloadPriorityClass: With the `JobsWatchWorkloadPriorityClasses` feature gate (Beta, enabled by default), Kueue reconciles the jobs that name a WorkloadPriorityClass when that class is created, so a job created before its class no longer waits up to about 17 minutes for its Workload. (#20564, @thc1006)

### Bug or Regression

- AFS: Fixed a bug where a LocalQueue with `stopPolicy` `Hold` or `HoldAndDrain` stopped sampling its consumed usage, so a Workload that finished or was evicted while the queue was stopped was undercounted after the queue resumed. While the queue is stopped, its running Workloads are now ranked as preemption victims by the usage sampled so far rather than the value frozen when it stopped. (#19267, @YevheniiOrlovEngineering)
- AdmissionChecks: Fixed a bug where a Workload with a rejected AdmissionCheck could stay active and keep its quota when the check message was too long. (#20025, @kenilghetia)
- AdmissionChecks: Fixed premature admission of Workloads whose managed resource requests or limits were declared only at pod level. (#20332, @mbobrovskyi)
- CLI: Fixed a bug where `kueuectl create resourceflavor` accepted `--tolerations` values with an empty key and either `=` or no effect, such as `=`, `=:NoSchedule`, or `:`. These values are now rejected with an `invalid toleration spec` error. (#20747, @Dasmat13)
- CLI: Fixed a bug where `kueuectl list pods --for pod/NAME` could omit Pod group members when some members used the group-name label and others used the annotation. (#20184, @tenzen-y)
- ConcurrentAdmission: Fixed a bug where a queued Parent whose resource request changed could be admitted using a Variant's outdated quota reservation instead of obtaining quota and admission checks for the current request. (#20189, @tenzen-y)
- ConcurrentAdmission: Fixed a bug where pod set updates from admission checks on the admitted Variant workload, such as the ProvisioningRequest annotations, were not applied to the job, leaving its pods unschedulable. (#20180, @tenzen-y)
- DRA: Fixed a bug where deleting a ResourceClaimTemplate and creating it again under the same name did not make Kueue recompute the quota charge of a pending Workload whose Pods are created after admission, such as a Job's. The Workload could be admitted with less quota than its Pods use, or wait for more quota than the new template needs. (#20635, @thc1006)
- DynamicQuotaOrchestrator: Fix a bug where an orchestrator stayed blocked with EffectiveQuotasConflict after an external controller released the effective quota of a ClusterQueue or Cohort in its subtree. (#19936, @YevheniiOrlovEngineering)
- DynamicQuotaOrchestrator: Fixed a bug where moving a ClusterQueue or Cohort between managed subtrees could block effective quota updates for the destination subtree. (#19978, @tenzen-y)
- FairSharing: Fixed a bug where a LocalQueue with a pending AFS entry penalty could update its status in a tight loop, notably while its ClusterQueue was inactive. Kueue now samples AFS usage once per usage sampling interval, so the LocalQueue AFS status can lag by up to one interval while a penalty is pending. (#20724, @yindia)
- Importer: Fixed a bug where `End pods list` logs appeared only after all namespaces were listed, in reverse order. The importer now logs it when each namespace's Pod listing finishes. (#20295, @fat-catTW)
- KubeRay: Reject elastic RayCluster, RayJob and RayService with required or preferred topology at creation when
  the ElasticJobsViaWorkloadSlicesWithTAS feature gate is enabled. Previously, such jobs were accepted, but their
  Workloads stayed pending. (#20197, @reruno)
- KueueViz: Fix authentication and authorization bypass on non-WebSocket API routes when sending an `Upgrade: websocket` header, and skip secondary-watch authorization checks for already-rejected WebSocket requests. (#20601, @pajakd)
- KueueViz: Fixed implicit Cohorts, referenced by a ClusterQueue or another Cohort without a Cohort object, missing from the Cohorts page and failing to open. (#20468, @onkar717)
- KueueViz: The ClusterQueue page now shows the namespace of each LocalQueue. (#20839, @tenzen-y)
- MultiKueue: Fixed RayJob completion propagation when a replaced elastic workload slice remains referenced by the worker while its replacement awaits worker quota. (#20187, @tenzen-y)
- MultiKueue: Fixed a bug where a job created while its LocalQueue had `stopPolicy` set to `Hold` or `HoldAndDrain` did not get `spec.managedBy` set to `kueue.x-k8s.io/multikueue`, so MultiKueue rejected its Workload after the LocalQueue was resumed and the job never ran. (#20118, @henry3260)
- MultiKueue: Fixed a bug where an evicted batch Job could keep its quota indefinitely when its remote Job was removed before the worker cluster reported that its Pods terminated. (#20913, @mimowo)
- MultiKueue: Fixed a bug where restarting Kueue could leave the remote objects of an evicted Workload on a worker cluster removed from the MultiKueueConfig, so the job could keep running there after the Workload was dispatched to another worker. Kueue now deletes these remote objects once the MultiKueue garbage collector finds them. (#20192, @tenzen-y)
- MultiKueue: Fixed a bug where the `Active` condition of a MultiKueueCluster could keep its previous status after the referenced ClusterProfile was deleted, instead of reporting that the ClusterProfile is not found. (#20842, @tenzen-y)
- MultiKueue: Fixed a bug where, when two MultiKueueClusters pointed to the same worker cluster and the one admitting an unfinished Workload disconnected, garbage collection on the other MultiKueueCluster could delete the running remote Workload and job before `workerLostTimeout`. Cleanup is now deferred while the admitting cluster is disconnected. (#20207, @apullo777)
- Observability: Fixed a bug where `kueue_cohort_subtree_quota` and `kueue_cohort_subtree_resource_reservations` could keep a stale value when ClusterQueues in the same Cohort tree were reconciled concurrently. (#20016, @ivnovakov)
- Observability: Fixed a bug where truncated condition and event messages could end with a broken multi-byte character, shown as U+FFFD. Kueue now truncates these messages at a character boundary. (#20026, @kenilghetia)
- Observability: Workload creation errors for Kueue-managed jobs, LeaderWorkerSet, and StatefulSet are now reported as `FailedCreateWorkload` `Warning` events on the owning object. (#20510, @tenzen-y)
- Pod: Fixed a bug where a pod group could remove the `kueue.x-k8s.io/resource-in-use` finalizer from a same-named Workload owned by another controller when that Workload carried the `kueue.x-k8s.io/is-group-workload` annotation. (#19266, @YevheniiOrlovEngineering)
- ProvisioningRequest: Fixed a bug where `podSetMergePolicy: IdenticalWorkloadSchedulingRequirements` could merge PodSets that need different resources when a resource, such as a GPU, was set only in container limits. Kueue now keeps those PodSets separate, so the ProvisioningRequest has one PodTemplate for each. Some cluster autoscalers accept only one PodTemplate per ProvisioningRequest. (#20070, @thc1006)
- ProvisioningRequest: Fixed a bug where `podSetMergePolicy: IdenticalWorkloadSchedulingRequirements` merged PodSets whose Pods had different RuntimeClass overheads, so the ProvisioningRequest could ask for the wrong capacity; these PodSets now get separate PodTemplates, and the GKE cluster autoscaler supports only one PodTemplate per ProvisioningRequest. (#20483, @thc1006)
- ProvisioningRequest: Fixed a bug where `podSetMergePolicy: IdenticalWorkloadSchedulingRequirements` merged PodSets whose init containers had the same requests but differed in which of them were sidecars (`restartPolicy: Always`), so the ProvisioningRequest could ask for the wrong capacity for the Pods of one of them. These PodSets now get separate PodTemplates, but the GKE cluster autoscaler supports only one PodTemplate per ProvisioningRequest. (#20489, @thc1006)
- ProvisioningRequest: Fixed a bug where a PodTemplate created for a ProvisioningRequest could remain owned by the Workload due to informer cache delay, preventing it from being deleted together with the ProvisioningRequest. (#20157, @ekam-walia)
- ProvisioningRequest: Fixed a bug where a `provreq.kueue.x-k8s.io/` Job annotation that overrides a ProvisioningRequestConfig parameter made Kueue delete and recreate the ProvisioningRequest on every reconcile, so the admission check stayed Pending. Kueue now also replaces the ProvisioningRequest of a pending admission check when the request still carries a parameter that was removed from the ProvisioningRequestConfig. If the admission check is already Ready, that request is deleted and not replaced. (#20742, @thc1006)
- ProvisioningRequest: Fixed a bug where workloads using block-mode volumeClaimTemplates could fail to create ProvisioningRequest PodTemplates. (#20552, @vladikkuzn)
- RayJob: Fixed a bug that allowed elastic RayJobs with required or preferred submitter topology when ElasticJobsViaWorkloadSlicesWithTAS was enabled. Kueue now rejects these RayJobs at creation. (#20203, @tenzen-y)
- ResourceFlavor: Fixed a bug where the webhook accepted a toleration whose value kube-apiserver rejects for Pods, so Jobs admitted with that ResourceFlavor could not start. Such values are now rejected when a ResourceFlavor is created or its tolerations change. (#20734, @nikhil3495)
- Scheduling: Fixed a bug that could leave Workloads waiting for an unrelated scheduling event after deleting a child Cohort freed quota in its former parent Cohort. (#20687, @Leeminjing)
- Scheduling: Fixed a bug where a Workload that already stored a negative resource request or limit, or a `pods` entry in its limits or pod-level resources, could not be evicted, deactivated or deleted and stayed in Terminating. Kueue now accepts updates that keep such a value unchanged and still rejects new or changed ones. (#19687, @roshpr)
- SparkApplication: Fixed PodsReady evicting running applications whose executors the Spark Operator no longer tracks in status.executorState, and counting completed executors as ready. Kueue now counts the executor Pods that are running and ready. (#20460, @tenzen-y)
- StatefulSet & LeaderWorkerSet: Added the Alpha `ValidateEffectiveRequestsOnPodTemplateUpdate` feature gate, disabled by default. When enabled, Kueue rejects Pod template updates of a managed object that change the quota Kueue computes for its Pods, such as adding a container limit without a request, changing a Pod-level limit without a Pod-level request, or turning an init container into a sidecar. Without it, these updates leave the quota of the Workload out of date. (#20408, @unaimeds)
- TAS & ElasticJobsViaWorkloadSlices: Fixed a bug where replacement Pods of an elastic workload could stay gated forever when `ElasticJobsViaWorkloadSlicesWithTAS` was enabled. (#20592, @mykysha)
- TAS: Added the `TASNodeReplacementDeferFailFastWhenUsefulInflightEvictions` feature gate (Alpha, disabled by default). When enabled, a failed-node replacement workload is not evicted immediately if in-flight preemptions are about to free a suitable topology placement; the eviction is deferred until the preemptions complete, falling back to the eviction when no placement becomes available. (#20870, @tenzen-y)
- TAS: Fix a workload in its second pass (node replacement with TASFailedNodeReplacementFailFast disabled, or delayed topology assignment after a ProvisioningRequest) not finding preemption targets when quota is tight, because its quota was counted twice. (#20190, @tenzen-y)
- TAS: Fixed a bug where `kueue_admission_checks_wait_time_seconds` and `kueue_local_queue_admission_checks_wait_time_seconds` reported 0 for Workloads admitted on the delayed topology second pass, for example after a ProvisioningRequest. (#20761, @YevheniiOrlovEngineering)
- TAS: Fixed a bug where a pending Workload could prevent admission of Workloads in independent topology spreading groups in a BestEffortFIFO ClusterQueue. (#20054, @Om-Beast)
- TAS: Fixed a bug where kueue-controller-manager could crash when an elastic Workload's PodSet group leader scaled up from zero while its workers kept or reduced their count, with the `ElasticJobsViaWorkloadSlicesWithTAS` feature gate enabled. (#20903, @mbobrovskyi)
- TAS: Fixed a bug where replacing a non-TAS Pod with one that omits a previously requested resource could leave pending workloads unnotified of newly available capacity on its node. (#20539, @yuluo-yx)
- TAS: Fixed a race condition where concurrent Node updates during a scheduling cycle could cause TAS flavor snapshots and node feasibility evaluators (including the scheduler simulator and DRA checker) to observe inconsistent node sets and readiness states. (#20384, @mimowo)
- TAS: Reduced scheduler memory allocations and snapshot latency when `TASResidualPodAccounting` is enabled
  by caching active Workload reservation metadata in the TAS cache across snapshots. (#20717, @mimowo)
- TAS: When `TASResidualPodAccounting` is enabled, a node that recovers after failed-node replacement now remains charged for its still-bound Pods until they terminate or are deleted. (#20589, @gola)

### Other (Cleanup or Flake)

- Importer: The error reported when a Pod is deleted and recreated with the same name during import now includes "pod was replaced during import". (#20640, @payjain)
- TAS: Reduce the amount of allocated memory when looking for feasible nodes by shallow copying `PodSet` templates. (#20438, @kshalot)
- TAS: Reduced scheduler memory usage, allocations, and scheduling cycle latency when `TASResidualPodAccounting` is enabled by indexing bound TAS Pod usage directly by Workload instead of copying Pods in a second `podtracker.Tracker`. (#20810, @mimowo)
- TrainJob: Improved the error reported when the TrainingRuntime or ClusterTrainingRuntime lookup fails: it now includes the underlying API error instead of always saying "not found". With `TopologyAwareScheduling` enabled, the TrainJob webhook now returns the status of that error, for example 404 NotFound instead of 403 Forbidden. (#20586, @ekam-walia)

## v0.20.9

Changes since `v0.20.8`:

## Actions Required Before Upgrading

### (No, really, you MUST read this before you upgrade)

- **Minor releases:** Review the `.0` release notes for each new minor version you cross; see: [`v0.19.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.19.0), [`v0.20.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.0).
- **Patch releases:** Review the patch release notes leading up to this version, but *only* within this minor release line; see: [`v0.20.1`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.1), [`v0.20.2`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.2), [`v0.20.3`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.3), [`v0.20.4`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.4), [`v0.20.5`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.5), [`v0.20.6`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.6), [`v0.20.7`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.7), [`v0.20.8`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.8).

## Changes by Kind

### Bug or Regression

- CLI: Fixed a bug where `kueuectl delete workload` listed multiple Workloads with associated Jobs in random order, with blank lines between them, in the confirmation prompt. Workloads are now listed and deleted in the order given on the command line, or in list order with `--all`. (#19915, @Dasmat13)
- CLI: Fixed a bug where `kueuectl list workload` and `kueuectl list pods` printed "No resources found" when `--for` had an empty type or name, such as `job/`. Both commands now return the same invalid `--for` format error. (#19966, @mbobrovskyi)
- ConcurrentAdmission: Fixed a bug where a pending Workload moved to a LocalQueue whose ClusterQueue has `concurrentAdmissionPolicy` stayed queued in its previous LocalQueue and ClusterQueue. The previous ClusterQueue could admit it and briefly start the Job before Kueue evicted it. (#19787, @Narwhal-fish)
- ConcurrentAdmission: Fixed a bug where an admitted Workload variant could be evicted due to flavor migration when the RetainFirstAdmission mode was set. Kueue now skips flavor migration for admitted variants in this mode. (#19878, @ekam-walia)
- DRA: Fixed a bug where, with the `KueueDRADeviceFeasibility` feature gate enabled, a Pod requesting multiple DRA-backed extended resources was rejected on a node that published some of them through a device plugin. Kueue now evaluates each extended resource independently per node (using either node allocatable capacity or DRA devices), matching `kube-scheduler`. (#19729, @YevheniiOrlovEngineering)
- FairSharing: Fixed a bug where preemption in a Cohort hierarchy chose its target at random among sibling Cohorts with the same share value, which could preempt a higher-priority Workload or preempt an additional Workload in the next scheduling cycle while the first was still being evicted. Kueue now breaks ties by selecting the Cohort whose next preemption candidate ranks first (already being evicted, then lowest priority, then most recently admitted). (#19892, @YevheniiOrlovEngineering)
- MultiKueue: Fixed a bug where a Workload admitted on a worker cluster could stay admitted and hold quota indefinitely when Kueue restarted while the kubeconfig of that worker could not be loaded, for example because its Secret was missing. Kueue now retries the Workload after `workerLostTimeout`. (#19539, @henry3260)
- MultiKueue: Fixed a bug where worker clusters were nominated, and remote Workloads created, for a Workload that was being evicted on the manager cluster. With the incremental dispatcher, those nominations also carried over to the next admission of the Workload. (#19852, @YevheniiOrlovEngineering)
- Observability: Fixed a bug where `kueue_admitted_active_workloads` for a ClusterQueue could be off by one, or go negative, when a Workload was admitted or removed while Kueue rebuilt the metric after a ClusterQueue custom label change. (#19859, @ivnovakov)
- Observability: Fixed a bug where, with the `CustomMetricLabels` feature gate enabled, changing a custom label on a terminating ClusterQueue left ClusterQueue gauges with the old label value, and `kueue_admitted_active_workloads` could go negative under the new value. (#19820, @ivnovakov)
- Scheduling: Fixed a bug where a preemption target deleted while Kueue was evicting it was reported as a failed preemption and cancelled the evictions of the other targets. Kueue now counts the deleted target as preempted. (#19268, @YevheniiOrlovEngineering)
- Scheduling: Fixed a bug where pending Workloads in a Cohort were not retried when a ClusterQueue or child Cohort that had borrowed quota from it left or moved to another Cohort, causing them to remain pending even after the quota was freed. (#19824, @YevheniiOrlovEngineering)

## v0.20.8

Changes since `v0.20.7`:

## Actions Required Before Upgrading

### (No, really, you MUST read this before you upgrade)

- **Minor releases:** Review the `.0` release notes for each new minor version you cross; see: [`v0.19.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.19.0), [`v0.20.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.0).
- **Patch releases:** Review the patch release notes leading up to this version, but *only* within this minor release line; see: [`v0.20.1`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.1), [`v0.20.2`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.2), [`v0.20.3`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.3), [`v0.20.4`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.4), [`v0.20.5`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.5), [`v0.20.6`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.6), [`v0.20.7`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.7).

- Observability: Aligned ConcurrentAdmission controller logs with the logging policy. Per-object logs moved from level 2 to level 3, evictions are logged after they are saved, variant creation failures are logged as errors, and log keys were renamed (`flavor` to `resourceFlavor`, `Variant` to `admittedVariant`).
  
  If your dashboards, alerts or log queries depend on Kueue log messages, keys or verbosity levels, review them before upgrading. For the complete list of logging changes, see #19136. To keep the per-object logs, set the log level to 3 or higher. (#19194, @JanKaczmarski)
 - Observability: Aligned LeaderWorkerSet and ProvisioningRequest controller logs with the logging policy. Per-object logs moved from level 2 to level 3, LeaderWorkerSet results are logged after they are saved, and log keys were renamed (`leaderworkerset` to `leaderWorkerSet`, `statefulset` to `statefulSet`, `req`/`requestName`/`prName` to `provisioningRequest`, `check` to `admissionCheck`).
  
  If your dashboards, alerts or log queries depend on Kueue log messages, keys or verbosity levels, review them before upgrading. For the complete list of logging changes, see #19137. To keep the per-object logs, set the log level to 3 or higher. (#19198, @JanKaczmarski)
 - Observability: Aligned MultiKueue controller and adapter logs with the logging policy. Watch loss and GC lifecycle logs moved to level 1, per-object logs moved from level 2 to level 3, handler failures are logged as errors, duplicate error logs were removed, and log keys were renamed (`cluster`/`remoteCluster` and per-call `remote` to `workerCluster`; `cluster1`/`cluster2` to `workerCluster`/`otherWorkerCluster`; `member` to `componentWorkload`; `leaderworkerset` to `leaderWorkerSet`; `observedWorkloadName`/`currentWorkloadName` to `observedWorkload`/`currentWorkload`; `name`/`namespace` of external-framework objects to `remoteObject` and `job`; `remoteCQ`/`remoteLQ`/`remoteWl` to `remoteClusterQueue`/`remoteLocalQueue`/`remoteWorkload`; `clusterName` to `multiKueueCluster`; `kind` to `watchKind`; `clusterprofile` to `clusterProfile`; `ownerKey` to `owner`; `adapterKey` to `ownerGVK`; FS watcher `name` to `path`).
  
  If your dashboards, alerts or log queries depend on Kueue log messages, keys or verbosity levels, review them before upgrading. For the complete list of logging changes, see #19135. To keep the per-object logs, set the log level to 3 or higher. (#19192, @JanKaczmarski)
 - Observability: Aligned `kueue-importer`, experimental controllers (`kueue-populator`, `kueue-priority-booster`), and `kueueviz` backend logs with the logging policy. Startup and import/check summary logs moved to level 1, per-object and page-listing logs moved from level 2 to level 3, write transitions are logged after they succeed, duplicate error logs were removed, `kueueviz` CORS validation now logs via `slog`, and log keys were renamed (`err` to `error` in `kueue-importer`).
  
  If your dashboards, alerts or log queries depend on Kueue log messages, keys or verbosity levels, review them before upgrading. For the complete list of logging changes, see #19207. To keep the per-object logs, set the log level to 3 or higher. (#19220, @JanKaczmarski)
 - Observability: Aligned logs of small, DQO/capacity, and job integration controllers with the logging policy. Reconcile logs moved to level 3, failures to restore PodSet info are logged at level 1, a failure to count ready SparkApplication executors is logged as an error, and log keys were renamed (`pod_count` to `podCount`, `oldCount`/`newCount` to `previousCount`/`count`).
  
  If your dashboards, alerts or log queries depend on Kueue log messages, keys or verbosity levels, review them before upgrading. For the complete list of logging changes, see #19138. To keep the per-object logs, set the log level to 3 or higher. (#19196, @JanKaczmarski)
 - Observability: Aligned remaining job webhooks (`JobSet`, `MPIJob`, `RayJob`, `SparkApplication`, `TrainJob`), `jobframework`, and core/scheduler logs with the logging policy. Job webhook validation logs moved from level 0 to level 5, startup notices moved to level 1, per-object annotation parse and moved to level 3 (post-write), duplicate error logs were removed, object references use structured `klog` formatting, and log keys were renamed (`localQueueName` to `localQueue`, `oldManagedBy` to `previousManagedBy`, `oldLimits`/`newLimits` to `previousLimits`/`limits`, `oldWorkloadSlice`/`newWorkloadSlice`/`oldClusterQueue` to `previousWorkloadSlice`/`workloadSlice`/`previousClusterQueue`, `queueA`/`queueB` to `localQueueA`/`localQueueB`).
  
  If your dashboards, alerts or log queries depend on Kueue log messages, keys or verbosity levels, review them before upgrading. For the complete list of logging changes, see #19210. To keep the per-object logs, set the log level to 3 or higher. (#19222, @JanKaczmarski)
 - Observability: Aligned scheduler cache and queue manager logs with the logging policy. Negative pod-count anomalies and DRA reconcile channel startup logs moved to level 1, per-object cache and queue logs moved from level 2 to level 3 or higher, duplicate error logs were removed, object references use structured `klog` formatting, and log keys were renamed (`flavor`/`tasFlavor` to `resourceFlavor`, `queue` to `localQueue`, `topologyName` to `topology`, `domain` to `domainID`, `clusterqueue` to `clusterQueue`, `missing annotation` to `annotation`, `oldStatus`/`newStatus` to `previousStatus`/`status`, `existingAssignment`/`newAssignment` to `previousAssignment`/`assignment`, `qExists` to `localQueueExists`).
  
  If your dashboards, alerts or log queries depend on Kueue log messages, keys or verbosity levels, review them before upgrading. For the complete list of logging changes, see #19205. To keep the per-object logs, set the log level to 3 or higher. (#19218, @JanKaczmarski)
 - Observability: Aligned shared package (`config`, `debugger`, `features`, `podset`, `util`, `workload`) logs with the logging policy. Startup, feature-gate, certificate bootstrap, leader-transition, and unexpected-state logs moved to level 1, orphaned workload completion is logged after the write at level 3, expectation traces moved to level 4, duplicate error logs were removed, object references use structured `klog` formatting, and log keys were renamed (`Assigned AdmissionChecks` to `admissionChecks`, `oldValue`/`newValue` to `previousValue`/`value`).
  
  If your dashboards, alerts or log queries depend on Kueue log messages, keys or verbosity levels, review them before upgrading. For the complete list of logging changes, see #19206. To keep the per-object logs, set the log level to 3 or higher. (#19221, @JanKaczmarski)
 - Observability: Aligned the `roletracker` structured log key with the logging policy by renaming `replica-role` to `replicaRole` across controller and webhook logs.
  
  If your dashboards, alerts or log queries filter on the `replica-role` log key, update them to `replicaRole` before upgrading. (#19216, @JanKaczmarski)
 - Observability: Updated logging for TAS controllers. Routine per-object reconcile and event logs moved from level 2 to 3, eviction and pod-ungate logs now run after writes succeed, duplicate error logs were removed, and some log keys were renamed (`flavor` to `resourceFlavor`, `ResourceFlavors` to `resourceFlavors`, `podset`/`podSetName` to `podSet`, `domain` to `domainID`, `oldReady`/`oldLevels` to `previous*`).
  
  If your dashboards, alerts, or log queries depend on TAS log messages, keys, or levels, review them before upgrading. Set the log level to 3 or higher to keep per-object reconcile and event logs. (#19190, @JanKaczmarski)
 - Observability: Updated logging for manager startup, DRA, elastic jobs, core controllers (`AdmissionCheck`, `ClusterQueue`, `ResourceFlavor`), and MultiKueue (`AdmissionCheck`, `IncrementalDispatcher`). Routine per-object logs moved from level 2 to 3, startup logs moved to level 1, duplicate error logs were removed, and some log keys were renamed.
  
  If your dashboards, alerts, or log queries depend on Kueue log messages, keys, or levels, review them before upgrading (see #19034). Set the log level to 3 or higher to keep per-object reconcile and event logs. (#19184, @JanKaczmarski)
 - Observability: Updated logging for the `Cohort`, `LocalQueue`, and `WorkloadPriorityClass` controllers. Routine per-object logs moved from level 2 to 3, duplicate and `V(2).Error` logs were removed, and some log keys were renamed (`oldValue` to `previousValue`, `newPriority` to `priority`).
  
  If your dashboards, alerts, or log queries depend on Kueue log messages, keys, or levels for these controllers, review them before upgrading. Set the log level to 3 or higher to keep per-object reconcile and event logs. (#19144, @JanKaczmarski)
 - Observability: Updated logging for the `Job`, `Pod`, and `StatefulSet` integrations. Routine per-object logs moved from level 2 to 3, setup logs moved to level 1, pod transition logs now run after writes succeed, duplicate and `V(2).Error` logs were removed, and some log keys were renamed (`statefulset`, `podName`, `workloadName`, `oldStatus`, `old.parallelism`, `APIVersion`, `ControllerReference`).
  
  If your dashboards, alerts, or log queries depend on Kueue log messages, keys, or levels for these integrations, review them before upgrading. Set the log level to 3 or higher to keep per-object reconcile and event logs. (#19188, @JanKaczmarski)
 
## Changes by Kind

### Feature

- FairSharing: Added the alpha `FairSharingPreemptWithinClusterQueueFallback` feature gate, disabled by default on this release. When it is enabled and the final fair sharing check rejects a Workload's preemption targets, Kueue retries with only the Workloads of its own ClusterQueue that `withinClusterQueue` allows it to preempt. The gate depends on `FairSharingVerifyFinalTargets`. (#19567, @anguszzzz)

### Bug or Regression

- AFS: Fixed a bug where Fair Sharing preemption could inconsistently pick a victim from a less used LocalQueue of a ClusterQueue instead of the most used one, depending on Workloads in other ClusterQueues of the cohort. (#19665, @YevheniiOrlovEngineering)
- AFS: Fixed a bug where a LocalQueue whose ClusterQueue was inactive, for example on Hold, stopped sampling its consumed usage, so a Workload that finished or was evicted during that time was undercounted after the ClusterQueue became active again. (#19698, @Ganto12)
- ConfigurablePreemptions: Fixed a bug where workloads that could not be admitted under a PreemptionConfig stayed pending after that PreemptionConfig was created, deleted, or its rules changed. Kueue now retries those workloads. (#19214, @bodyhedia44)
- DRA: Fixed CEL selectors on `device.allowMultipleAllocations` in ResourceClaimTemplates and in `deviceClassMappings` device selectors. A selector that requires the field now matches devices that allow multiple allocations, instead of no device. (#19171, @sohankunkerkar)
- DRA: Fixed a bug where a Workload whose ResourceClaimTemplate has several device requests with CEL selectors could stay pending with "insufficient matching devices", even when the cluster has enough matching devices for all the requests at once. (#19281, @thc1006)
- DRA: Fixed a bug where a Workload with an AdminAccess request in allocationMode All could reserve quota when no device matched its CEL selector. (#19501, @rishabhraj1572)
- ElasticJobsViaWorkloadSlices: Fixed the following 2 bugs:
  - Prevented Kueue from releasing quota when an admitted elastic job using partial scale-up scaled below its previous minimum replica count.
  - An elastic job with the partial scale-up strategy stopped being reconciled and kept its quota when it scaled down below its initial count while a scale-up was pending. (#19376, @reruno)
- Fixed a bug where RuntimeClass specific overhead is not accounted when PodSet has other overheads. (#18807, @sheldon-lang)
- Fixed a bug where a job with a `kueue.x-k8s.io/queue-name` label in a namespace that doesn't match `managedJobsNamespaceSelector` was suspended by the webhook and never unsuspended, because Kueue doesn't manage jobs in that namespace. (#19347, @YevheniiOrlovEngineering)
- Fixed a bug where evicted Workloads without an owner (such as MultiKueue worker Workloads before admission) stayed stuck holding quota reservation indefinitely instead of releasing quota and retrying. (#19692, @JanKaczmarski)
- Importer: Fixed 403 Forbidden errors when creating Workloads in-cluster under OwnerReferencesPermissionEnforcement. (#19714, @weizhoublue)
- Importer: Preserve concurrent LocalQueue assignments and leave same-name replacement Pods untouched when retrying a label update. (#19699, @rishabhraj1572)
- KueueViz: The ClusterQueue detail page now shows LocalQueue links even when reservation data is empty. (#19508, @rishabhraj1572)
- MultiKueue: Fix a bug where a Pod that had ephemeral containers added (for example, by `kubectl debug`) before dispatch was never created on the worker cluster. (#19251, @vladikkuzn)
- MultiKueue: Fixed a bug where a JAXJob dispatched by MultiKueue could be rejected on the worker cluster with `Is not supported for "kubeflow.org/v1, Kind=JAXJob"`, because JAXJob was missing from the allowlist of job kinds that accept a prebuilt Workload. (#19322, @nikhil3495)
- MultiKueue: Fixed a bug where a job in a namespace that doesn't match `managedJobsNamespaceSelector` got `spec.managedBy` set to MultiKueue when its LocalQueue used a MultiKueue ClusterQueue, so the job never ran. (#19337, @YevheniiOrlovEngineering)
- MultiKueue: Fixed a bug where an elastic job could be stopped and restarted on the worker cluster when two of its scale-ups were admitted there in quick succession. For example, a RayJob scaled by the Ray autoscaler lost its RayCluster. (#19551, @kevin85421)
- Observability: Fixed a bug where the metrics of a deleted LocalQueue, such as `kueue_local_queue_evicted_workloads_total`, could reappear after the deletion and stay, if Kueue recorded them for a Workload while the LocalQueue was being deleted. (#19131, @thc1006)
- ProvisioningRequest: Fixed a bug that caused 403 Forbidden errors when updating ProvisioningRequest PodTemplate ownership on clusters with OwnerReferencesPermissionEnforcement enabled. Now Kueue updates PodTemplate ownership without these errors. (#19650, @weizhoublue)
- SparkApplication: Fixed a bug that caused Workload creation to fail with a forbidden error when the cluster enforces OwnerReferencesPermissionEnforcement and the SparkApplication owner reference sets blockOwnerDeletion. Now Kueue creates the Workload, and the SparkApplication is unsuspended. (#19562, @Vedant-Deshpande)
- StatefulSet: Fixed a bug where a pending Workload kept the old TAS topology request after the Pod template topology annotation changed, including on scale-up from zero replicas. (#19339, @gola)
- TAS & ElasticJobsViaWorkloadSlices: Fixed a bug where ElasticJob ungating ignored the `kueue.x-k8s.io/pod-index-offset` annotation on grouped PodSets, causing rank-based ordering to fall back to name order. (#19668, @mykysha)
- TAS: Fixed a panic and missing eviction metrics during multi-node failure eviction when custom metric labels are configured. (#19578, @weizhoublue)
- Workloads: Fixed a bug that caused Kueue to admit a Workload when its Pods exceeded a LimitRange `maxLimitRequestRatio`. Now Kueue marks the Workload inadmissible with the LimitRange message, and the Workload does not reserve quota. (#19256, @Zhuoxi2000)

### Other (Cleanup or Flake)

- CLI: Fixed `kueuectl list clusterqueue` and `kueuectl list localqueue` to report unexpected positional arguments as errors. (#19293, @iluv7)
- CLI: Reduced redundant API requests in `kueuectl list workload` by reusing LocalQueue, ClusterQueue pending Workloads, and API discovery results across result pages. (#19317, @fat-catTW)
- CLI: `kueuectl delete workload --all` now fetches Workloads in pages, sized by `KUEUECTL_LIST_REQUEST_LIMIT` like `kueuectl list`. (#19309, @DevaanshPathak)
- CLI: `kueuectl list workload`, `kueuectl list resourceflavor`, and `kueuectl list pods` now report unexpected positional arguments as errors. (#19308, @iluv7)

## v0.20.7

Changes since `v0.20.6`:

## Actions Required Before Upgrading

### (No, really, you MUST read this before you upgrade)

- **Minor releases:** Review the `.0` release notes for each new minor version you cross; see: [`v0.19.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.19.0), [`v0.20.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.0).
- **Patch releases:** Review the patch release notes leading up to this version, but *only* within this minor release line; see: [`v0.20.1`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.1), [`v0.20.2`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.2), [`v0.20.3`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.3), [`v0.20.4`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.4), [`v0.20.5`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.5), [`v0.20.6`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.6).

## Changes by Kind

### Bug or Regression

- AdmissionChecks: Fixed retry backoff delaying eviction and unnecessarily retaining quota and topology reservations. (#18785, @garg02)
- CLI: Fixed a bug where `kueuectl create resourceflavor --tolerations key=:NoSchedule` created an `Exists` toleration that also matched taints with nonempty values. It now creates an `Equal` toleration with an empty value. To tolerate any value, omit the `=` (for example `key:NoSchedule`). (#18943, @git-jxj)
- ClusterQueue: Fixed a bug where deleting a ClusterQueue could stay blocked by its `resource-in-use` finalizer when its LocalQueue was deleted before a Workload that the scheduler was admitting. Kueue now rechecks the ClusterQueue when such a Workload is deleted. (#18975, @ivnovakov)
- ConcurrentAdmission: Fixed a bug where adding a flavor to a ClusterQueue created a new Variant Workload for each finished Parent Workload in it, which the scheduler could then admit. Kueue no longer creates Variants for a finished or deleting Parent Workload. (#18961, @ivnovakov)
- ConcurrentAdmission: Fixed the ClusterQueue `status.pendingWorkloads` and the `kueue_pending_workloads` metric counting a pending Workload once per Variant. A Workload is now counted once.
  ConcurrentAdmission: Fixed the LocalQueue `status.pendingWorkloads` and the `kueue_local_queue_pending_workloads` metric counting a pending Workload once per Variant. The LocalQueue status also no longer counts the Parent Workload after a Kueue restart or an eviction. A Workload is now counted once. (#19075, @Narwhal-fish)
- DRA: Fixed a bug where a Workload whose quota charges were recomputed while the scheduler was processing it, for example after a DeviceClass listed in deviceClassMappings was created or a LimitRange default changed, could be requeued with its old charges and reserve quota with them. (#18781, @digvijay-y)
- DRA: Fixed a bug where a deviceClassMappings entry with two counter or capacity sources for the same driver and name charged a device's quota twice. Kueue now rejects such entries at configuration validation, and checks every counter source when two mappings name the same DeviceClass. (#18923, @sohankunkerkar)
- DRA: Fixed a bug where a workload whose ResourceClaimTemplate names a missing DeviceClass was admitted and held quota while its Pods could never schedule. (#18936, @sohankunkerkar)
- FairSharing: Fixed a bug where a ClusterQueue could not reclaim its nominal quota by preemption from Workloads that kept running on a flavor removed from another ClusterQueue's quota. (#18913, @YevheniiOrlovEngineering)
- FlavorFungibility: Fixed a bug where a Workload that needed to borrow one resource and preempt for another in the same flavor was never admitted with `preference: PreemptionOverBorrowing`, because no lower-priority Workloads were preempted. With `whenCanPreempt: MayStopSearch`, such a flavor also no longer stops the search when a later flavor fits without borrowing. (#18892, @YevheniiOrlovEngineering)
- Importer: Fixed a bug where the Pod importer always used the first ResourceFlavor of a resource group, so a Pod could be imported with a flavor whose node labels or taints it does not match. The importer now uses the first flavor that fits the Pod's node selector, required node affinity and tolerations, and rejects the Pod when none does. (#19000, @burrows99)
- KueueViz: Fixed Cohorts in a parent cycle missing from the Cohorts tree view. (#18917, @onkar717)
- LeaderWorkerSet: Fixed a bug where Kueue logged an `already exists` error and requeued the LeaderWorkerSet when it tried to create a Workload it had already created. (#18891, @henry3260)
- MultiKueue: Fixed a bug where `multikueue_workloads_dispatched_total`, `multikueue_workloads_admitted_total` and `multikueue_workloads_evicted_total` kept reporting a deleted ClusterQueue. (#19050, @henry3260)
- MultiKueue: Fixed a bug where deleting a manager Job with `--cascade=orphan` left the remote Job and Workload running on the worker cluster. (#19067, @JanKaczmarski)
- MultiKueue: Fixed a bug where removing a worker cluster from a MultiKueueConfig re-dispatched the Workloads admitted on that cluster to another cluster without deleting their remote objects, so the same job could run twice. Workloads already admitted on the removed cluster now keep running there until they finish. (#18984, @henry3260)
- MultiKueue: Fixed a bug where requeueing all of a worker's Workloads after the worker reconnected could delay dispatching new Workloads. Kueue now requeues those Workloads at low priority. (#18997, @kevin85421)
- MultiKueue: Fixed a bug where restarting the manager could delay dispatching new Workloads until all unfinished Workloads were reconciled. Kueue now queues those Workloads at low priority when the controller starts. (#19094, @kevin85421)
- MultiKueue: Fixed a bug where the Incremental dispatcher retried deleted Workloads with backoff until Kueue was restarted, logging an error on every retry. (#19051, @Zhuoxi2000)
- Observability: Fixed `kueue_cohort_subtree_admitted_active_workloads` keeping stale custom-label series after a ClusterQueue was relabeled with `CustomMetricLabels` enabled. The count now moves to the new label series immediately. (#19059, @vshalpnjabi)
- Observability: Fixed a bug that caused LocalQueue pending workload metrics to report zero when the associated ClusterQueue did not exist or was deleted. Now Kueue reports these pending workloads as inadmissible and refreshes the metrics when a ClusterQueue is deleted. (#19017, @akshat-lakhera)
- Observability: Fixed a bug where `kueue_cluster_queue_resource_reservation`, `kueue_cluster_queue_resource_usage` and `kueue_cohort_subtree_resource_reservations` kept stale values for a ClusterQueue being deleted while its admitted workloads finished. (#19125, @ivnovakov)
- Observability: Fixed a bug where `kueue_local_queue_admitted_active_workloads` and `kueue_local_queue_reserving_active_workloads` could be missing, and the admitted gauge could later become negative, after a single LocalQueue update changed `spec.stopPolicy` together with a custom metric label value or a label matched by `metrics.localQueueMetrics.localQueueSelector`. (#19089, @henry3260)
- Observability: Fixed a bug where `kueue_local_queue_unadmitted_workloads` could be reported for a LocalQueue after it was deleted or stopped, and where a Workload outside the queue, such as an inactive one, stayed counted in its old LocalQueue after it moved to a LocalQueue that did not exist. (#18789, @thc1006)
- Observability: Fixed a bug where deleting a pending Workload during a scheduling cycle could log a spurious "Could not update Workload status" error and record a Warning event for the deleted Workload. (#18791, @bodyhedia44)
- Pod: Fixed a bug where a stale single-pod reconcile request for a Pod that joined a pod group after creation, such as a StatefulSet or LeaderWorkerSet Pod, was retried with backoff until the Pod was deleted, repeatedly logging `got a single pod reconcile request for a pod group`. (#19057, @henry3260)
- ProvisioningRequest: Fix a bug where a Pod or pod group with ephemeral containers (for example added with kubectl debug) remained pending when the ClusterQueue had a ProvisioningRequest admission check, because the PodTemplate created for the ProvisioningRequest was rejected. (#19054, @vladikkuzn)
- ProvisioningRequest: Fix a bug where a Workload stayed Pending on a ProvisioningRequest admission check when a PodSet had a container without an image, such as the KubeRay autoscaler or the RayJob SidecarMode submitter. The ProvisioningRequest PodTemplate now fills missing images with the placeholder image `kueue.x-k8s.io/placeholder-image:placeholder`, and already stuck Workloads recover without being recreated. (#18839, @vladikkuzn)
- Scheduling: Fixed a bug where an inadmissible Workload could stay pending until an unrelated event if Kueue temporarily failed to read its Namespace, for example due to an informer-cache miss. Kueue now retries these Workloads automatically. (#19060, @Om-Beast)
- Scheduling: Fixed a bug where changing the boost on an admitted Workload with a Pod PriorityClass did not trigger reevaluation of pending Workloads. Kueue now reevaluates pending Workloads when the boost changes. This behavior is gated by PriorityBoost. (#19015, @weizhoublue)
- Scheduling: Fixed a panic in the scheduler when `WorkloadRequestUseMergePatch` was enabled and a Workload released its quota while Kueue was evicting it, for example for preemption. (#19048, @thc1006)
- TAS × ElasticJobsViaWorkloadSlices: Fixed a bug where an elastic Job kept unused topology capacity reserved after scaling down, preventing waiting Workloads from using it. Kueue now releases that capacity once the removed Pods terminate. (#18928, @garg02)
- TAS: Fixed a bug where a ResourceFlavor `nodeLabels` entry with an empty value (for example `key: ""`) also matched nodes that do not have the label. Nodes now match only if they have the label with exactly that value. (#19101, @kaushik229)
- TAS: Fixed a bug where an AppWrapper without explicit TAS annotations, admitted to a TAS-only ClusterQueue, was suspended and started again repeatedly. With MultiKueue, the Workload on the worker cluster was finished as `OutOfSync` and the AppWrapper did not keep running. (#18999, @toruiwasa)
- TAS: Fixed a bug where replacing a failed node failed, or evicted the Workload, when another node in its topology assignment was cordoned or NotReady while its Pods kept running. This affected clusters with the `TASReplaceMultipleFailedNodes` feature gate disabled (the default). (#18788, @nsega)
- TAS: remove every node that a re-placed PodSet group no longer uses from `status.unhealthyNodes` when the `TASReplaceMultipleFailedNodes` feature gate is enabled, instead of removing only the first one. (#19052, @saylee21)
- WorkloadPriorityClass: Fixed a bug where changing a WorkloadPriorityClass value and quickly changing it back could leave Workloads that reference it at the intermediate priority. Kueue now also sets the class value back when the `priority` of such a Workload is changed directly.
  WorkloadPriorityClass: Added the `WorkloadPriorityClassWatchesWorkloads` feature gate, Beta and enabled by default. Disable it to keep a `priority` changed directly on a Workload until its WorkloadPriorityClass is reconciled again. (#18766, @thc1006)
- Workloads: Fixed a bug that caused Job reconciliation to report an error when the Workload already existed but was not yet visible in the informer cache. Reconciliation now returns success and relies on the Workload creation event to requeue the Job. (#19055, @robfischer1)
- Workloads: Fixed a bug that caused Kueue to admit a Workload when the summed limits of its Pods exceeded a `type: Pod` LimitRange `max`. Now Kueue marks the Workload inadmissible with the LimitRange message, and the Workload does not reserve quota. (#19061, @dundysm)
- Workloads: Fixed a bug that caused generated Workload and ProvisioningRequest names to contain `.-` after truncation. The API server rejected these names. Now Kueue removes trailing dots from the truncated name before it appends the hash suffix. (#18959, @burrows99)

## v0.20.6

Changes since `v0.20.5`:

## Actions Required Before Upgrading

### (No, really, you MUST read this before you upgrade)

- **Minor releases:** Review the `.0` release notes for each new minor version you cross; see: [`v0.19.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.19.0), [`v0.20.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.0).
- **Patch releases:** Review the patch release notes leading up to this version, but *only* within this minor release line; see: [`v0.20.1`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.1), [`v0.20.2`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.2), [`v0.20.3`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.3), [`v0.20.4`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.4), [`v0.20.5`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.5).

## Changes by Kind

### Bug or Regression

- API: Fixed a bug where, after upgrading to v0.20, kube-apiserver repeatedly failed to initialize its watch cache for the ClusterQueue, Cohort, LocalQueue, MultiKueueCluster and Workload CRDs, because the Kueue manager no longer served the `/convert` conversion webhook that these CRDs still configure for the unserved `kueue.x-k8s.io/v1beta1` version. (#18411, @alanhuangch)
- CLI: Fixed a bug where `kueuectl create clusterqueue` rejected valid quota values, such as `cpu=1e-3` or the resource name `foo--bar.example.com/gpu`, and accepted flavor or resource names that the API server rejects. Errors now name the invalid spec and flag. (#18540, @Eason09053360)
- DQO: Fixed a bug where CapacityProviders that together reported more than 64 distinct resources for a flavor could leave stale effective capacity marked as computed. Kueue now sets `EffectiveCapacityComputed=False` with reason `AggregationFailed` and clears `status.effectiveCapacity`. (#17698, @7xuanlu)
- DQO: Fixed a bug where a long Distributed condition message (over 32 KiB) caused the API server to reject the DynamicQuotaOrchestrator status update. Kueue now truncates the message. (#18644, @vshalpnjabi)
- DynamicQuotaOrchestrator: Report Distributed=Unknown with reason DistributionIncomplete when quota redistribution fails instead of retaining a stale success condition. (#18675, @mbobrovskyi)
- ElasticJobsViaWorkloadSlices: Fixed a bug where a ClusterQueue charged both a workload slice and its replacement during an elastic scale-up, so its usage could briefly exceed the quota and block or preempt other workloads. (#18648, @Pradeep39)
- FairSharing: Fix a bug where workloads waiting for their second pass of scheduling (for example a delayed topology assignment) were skipped and requeued with backoff when their ClusterQueue also nominated a pending workload in the same cycle. (#18674, @mbobrovskyi)
- Fixed a bug where any RuntimeClass create, update, or delete requeued every pending Workload in the cluster. Kueue now reconciles only pending Workloads that use that RuntimeClass. (#17386, @dlanov)
- Job integrations: Fixed a race where changing a suspended job's queue and workload priority together could expose the new priority in the old queue before the queue change was applied. (#18468, @guming-learning)
- KueueViz: Fixed "Pod Sets Count" on workload pages showing the first pod set's pod count instead of the number of pod sets. (#18678, @mbobrovskyi)
- LocalQueue: Fix an issue where stopping a LocalQueue wiped its cumulative counters and histograms, and deleting a stopped LocalQueue failed to remove its metric series. (#18361, @vic-comm)
- Manifests: Keep metrics authentication and authorization enabled in the alpha-enabled manifest by explicitly setting DisableMetricsAccessControl=false, preventing metrics bind-address validation failures with AllAlpha=true. (#18399, @ankushbbbr)
- MultiKueue: Fixed a bug where Kueue ignored a ClusterProfile CRD installed after kueue-controller-manager started, so `MultiKueueCluster` objects that use clusterProfileRef (alpha MultiKueueClusterProfile feature gate) stayed inactive until a restart. (#18450, @yindia)
- MultiKueue: Fixed a bug where a Workload could stay pending forever when no worker cluster was connected at its first nomination, for example while the only worker was reconnecting. Kueue now retries the Workload until a worker cluster is connected. (#18428, @kevin85421)
- MultiKueue: Fixed a bug where the MultiKueue admission check on the manager stayed `Pending` with an empty message when no worker could reserve quota. The message now lists the `QuotaReserved` reason and message reported by each worker cluster, such as `DRAResourcesUnresolved`. (#18605, @henry3260)
- Observability: Changing a custom metric label value on a ClusterQueue, LocalQueue, or Cohort now keeps the object's counter and histogram series under the old value only when every custom label of that kind sets `trackedValues`. Previously ClusterQueue and LocalQueue always reset them, and Cohort always kept them. (#18519, @Andrushika)
- Observability: Fixed a bug that caused `kueue_cohort_subtree_admitted_active_workloads` to over-count when CustomMetricLabels was enabled. Each series now counts workloads only from ClusterQueues with matching custom label values. (#18078, @vshalpnjabi)
- Observability: Fixed a bug where a Workload status change while its LocalQueue referenced a deleted ClusterQueue could leave stale unadmitted-workload metric series. Kueue now reports the retained metrics with the recreated ClusterQueue’s labels. (#18455, @akshat-lakhera)
- Preemption: Fixed a bug where the capacity reservation made when a preempting Workload finds no candidates could go negative for a ClusterQueue already using more than its nominal quota plus borrowing limit, which could keep another Workload from preempting that ClusterQueue's workloads in the same scheduling cycle. (#18618, @thc1006)
- ProvisioningRequest: Fixed a bug where `podSetMergePolicy` merged PodSets admitted to different ResourceFlavors, so the ProvisioningRequest requested all their capacity on the first PodSet's flavor. Kueue now merges only PodSets assigned to the same flavors. (#18676, @mbobrovskyi)
- Scheduling: Fixed a bug where Kueue could set Pod node selectors nondeterministically when assigned ResourceFlavors specified conflicting values for the same node label. Kueue now keeps the value from the first flavor in sorted resource-name order. (#18369, @bolubo)
- TAS: Fixed a bug where Jobs that request a topology, and whose Workloads were admitted while the `TopologyAwareScheduling` feature gate was disabled, were stopped and requeued after the gate was enabled. (#18575, @kshalot)
- TAS: Fixed a bug where equal-capacity topology domains broke ties alphabetically instead of packing smaller or partially-occupied ancestor domains first, which could unnecessarily fragment larger intact ancestor blocks. This behavior is controlled by the `TASAncestorCapacityTieBreak` feature gate (Beta, enabled by default). (#18537, @HristoMohamed)
- TAS: Fixed a bug where preferred node affinity could be ignored, placing Pods on a less preferred domain, when `TASCacheNodeMatchResults` reused cached node matches. This affects users who enabled `TASRespectNodeAffinityPreferred`. (#18436, @adibmbrk)
- TAS: Fixed a bug where, with TASRespectNodeAffinityPreferred enabled, a node that could not run the Pod still added its preferred-affinity score to its topology domain, so TAS could choose a less preferred node. (#18459, @sohankunkerkar)

## v0.20.5

Changes since `v0.20.4`:

## Actions Required Before Upgrading

### (No, really, you MUST read this before you upgrade)

- **Minor releases:** Review the `.0` release notes for each new minor version you cross; see: [`v0.19.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.19.0), [`v0.20.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.0).
- **Patch releases:** Review the patch release notes leading up to this version, but *only* within this minor release line; see: [`v0.20.1`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.1), [`v0.20.2`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.2), [`v0.20.3`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.3), [`v0.20.4`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.4).

- Observability: Reduced log noise from the job reconciler and job webhooks used by all job integrations:
  - Most per-job log records now use verbosity 3 or higher, so they are no longer shown at the default verbosity 2.
  - Most errors are now logged once instead of twice, and reconciliation errors identify the failed operation.
  - Some log keys were renamed, for example `oldQueueName` and `newQueueName` to `prevLocalQueue` and `localQueue`.
  
  If your dashboards, alerts or log queries depend on Kueue log messages, keys or verbosity levels,
  review them before upgrading. For the complete list of logging changes, see #17747.
  To keep the job reconciler's per-job messages, most of which moved from level 2 to 3, set the log level to 3 or higher. (#18104, @mimowo)
 
## Changes by Kind

### API Change

- DQO: when the referenced CapacityProviders orchestrate more than 128 distinct flavors in total, the DQO now sets EffectiveCapacityComputed=False with reason AggregationFailed instead of failing to update its status. (#18293, @ekam-walia)

### Feature

- MultiKueue: Reduced the delay in dispatching Workloads after a worker cluster reconnects by no longer resyncing finished Workloads that are not being deleted. (#18300, @kevin85421)
- Observability: Added the alpha DisableMetricsAccessControl feature gate (disabled by default) to allow trusted sidecars to scrape HTTPS metrics without authentication or authorization on an explicit loopback IP and port. The default authenticated behavior is unchanged. Removal of this temporary gate is planned for v0.22. Before upgrading to v0.21, remove this backport-only gate and use MetricsAccessControl with metrics.accessControlMode: None instead. (#18310, @ankushbbbr)
- Pod: Add DeclareWorkloadFailureOnUnretriablePodGroups FG (disabled by default on the release branch) for marking unretriable PodGroups as Failed. (#18282, @tenzen-y)

### Bug or Regression

- CLI: Fixed a bug where `kueuectl list` commands accepted negative `KUEUECTL_LIST_REQUEST_LIMIT` values. `kueuectl` now rejects them with an error; `0` is still accepted and disables pagination. (#18087, @fat-catTW)
- Cohort: a ClusterQueue status write no longer reconciles every ClusterQueue in its Cohort tree. ClusterQueues are notified when a Cohort, or a ClusterQueue under it, is created, deleted or changes its spec or quotas. (#18205, @aleksandr-inherent)
- ConcurrentAdmission: Fixed a bug where Workloads were not cleaned up after `concurrentAdmissionPolicy` was removed from a ClusterQueue, leaving stale parent/variant Workloads and permanently held quota. (#18036, @NasitSony)
- ConcurrentAdmission: Fixed a bug where generating Workload variants could change the parent’s metadata or overwrite a sibling variant’s flavor annotation. Each variant now has independent labels and annotations. (#18265, @vshalpnjabi)
- ConcurrentAdmission: Fixed a bug where, during migration to a more favorable ResourceFlavor, Kueue evicted the already evicted Variant Workload again on every scheduling cycle. This could keep the Parent Workload from being admitted, and it emitted repeated `EvictedDueToFlavorMigration` events and `kueue_evicted_workloads_total` increments. (#18252, @ivnovakov)
- Deployment, StatefulSet, and LeaderWorkerSet: Fixed a bug where updates to running objects without a queue-name label were rejected after a default LocalQueue was created. Kueue now applies the default only when the queue-name label can be set. (#18159, @tomsen02)
- ElasticJobsViaWorkloadSlices: Added rank-based Pod ungating, prioritizing lower completion indexes for indexed Jobs when capacity is limited. This requires TopologyAwareScheduling to be enabled, but also applies to workloads using non-TAS flavors. (#18269, @mykysha)
- FailureRecovery: Fixed a bug where the KueueFailureRecovery condition and Warning event reported an incorrect grace period for Pods with a non-zero DeletionGracePeriodSeconds. Kueue now reports the correct combined grace period. (#18034, @kshalot)
- KueueViz: Fix "undefined" in taint and toleration labels on the ResourceFlavor page. (#18029, @onkar717)
- KueueViz: Fix YAML dialogs switching resources across namespaces (#18028, @weizhoublue)
- KueueViz: Fixed ClusterQueue name disclosure in Workload details when users lack LocalQueue read permission. (#18025, @weizhoublue)
- LeaderWorkerSet: Fixed a bug where changing the `kueue.x-k8s.io/priority-class` label could give a LeaderWorkerSet's Workloads different priorities. Kueue now resolves the WorkloadPriorityClass once and also updates Workloads that already use the class but have an old priority value. (#18332, @thc1006)
- Manifests: Fixed a bug that prevented the alpha-enabled manifest from installing alpha CRDs and starting the controller manager. The manifest now installs the alpha CRDs and configures compatible feature gates. (#18321, @Fazlul105)
- MultiKueue: Fixed a bug where an autoscaling elastic RayCluster that was preempted on the manager during a worker-side scale-up could keep its worker pods running indefinitely. The pods were no longer counted in the worker ClusterQueue usage, while the manager kept holding quota. (#18210, @kevin85421)
- MultiKueue: Fixed a bug where the Workload and Job on a worker cluster removed from a MultiKueueConfig kept running after their Workload was evicted and dispatched to another cluster, so the same job could run twice. This fix does not cover a kueue-controller-manager restart before the cleanup completes. (#17955, @henry3260)
- MultiKueue: Fixed a bug where the `The workload was admitted on "<worker>"` event was emitted on every reconcile of an admitted Workload. The event is now emitted once, when the MultiKueue admission check becomes `Ready`. (#18203, @unaimeds)
- MultiKueue: Fixed a bug where the remote copy of an autoscaling elastic RayCluster could be pointed back at a replaced workload slice after a worker-side scale-up. If the job was then preempted on the manager, its worker pods could keep running while the manager kept holding quota. (#17993, @kevin85421)
- MultiKueue: The manager no longer reads remote Workloads from worker clusters when it reconciles an elastic workload slice that was replaced by a newer slice. Many such slices could delay dispatching new Workloads after a manager restart or a worker reconnect. (#18249, @kevin85421)
- PriorityBoost: Fixed a bug where changing the kueue.x-k8s.io/priority-boost annotation on an admitted Workload without a WorkloadPriorityClass didn't requeue pending Workloads. (#18109, @PannagaRao)
- ProvisioningRequest: Fix a bug where workloads whose container or initContainer volumeMounts reference volumes added at runtime (StatefulSet and LeaderWorkerSet volumeClaimTemplates, JobSet volumeClaimPolicies) remained pending when the ClusterQueue had a ProvisioningRequest admission check, because the PodTemplate created for the ProvisioningRequest was rejected. (#18000, @vladikkuzn)
- ProvisioningRequest: Fixed a bug where one admission check waiting for its ProvisioningRequest could discard the status updates of the Workload's other provisioning checks, while still emitting `UpdatedAdmissionCheck` events for transitions that were never saved. (#18003, @thc1006)
- TAS: Added the Alpha TASResidualPodAccounting feature gate (disabled by default) to account for bound Pods after Workloads release quota and avoid unnecessary additional preemptions while their Pods are being cleaned up. Requires TopologyAwareScheduling. (#18194, @gola)
- TAS: Fixed a bug where replacing a failed node could move a Pod of a PodSet group, such as a LeaderWorkerSet leader, to a different topology domain than the rest of its group. Kueue now keeps the group in its required domain, or evicts the Workload when the domain has no room for the replacement. (#18020, @Narwhal-fish)
- WaitForPodsReady: Fixed a bug where a very large `timeoutSeconds` or `recoveryTimeoutSeconds` in the `kueue.x-k8s.io/wait-for-pods-ready` annotation could overflow into a small timeout and pass validation. Such values are now rejected for exceeding `waitForPodsReady.maxTimeoutOnWorkload`. (#18185, @nikhil3495)

### Other (Cleanup or Flake)

- CLI: Improved the `invalid resource group` error from `kueuectl create clusterqueue` to name the conflicting flavors and the resources each one covers. (#18097, @Eason09053360)
- DRA: Kueue now excludes invalid ResourceSlice pools from device matching and quota calculations, matching the DRA allocator’s pool validation. (#18188, @yindia)

## v0.20.4

Changes since `v0.20.3`:

## Actions Required Before Upgrading

### (No, really, you MUST read this before you upgrade)

- **Minor releases:** Review the `.0` release notes for each new minor version you cross; see: [`v0.19.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.19.0), [`v0.20.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.0).
- **Patch releases:** Review the patch release notes leading up to this version, but *only* within this minor release line; see: [`v0.20.1`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.1), [`v0.20.2`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.2), [`v0.20.3`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.3).

- Observability: Updated logging for scheduler, flavor-assignment, and preemption. Scheduler per-Workload messages stay at verbosity level 2 by default and move to level 3 when the LogLevelForSchedulerMainLoop feature gate is enabled. The "Workload skipped from admission" message moved from level 0 to level 2, or 3 with the gate.
  
  If your dashboards, alerts or log queries depend on Kueue log messages, keys or verbosity levels,
  review them before upgrading. For the complete list of logging changes, see https://github.com/kubernetes-sigs/kueue/pull/17746. If you enable the LogLevelForSchedulerMainLoop feature gate, set the log level to 3 or higher to keep the scheduler's per-Workload messages. (#17835, @mimowo)
 
## Changes by Kind

### Bug or Regression

- CLI: Fixed the usage line of `kueuectl delete workload` to show that it accepts multiple names, that names and `--all` are mutually exclusive, and that `--all-namespaces` works only with `--all`. (#17924, @mbobrovskyi)
- DRA: Fixed a bug where CEL device availability checks counted devices from stale or incomplete ResourceSlice pools, so a Workload could reserve quota for devices the DRA allocator cannot use. (#17706, @junnhwan)
- DRA: Fixed a bug where Workloads whose device requests come from LimitRange defaults stayed pending after a matching DeviceClass was created. (#17864, @weizhoublue)
- DynamicQuotaOrchestrator: Prevent stale CapacityProvider synchronization status from driving effective-capacity computation after provider specification updates. (#17709, @Om-Beast)
- ElasticJobsViaWorkloadSlices: Fixed a bug where `WaitForPodsReady` could treat an elastic batch Job as not ready while a replacement Workload slice was pending admission. Kueue now evaluates readiness against the granted replica count in the latest admitted slice. (#17816, @mszadkow)
- ElasticJobsViaWorkloadSlices: Fixed a bug where an admitted elastic Workload could be evicted with `PodsReadyTimeout` while its scale-up Workload slice waited for quota, even after its Pods became ready. Kueue now updates `PodsReady` on the admitted Workload slice. (#17765, @kevin85421)
- ElasticJobsViaWorkloadSlices: Fixed a bug where, with `SchedulingEquivalenceHashing` enabled, a replacement workload slice that fits could be deferred because another replacement slice with the same requests did not fit. (#17682, @Narwhal-fish)
- FairSharing: Fixed a bug where a workload could be blocked from reclaiming its parent Cohort's nominal quota when that Cohort's DominantResourceShare was inflated by borrowing on an unrelated flavor. The nominal-quota preemption claim is now evaluated at the level where the preemptor's and target's subtrees meet, so descendants of a Cohort get preferential access to the Cohort's own nominal quota, and a ClusterQueue within its own nominal quota no longer preempts across a borrowing parent Cohort. (#17798, @amitaekbote)
- Job integrations: Fixed a bug where a job created right after its namespace could stay suspended without a Workload until the next informer resync. (#17843, @Narwhal-fish)
- KueueViz: Fixed a bug where the workloads dashboard, cohort, ClusterQueue, and ResourceFlavor websockets could push live updates when a related resource changed, even if the caller lacked cluster-wide watch permission for that resource. Callers without that permission still receive the initial snapshot filtered by their list permissions. (#17755, @HarshithaMS005)
- KueueViz: Fixed the workload owner reference always showing "N/A". (#17667, @onkar717)
- MultiKueue & LeaderWorkerSet: Fixed a bug where finishing, preempting, or scaling down one group of a LeaderWorkerSet deleted the LeaderWorkerSet on the worker cluster, stopping and recreating the other groups still running there. Kueue now deletes the remote LeaderWorkerSet only after its last group is removed from the worker. (#17644, @henry3260)
- MultiKueue: Fix a bug where a gated manager Pod kept the status copied from the worker Pod after its workload was evicted on the worker and requeued. (#17738, @marina-gonzalez-alvarez)
- MultiKueue: Immediately resynchronize workloads when a worker watch reconnects instead of waiting for the next polling interval. (#17845, @Kunal241207)
- Observability: Fixed a bug where, with the `CustomMetricLabels` feature gate enabled and a custom label taken from Workloads, a Workload deleted or relabeled right after admission could keep its stored label values in memory, or leave `kueue_admitted_active_workloads` and `kueue_local_queue_admitted_active_workloads` at -1 for its old label values and +1 for the new ones. (#17868, @thc1006)
- RayCluster: Added the Alpha RayClusterHeadPodReady feature gate, disabled by default. Enable it to use head readiness for PodsReady checks so unready workers do not block readiness of a usable head. Enabling this feature requires KubeRay v1.3.0 or later. (#17603, @kevin85421)
- Scheduler: Fixed a bug where a PodSet total past the largest Quantity was stored in `resourceUsage` as MaxInt64. The cache then under-counted that usage, and an even Pod count made the admission webhook reject the Workload on every retry. Kueue now records a total that fits in a Quantity, and sets `QuotaReserved=False` with reason `UnrecordableResourceUsage` when the total cannot be stored. (#17665, @HarshithaMS005)
- TAS: Fix feasible elastic Workload slice replacements being rejected during preemption because the predecessor's topology usage was counted twice. (#17792, @gola)
- TAS: Fixed a bug that could prevent grouped PyTorchJob and JobSet pods submitted through AppWrapper from receiving index-based topology placement when no pod index offset was set. Kueue now applies the default offset. (#17954, @weizhoublue)
- TAS: Fixed a bug where Pods of Kubeflow Jobs (v1), such as PyTorchJob, and of MPIJobs without `runLauncherAsWorker` in a `kueue.x-k8s.io/podset-group-name` PodSet group were ungated without rank ordering, and the topology ungater logged an error on every reconcile. Kueue now sets `kueue.x-k8s.io/pod-index-offset: "0"` on their grouped Pod templates when it starts the job. This applies to workloads admitted after the upgrade. (#17730, @henry3260)
- TAS: Fixed a bug where Pods of a TrainJob in a `kueue.x-k8s.io/podset-group-name` PodSet group were ungated without rank ordering, and the topology ungater logged an error on every reconcile. Kueue now sets `kueue.x-k8s.io/pod-index-offset: "0"` on these Pods when it starts the TrainJob. This applies to workloads admitted after the upgrade. (#17871, @henry3260)
- TAS: Fixed a bug where a Workload with multiple PodSets reported an empty (Pending) QuotaReserved reason when one PodSet needed preemption for quota and another failed topology placement even on an empty cluster. The topology failure is now reported as TopologyPlacementFailed. (#17617, @mimowo)
- TAS: Fixed a bug where an MPIJob with `runLauncherAsWorker` that set `kueue.x-k8s.io/pod-index-offset` alongside `kueue.x-k8s.io/podset-group-name` was admitted but never started, while holding quota. Kueue now accepts `"1"`, which matches the offset implied by the PodSet group, and rejects other values; remove the annotation from existing MPIJobs that use another value. (#17666, @henry3260)
- TAS: Fixed a bug where the `Active` condition message of a ClusterQueue listed TAS flavors without a Topology in a random order, which could cause repeated status updates of the ClusterQueue. The flavors are now listed in name order. (#17913, @spicysharkco)
- TAS: Fixed a bug where the pending message of a Workload with several PodSets that could not be placed could name a different PodSet in each scheduling cycle. Kueue now reports the first failed PodSet in alphabetical order. (#17624, @henry3260)

## v0.20.3

Changes since `v0.20.2`:

## Actions Required Before Upgrading

### (No, really, you MUST read this before you upgrade)

- **Minor releases:** Review the `.0` release notes for each new minor version you cross; see: [`v0.19.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.19.0), [`v0.20.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.0).
- **Patch releases:** Review the patch release notes leading up to this version, but *only* within this minor release line; see: [`v0.20.1`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.1), [`v0.20.2`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.2).

## Changes by Kind

### Feature

- MultiKueue: Added support for RayService in-tree autoscaling on worker clusters using elastic workload slices. Requires the MultiKueueRayInTreeAutoscaling feature gate. (#17466, @kevin85421)
- Scheduling: Improved classical preemption performance by reusing candidate ordering and generating candidates on demand. Enable it with the alpha ClassicalPreemptionCandidateOrderCache feature gate (disabled by default). (#17296, @zhengchenyu)

### Bug or Regression

- ConcurrentAdmission: Fixed a bug where a parent `Workload` could remain admitted on a flavor removed from its `ClusterQueue` when a surviving variant was already admitted. The parent is now marked for eviction so it can be re-admitted on a remaining flavor. (#17337, @yuluo-yx)
- DRA: Fixed a bug where a workload requesting a DeviceClass by its implicit extended resource name `deviceclass.resource.kubernetes.io/<class>` was treated as an ordinary extended resource, so its quota was not charged to the `deviceClassMappings` logical resource and the workload could stay pending. (#17434, @henry3260)
- Deployment, StatefulSet & LeaderWorkerSet: Fixed a bug where, once a WorkloadPriorityClass named `default` existed, updates to an object with ready replicas and no `kueue.x-k8s.io/priority-class` label were rejected, even when Kueue did not manage the object. Kueue no longer adds the default WorkloadPriorityClass to such objects on update. (#17309, @henry3260)
- Elastic workloads: Fixed Pods remaining Pending after scale-up when ElasticJobsViaWorkloadSlicesForProvisioningRequests is enabled. ProvisioningRequests belonging to a replaced workload slice are now retained while their capacity bookings remain valid. (#17359, @neilb-dotcom)
- ElasticJobsViaWorkloadSlices: Fixed a bug where an elastic Workload replacement slice that grows one PodSet and shrinks another could remain pending when the growing PodSet appeared before the shrinking PodSet in `spec.podSets`. (#17561, @abhayjoshi201)
- Fixed a bug where setting a ClusterQueue's `stopPolicy` to `HoldAndDrain` did not evict admitted Workloads whose LocalQueue was held or deleted. (#17480, @henry3260)
- Jobs: Fixed a bug where a Job could adopt an unrelated, already finished prebuilt Workload and run without quota management. Kueue now stops the Job instead. (#16994, @bolubo)
- KueueViz: Fix the workload details page failing when the Workload's LocalQueue was deleted. (#17275, @onkar717)
- KueueViz: Fixed a bug where a backend component failure could prevent graceful HTTP server shutdown. KueueViz now shuts down the server and stops the components before reporting the failure. (#17471, @fat-catTW)
- KueueViz: Fixed a bug where an unknown KUEUEVIZ_AUTH_MODE value could start the backend without authentication and authorization middleware. KueueViz now exits with an error unless the value is Disabled or TokenReview. (#17311, @fat-catTW)
- KueueViz: Fixed a bug where distinct user group or extra attribute sets could incorrectly share a cached authorization result. (#17408, @fat-catTW)
- KueueViz: Fixed a bug where the cohorts list exposed ClusterQueue names to users without permission to list ClusterQueues. (#17300, @henry3260)
- KueueViz: Fixed links to missing ClusterQueues and Cohorts, such as "N/A" on the dashboard linking to `/cluster-queue/undefined`. (#17405, @onkar717)
- KueueViz: Fixed the ResourceFlavor detail page always showing "None" for node labels and node taints. (#17329, @onkar717)
- KueueViz: Fixed the dashboard tooltip of a preempted workload not linking to the preemptor workload. (#17428, @onkar717)
- LeaderWorkerSet: Fixed a bug where changing the `kueue.x-k8s.io/queue-name` label while no replica was Ready, but a Workload already held a quota reservation, made the LeaderWorkerSet reconciler fail on every retry and left the Workload in the old queue. Kueue now rejects the change in that case. (#17307, @Andrushika)
- MultiKueue: Fixed a bug where `serveConfigV2` updates to a RayService with in-tree autoscaling were not propagated to the worker cluster when `MultiKueueRayInTreeAutoscaling` was enabled. (#17513, @kevin85421)
- MultiKueue: Fixed a regression where `MultiKueueOrchestratedPreemption`, enabled by default since v0.20, added two status writes for every Workload replicated to a worker cluster, reducing MultiKueue admission throughput. `status.preemptionGates` no longer lists a `Closed` state for gates that have not been opened; such gates remain closed. (#17468, @YQ-Wang)
- MultiKueue: Fixed batch/Job re-dispatch eviction loop caused by status.failed counter rejection on Kubernetes 1.35+. (#17569, @mishradwaterlaw)
- MultiKueue: Fixed manager startup failure when the MultiKueueClusterProfile feature gate is enabled but the ClusterProfile CRD is not installed. (#17228, @yindia)
- Observability: Fixed `kueue_local_queue_admitted_active_workloads` doubling after a ClusterQueue custom label change, and going negative after a LocalQueue label change. (#17435, @Andrushika)
- Observability: Improved Workload controller logging:
  - Log Workload inadmissibility and recovery from DRA validation errors at verbosity 3, after the corresponding status update succeeds. DRA validation failures no longer produce error logs on every reconcile.
  - Move routine per-Workload messages from verbosity 2 to 3 or higher to reduce log noise.
  - Rename the `queue` and `prevQueue` log keys to `localQueue` and `prevLocalQueue`, and include the namespace in LocalQueue references.
  - Identify the failed operation in reconciliation errors. If updating the Workload status after a DRA failure also fails, report both errors.
  
  DRA: Fixed a case where a Workload kept `Requeued=True` after DRA validation failed again. The controller now sets `Requeued=False` even if the same validation error is already recorded in the Workload status. (#17332, @mimowo)
- Pod integration: Fixed a bug where a pod group's new Workload could be built from a pod still terminating on a node, pinning it there so it could not be admitted. The fix is on by default through the Beta `FinalizeTerminatingPodGroups` feature gate. (#17501, @anguszzzz)
- RayCluster: Fixed a bug where worker PodSet counts could fall below KubeRay’s minimum replica count, leaving workers scheduling-gated when capacity became available. Kueue now respects worker replica bounds when calculating PodSet counts. (#17366, @kevin85421)
- Scheduling: Fixed a bug that could delay workload admission after leader failover when the new leader lacked Cohort quota. Kueue now keeps Cohorts in the scheduler cache on every replica. (#17404, @dundysm)
- Scheduling: Fixed a bug where every Workload event built the Workload's effective resources and scheduling hash for the DRA check even when no DeviceClass backs an extended resource, and compared whole PodSpecs to detect resource defaults, adding avoidable CPU overhead to the Workload controller. (#17444, @sohankunkerkar)
- Scheduling: Fixed a bug where fair-sharing preemption could repeatedly evict and re-admit Workloads when a preemptor was within nominal quota for one requested resource but still borrowing another. (#17349, @fat-catTW)
- Scheduling: Fixed a bug where the scheduler cache could drop an admitted Workload when its admission write was committed but the client observed an error, such as a timeout. This left the ClusterQueue's usage under-counted until the Workload's next update. (#17474, @kaushik229)
- StatefulSet: Fixed a bug where scaling a StatefulSet to zero released its Workload's quota while its Pods were still running, which could let other Workloads be admitted onto resources still in use. (#17540, @gola)
- TAS: Fixed a bug where Pods in a PodSet group whose indexes start from 0, such as JobSet or Ray workers, were ungated without rank ordering, which could split a `kueue.x-k8s.io/podset-slice-required-topology` slice across topology domains. Kueue now sets `kueue.x-k8s.io/pod-index-offset: "0"` on grouped JobSet and Ray Pod templates when it starts the job, which replaces the PodSet group offset. This applies to workloads admitted after the upgrade. (#17512, @henry3260)
- TAS: Fixed a bug where a Workload could be admitted onto a node whose Pod slots had run out earlier in the same scheduling cycle, or onto a node or topology domain with room for only some of its PodSets, leaving Pods Pending. In a ClusterQueue with a `pods` quota, a PodSet whose Pods request no resources can now be admitted. (#17327, @thc1006)
- TAS: Fixed a bug where a cold-started scheduler could admit workloads onto occupied nodes before existing ClusterQueues and their admitted Workloads were loaded into its cache. Kueue now waits for cache-filling handlers to process their initial data before scheduling. (#17455, @dundysm)
- TAS: Fixed a bug where replacing a failed node never completed for a Workload with some Pods already succeeded, leaving the recreated Pod gated. Kueue now keeps the admitted Pod count and resource usage when it updates the topology assignment. (#17502, @Narwhal-fish)
- TAS: Fixed a bug where waiting Workloads could remain inadmissible after a deactivated Workload's Pods finished terminating when SchedulerLibraryIntegration was enabled. Kueue now requeues them for admission. (#17608, @kshalot)
- TAS: Fixed a bug where, with `ElasticJobsViaWorkloadSlicesWithTAS` enabled, Pods left after an elastic Job scale-down could be ungated into topology domains assigned to Pods at lower ranks. Kueue also no longer logs the `failed to read rank information from pods` error on every reconcile of a TAS Indexed Job with completions above parallelism. (#17339, @ivnovakov)
- TrainJob: Fixed a bug where a TrainJob was never admitted when a Workload with the same name as the TrainJob existed in the same namespace. (#17571, @henry3260)

### Other (Cleanup or Flake)

- Logging: Added the Alpha feature gate LogLevelForSchedulerMainLoop (disabled by default) to move eight scheduler progress messages from verbosity 2 to verbosity 3. Enable it with --feature-gates=LogLevelForSchedulerMainLoop=true to reduce scheduler log volume at verbosity 2. If you enable this gate and rely on these logs for observability dashboards, set logging verbosity to 3 or higher. (#17370, @kevin85421)
- Observability: Improved the performance of LocalQueue pending-workload metrics by avoiding a scan of all pending workloads in the ClusterQueue on each queue change. (#17416, @sohankunkerkar)
- Observability: Improved the performance of LocalQueue pending-workload metrics with Workload custom metric labels by avoiding a scan of all pending workloads in the ClusterQueue on each queue change. (#17452, @sohankunkerkar)
- Scheduling: Reduced the CPU cost of Workload events by computing the scheduling equivalence hash only for Workloads in the queue. (#17514, @sohankunkerkar)

## v0.20.2

Changes since `v0.20.1`:

## Actions Required Before Upgrading

### (No, really, you MUST read this before you upgrade)

- **Minor releases:** Review the `.0` release notes for each new minor version you cross; see: [`v0.19.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.19.0), [`v0.20.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.0).
- **Patch releases:** Review the patch release notes leading up to this version, but *only* within this minor release line; see: [`v0.20.1`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.1).

## Changes by Kind

### Feature

- KueueViz: The workloads dashboard now shows the Pods of pod group Workloads, including StatefulSet and LeaderWorkerSet Workloads. (#17186, @henry3260)

### Bug or Regression

- CLI: Fixed a bug that caused kueuectl create clusterqueue to reject quota specifications with hyphenated resource names. Kueue now accepts these resource names. (#16987, @Dasmat13)
- CLI: Fixed a bug where `kueuectl list workload` failed with "resource name may not be empty" when a pending Workload had no `spec.queueName`. Such Workloads are now listed with empty LocalQueue and ClusterQueue columns. (#16986, @tenzen-y)
- CLI: Fixed a bug where `kueuectl version` printed only the client version, without the controller manager image, when Kueue was installed with Helm under a release name other than `kueue`. (#16953, @Eason09053360)
- CLI: Fixed a bug where kueuectl list workload --for could list workloads more than once when a paginated job-UID search ended with an empty page. (#17084, @Huangpinhan)
- CLI: Skip remote ClusterQueue lookup in create localqueue when using --dry-run=client. (#17109, @Dasmat13)
- Configuration: Fixed the `admissionFairSharing.usageSamplingInterval` and `admissionFairSharing.resourceWeights` validation errors to report the value at the field they name. (#16943, @thc1006)
- DRA: Fixed a bug where a Workload updated while the scheduler was processing it could be requeued with quota charges computed for its previous spec, causing over- or under-admission. Kueue now hands such a Workload back to the workload controller to recompute its charges. (#17208, @Anjali-Chauhan1)
- ElasticJobsViaWorkloadSlices: Fixed a bug where an admission retry could cause a zero-count PodSet to lose a suitable flavor and block later scale-up. Kueue now selects a suitable flavor across retries. (#17107, @prash2512)
- FairSharing: Fixed the preemption bug where workloads within nominal quota were preempted if the ClusterQueue borrowed on an uncontested flavor or within an internal sub-cohort. (#17031, @akshat-lakhera)
- JobSet: Fixed a bug where an evicted Workload could keep its quota reserved, and was not requeued, if a JobSet restart had recreated child Jobs that had already succeeded. (#17215, @MaysaMacedo)
- KueueViz: Fix the workload Status column showing the first condition type instead of the workload status. (#17191, @onkar717)
- KueueViz: Fixed a bug where the backend HTTP server could hang indefinitely during graceful shutdown if active HTTP requests did not complete. The server now enforces a 30-second shutdown timeout. (#17198, @fat-catTW)
- KueueViz: Fixed indefinite loading on the Local Queues, Cluster Queues, Cohorts, and Resource Flavors pages when no resources are found. (#17175, @weizhoublue)
- KueueViz: The namespaces websocket now only provides LocalQueue-backed live updates to users with cluster-wide watch access to LocalQueues. Users without that permission still receive the initial namespace snapshot filtered by their list permissions. (#17180, @fat-catTW)
- Observability: Fixed a bug where `kueue_cluster_queue_weighted_share` and `kueue_replaced_workload_slices_total` kept reporting a deleted ClusterQueue, and `kueue_cluster_queue_weighted_share` kept a stale series with the old `cohort` label after a ClusterQueue moved to another Cohort. (#17239, @tenzen-y)
- Observability: Fixed a bug where custom-label updates to a ClusterQueue or LocalQueue could leave stale metric gauge series in Prometheus. (#17219, @akshat-lakhera)
- Observability: Fixed a bug where deleting a ClusterQueue could remove the `kueue_cohort_subtree_quota` and `kueue_cohort_subtree_resource_reservations` series of its Cohort while other ClusterQueues or child Cohorts remained in it. (#16941, @henry3260)
- Pod, AppWrapper & Kubeflow Jobs: Fixed a bug where changing the `kueue.x-k8s.io/queue-name` label of a suspended job to an invalid LocalQueue name was accepted, so the Workload could not move to the new queue and the job reconciler failed on every retry. Kueue now rejects the update. (#16972, @tenzen-y)
- Pod: Avoid counting a terminating Pod's deletion grace period twice when deciding whether its PodGroup still holds quota. (#17077, @gola)
- Pod: Fixed a bug where, with `SkipReassignmentForPodOwnedWorkloads` enabled, a Workload owned by a single Pod that was preempted or evicted due to node failures while its Pod was still scheduling-gated (for example while an AdmissionCheck was pending) stayed parked with `Requeued=False` forever and its Pod was never deleted. Such Workloads are now requeued, and Workloads already left in that state by an earlier version are requeued on upgrade. (#17173, @nsega)
- Pods: Fixed a bug where a Pod could bypass ClusterQueue quota by setting the kueue.x-k8s.io/role-hash annotation to another role's value and running an oversized Pod under that role's reservation. Kueue now verifies, before removing the scheduling gate, that each Pod of a group fits the effective spec (LimitRange and RuntimeClass adjustments applied) of the PodSet its role hash names; a Pod that does not fit is kept gated and a Warning event is emitted. The gated Pod does not fail the Workload or disturb running peers, but the group cannot become PodsReady until the Pod is replaced by one that fits; with waitForPodsReady, the Workload is evicted and requeued (up to the requeue limit).
  The check is controlled by the Alpha PodIntegrationVerifyRoleRequests feature gate, disabled by default on this release. (#17123, @vladikkuzn)
- RayService: Fixed webhook validation errors referencing `spec.rayClusterSpec` instead of the actual API field `spec.rayClusterConfig`. (#17097, @cryo-zd)
- Scheduling: Fixed a bug that could prevent ClusterQueues in the same tree from requeueing workloads when quota became available after a Cohort cycle was resolved. (#17079, @henry3260)
- Scheduling: Fixed a bug where a Workload that needed to borrow quota could not preempt Workloads in its own ClusterQueue, even when withinClusterQueue allowed preemption. Kueue now preempts those Workloads. (#17010, @zhengchenyu)
- SparkApplication: Fixed a bug where a SparkApplication without `spec.executor.instances` could not be suspended when its Workload was evicted or deactivated, because Kueue wrote back an invalid `instances: 0`. (#16968, @tenzen-y)
- TAS: Fixed a bug where a workload with non-adjacent PodSet group members (for example, a JobSet) could start with another PodSet's labels and node selectors, leaving some Pods scheduling-gated. (#17089, @apullo777)
- TAS: Fixed a bug where topology preemption could exclude workloads on overlapping TAS flavors, even when removing them could make the incoming workload fit. With `TASHandleOverlappingFlavors` enabled, Kueue now considers those workloads as candidates. (#16919, @Nilsachy)
- TAS: Fixed a bug with `FlavorFungibilityPreserveScanProgress` enabled where workloads using `TryNextFlavor` could repeatedly retry a topology-blocked `ResourceFlavor` or skip viable borrowing flavors across scheduling cycles when all flavors required borrowing or when a later flavor had nominal quota. (#17070, @j-skiba)
- TAS: Improved required-topology placement failure messages to identify the required level and explain that all Pods must fit in a single topology domain. (#17172, @HasonoCell)
- Workload: Fixed the validation message shown when changing `spec.maximumExecutionTimeSeconds` on an admitted Workload to say "immutable while the workload is admitted" instead of "while workload quota reserved". (#16946, @thc1006)
- Workload: Reject negative Pod overhead when WorkloadValidateResourcesAreNonNegative is enabled. (#17201, @nareshpatel1015)

## v0.20.1

Changes since `v0.20.0`:

## Actions Required Before Upgrading

### (No, really, you MUST read this before you upgrade)

- **Minor releases:** Review the `.0` release notes for each new minor version you cross; see: [`v0.19.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.19.0), [`v0.20.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.0).

## Changes by Kind

### Feature

- ElasticJobsViaWorkloadSlices: Fixed a bug where elastic Pods ungated for a ProvisioningRequest could carry the consume-provisioning-request annotation without provisioning-class-name when they were created before the job template was stamped. Kueue now applies both annotations, preventing such Pods from being pinned by the cluster autoscaler to nodes that are never created. (#16543, @neilb-dotcom)

### Bug or Regression

- CLI: Fixed a bug where `kueuectl create clusterqueue` failed with "must match the name in coveredResources" when flavors listed the same resources in a different order, for example `--nominal-quota "alpha:cpu=1;memory=1,beta:memory=2;cpu=2"`. (#16544, @Eason09053360)
- CLI: Fixed a bug where `kueuectl delete workload` deleted the owning batch/v1 Job but left its Pods running and the Workload in place. Owners are now deleted with background propagation, matching `kubectl delete`. (#16511, @Eason09053360)
- ElasticJobsViaWorkloadSlices: Fixed a bug where a replacement Workload could remain pending when one PodSet shrank below its predecessor's grant while another grew. (#16892, @weizhoublue)
- ElasticJobsViaWorkloadSlices: Fixed a bug where resizing an elastic job could let the scheduler admit workloads beyond a cohort's quota in the same scheduling cycle. With ElasticJobsViaWorkloadSlicesWithTAS enabled, the replaced slice's topology usage no longer defers other workloads to the next scheduling cycle. (#16601, @apullo777)
- FairSharing: Fixed `kueue_cohort_weighted_share` to report `NaN` instead of `+Inf` when a zero-weight Cohort is borrowing quota, matching its help text and `kueue_cluster_queue_weighted_share`. (#16818, @abhayjoshi201)
- FairSharing: Fixed a bug where a ClusterQueue or Cohort whose weighted share exceeded the int64 range could report a negative `status.fairSharing.weightedShare`. Such a share is now reported as the int64 maximum. (#16592, @thc1006)
- FairSharing: Fixed a bug where a ClusterQueue or Cohort with weight 0 that borrowed only resources its Cohort had nothing lendable for got a weighted share of 0 instead of the maximum, and was ranked as if it were within its quota. (#16567, @thc1006)
- FairSharing: Fixed a bug where a borrowing ClusterQueue or Cohort with a very large weight, such as 1e308, could report a `status.fairSharing.weightedShare` of 0 and be ranked as if it were within its quota. Kueue now keeps such a share above zero: the status reports 1, and the `kueue_cluster_queue_weighted_share` and `kueue_cohort_weighted_share` metrics report the smallest positive float64 value. (#16584, @thc1006)
- FairSharing: Fixed a bug where restoring same-`ClusterQueue` workloads could make cross-`ClusterQueue` preemption targets violate fair-sharing rules and cause preemption loops. Kueue now validates targets against the final simulated post-admission state. (#16912, @JanKaczmarski)
- JobFramework: Fixed Workloads inheriting Kueue's internal labels and annotations from the Job or Pod when they were listed in labelKeysToCopy or as custom metric sources. (#16773, @thc1006)
- KueueViz: Fix the LocalQueue detail page missing the Status cell in the workloads table and returning null instead of an empty array for queues with no workloads. (#16692, @Dasmat13)
- KueueViz: Fix the workload detail page not showing the ClusterQueue name and preemption state. (#16608, @onkar717)
- KueueViz: Fixed a bug where the workloads dashboard listed unrelated Pods for Workloads without a `kueue.x-k8s.io/job-uid` label, such as pod groups. Such Workloads now show an empty Pods list. (#16702, @henry3260)
- MultiKueue: Enabling MultiKueueRayInTreeAutoscaling now requires SkipChildJobSuspension to be enabled. Kueue reports a startup validation error if this dependency is disabled or omitted. (#16814, @kevin85421)
- MultiKueue: Fixed a bug where a replaced workload slice could keep holding quota on a worker cluster when the scheduler failed to finish it after admitting the replacement slice. (#16772, @kevin85421)
- Observability: Fix stale pending-workload metrics when LocalQueues are created, resumed, stopped, or deleted, including Workloads observed before their LocalQueue. (#16890, @tomsen02)
- Observability: Fixed a bug where the `kueue_replaced_workload_slices_total` metric was not exposed on the metrics endpoint. (#16763, @Narwhal-fish)
- Observability: Fixed stale `kueue_pending_workloads` series that remained after a ClusterQueue was stopped or resumed when `CustomMetricLabels` was enabled with a Workload-sourced custom label, which caused pending workloads to be double-counted. (#16871, @kevin85421)
- Observability: Refresh pending-workload metrics when ClusterQueues stop or resume, without relying on subsequent Workload updates. (#16891, @tomsen02)
- Ray integrations: Fixed a bug where workloads with worker groups using replicas and numOfHosts were not admitted because SubGroupCount and topology index labels were missing from the topology request. The KubeRayEvictOnInconsistentTopologyRequest feature gate is disabled by default, allowing existing workloads to continue running with old topology requests. (#15677, @spencer-p)
- Ray integrations: Use zero instead of one as the worker replica fallback when replicas is absent, matching the KubeRay CRD default. (#16908, @kevin85421)
- RayService: Added the Alpha `KubeRayServiceUsingTopLevelSuspend` feature gate, disabled by default, to opt in to top-level `spec.suspend` handling. Upgrade KubeRay to v1.7.0 or newer before enabling the gate. (#16882, @kevin85421)
- Scheduling: Fixed a bug where Workloads blocked by a closed preemption gate could retain a stale `QuotaReserved` condition and `status.resourceRequests`. Such Workloads now report the `PreemptionGated` reason on the `QuotaReserved` condition instead of `AdmissionGated`. (#16699, @henry3260)
- Scheduling: Fixed a bug where a CPU amount past the Quantity limit appeared in quota messages without the milli suffix, so it read as cores. (#16716, @HarshithaMS005)
- Scheduling: Fixed a bug where a Workload whose total request exceeded the int64 range could be admitted against a quota it did not fit. (#16549, @HarshithaMS005)
- Scheduling: Fixed a bug where partial admission of a PodSet whose total request overflowed int64 could admit more Pods than the quota allows, because the reduced request was derived from the saturated total instead of the per-Pod request. (#16519, @thc1006)
- StatefulSet: Fixed a bug where changing a StatefulSet’s queue while its Workload held quota could cause repeated Workload update failures when the StatefulSet had no ready replicas. Kueue now rejects the queue change until the Workload releases its quota. (#16705, @weizhoublue)
- StatefulSet: Fixed a bug where labels listed in `integrations.labelKeysToCopy`, and the labels and annotations used as `CustomMetricLabels` sources, were not copied from a StatefulSet into its Workload. (#16751, @nsega)
- TAS: Fixed a bug where a Workload using delayed topology assignment or failed node replacement could lose its quota reservation, and for a failed node replacement also its admission. (#16491, @apullo777)
- TAS: Fixed a bug where a Workload using delayed topology assignment or failed node replacement could miss a scheduling retry until it was updated again. (#16503, @apullo777)
- TAS: Fixed a bug where a second scheduling pass (failed-node replacement or delayed topology assignment) computed from an outdated Workload could overwrite a newer admission or drop status updated in the meantime, such as an Evicted condition. The scheduler now rejects the stale write, keeps the Workload's reservation, emits an OutdatedScheduleCycle event and retries the second pass. (#16858, @anguszzzz)
- TAS: Fixed a bug where an elastic Workload with a TAS PodSet group could reassign its running leader to a different domain when the workers scaled up from zero, with the `ElasticJobsViaWorkloadSlicesWithTAS` feature gate enabled. (#16820, @Narwhal-fish)
- TAS: Fixed a bug where stuck pods could break rank-based pod ungating after node replacement or workload re-admission. (#16796, @pajakd)
- TAS: Fixed a scheduler panic when an elastic Workload scaled the workers of a PodSet group from 0 to the same count as the leader, with the `ElasticJobsViaWorkloadSlicesWithTAS` feature gate enabled. (#16810, @Narwhal-fish)
- TAS: Fixed workloads with non-adjacent PodSet group members getting stuck during flavor-scan resume or delayed/failed-node topology reassignment. (#16757, @apullo777)
- TAS: With `KueueDRADeviceFeasibility` enabled, fixed a bug where PodSets of one Workload could be placed on a node whose device plugin publishes fewer devices of a DRA-backed extended resource than they need together, leaving Pods Pending. The same miscount could keep an elastic scale up pending. (#16809, @thc1006)

### Other (Cleanup or Flake)

- AgentSkills: Do not require the acknowledgment that the skills are experimental. (#16865, @mimowo)
- ConfigAPI: Kueue logs configured internal labels in integrations.labelKeysToCopy at startup. Kueue does not copy these labels to a Workload. (#16874, @thc1006)

## v0.20.0

Changes since `v0.19.0`:

## Actions Required Before Upgrading

### (No, really, you MUST read this before you upgrade)

- **Minor releases:** Review the `.0` release notes for each new minor version you cross; see: [`v0.18.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.18.0), [`v0.19.0`](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.19.0).

- AFS: LocalQueue usage is now accounted from quota reservation rather than admission for ClusterQueues using UsageBasedAdmissionFairSharing. AdmissionFairSharingAnchorAtQuotaReservation is Beta and enabled by default in v0.20.
  
  If you explicitly disable AdmissionFairSharing, also disable AdmissionFairSharingAnchorAtQuotaReservation before upgrading to v0.20, or Kueue will reject the configuration at startup. Before rolling back to a release that does not recognize AdmissionFairSharingAnchorAtQuotaReservation, remove it from the configuration. (#15000, @apullo777)
 - API: Kueue no longer serves kueue.x-k8s.io/v1beta1. 
  
  Update manifests and API clients to v1beta2 before upgrading. Run the [migration script](https://raw.githubusercontent.com/kubernetes-sigs/kueue/main/hack/migrate-to-v1beta2.sh) before upgrading to rewrite existing objects in v1beta2 storage. (#14558, @mbobrovskyi)
 - DRA & ResourceTransformation: Fixed a bug where DRA device-class mapping or a resource transformation under the reserved resource name `pods` was silently discarded or left the Workload permanently pending.
  
  Remove or rename those entries before upgrading, or the kueue-controller-manager will fail to start. Renaming a mapping name or an `outputs` key also requires updating the matching ClusterQueue `nominalQuota` entries in the same change. (#13989, @thc1006)
 - DRA: Fixed missing quota charges for Pod overhead and transformation outputs that share a DRA resource name. Restartable init-container requests are now counted alongside regular-container requests. 
  
  Review ClusterQueue quotas for mapped logical resources and contributions still charged under original resource names. When both use one name, quota must cover their sum. With BlockUndeclared, uncovered contributions leave Workloads pending; with IgnoreUndeclared, they are not charged. Corrected accounting applies when Workloads are evaluated. (#14154, @thc1006)
 - KueueViz: Added Kubernetes RBAC checks through SubjectAccessReview for API and WebSocket requests when authentication is enabled.
  
  Ensure users have the get, list, and watch permissions needed for their views. For non-Helm or custom RBAC installations, ensure the backend ServiceAccount can create subjectaccessreviews in the authorization.k8s.io API group. The Helm chart includes this permission. (#13810, @mykysha)
 - LeaderWorkerSet: Fixed a quota bypass where raising `spec.leaderWorkerTemplate.size` on an already-admitted, Kueue-managed LeaderWorkerSet ran more pods per group than the reserved quota covered. `spec.leaderWorkerTemplate.size` is now immutable while the LeaderWorkerSet is managed by Kueue, behind the new `LWSImmutableGroupSize` feature gate (Beta, enabled by default). `spec.replicas` stays mutable.
  
  If you change `spec.leaderWorkerTemplate.size` on a Kueue-managed LeaderWorkerSet, recreate it at the new size instead, or disable the `LWSImmutableGroupSize` feature gate to keep the previous behavior, which also restores the quota bypass. (#13279, @ivnovakov)
 - Observability: Kueue now rejects invalid metrics.localQueueMetrics.localQueueSelector values at startup. Previously, enabled LocalQueue metrics included all queues when this selector was invalid.
  
  Correct invalid selectors before upgrading if metrics.localQueueMetrics.enable is true. (#16379, @weizhoublue)
 - RayService: Starting in v0.20, the Beta `RayServiceValidateUpgradeStrategy` feature gate is enabled by default.
  
  Kueue-managed RayServices that use zero-downtime upgrades must enable the `ElasticJobsViaWorkloadSlices` feature gate and set the `kueue.x-k8s.io/elastic-job` annotation to `"true"`. To disable zero-downtime upgrades, explicitly set `spec.upgradeStrategy.type` to `None`. (#16094, @kevin85421)
 - SparkApplication: Fixed a bug where Workloads reserved less CPU and memory than Spark requests for the driver and executor Pods, because `cores`, `memoryOverhead` and Spark's default memory overhead were ignored. Kueue now reserves the same CPU and memory that Spark requests. Memory values must use the Java format accepted by Spark (for example `512m` or `2g`); Kubernetes-style values such as `512Mi` are rejected.
  
  If SparkApplications rely on `cores` or on the default memory overhead, raise the ClusterQueue quotas accordingly: each Pod now reserves its `cores` as CPU and at least 384Mi of additional memory. (#15833, @henry3260)
 - TAS: Fix a bug where TASRecomputeAssignmentWithinSchedulingCycle can be enabled even if TopologyAwareScheduling is disabled.
  
  If you disable TopologyAwareScheduling, also set TASRecomputeAssignmentWithinSchedulingCycle=false before upgrading. (#14237, @tenzen-y)
 - TAS: Workload slice sizes must be positive, and podSetSliceRequiredTopology and podSetSliceSize must be set together. 
  
  Correct invalid manifests before upgrading. Disabling TASValidateWorkloadSliceSize disables only webhook checks; CRD minimum-size validation still applies. (#12728, @mszadkow)
 - TrainJob: support Trainer v2.3.
  
  If you use Trainer v2.2, you have to update it to v2.3 since Trainer v2.2 and v2.3 don't have API compatibility. (#14504, @SatishChoudhary642)
 - Workloads: Fixed a bug that caused Workloads to be finalized as orphaned while their owner Job was being deleted. Kueue now waits until the owner Job no longer exists before finalizing the Workload.
  
  If you implement the ComposableJob interface in a custom job integration, change your Load method to return (*jobframework.LoadResult, error) instead of (bool, error). Use jobframework.NewLoadResult(shouldFinalize, found) where found is false when the job is absent and true otherwise. (#12849, @mbobrovskyi)
 
## Changes by Kind

### API Change

- ConfigurablePreemptions: Added the alpha PreemptionConfig API for selecting additional Workloads to preempt when classical or Fair Sharing candidates are insufficient. Requires the ConfigurablePreemptions feature gate and alpha CRDs. (#15913, @danylott)
- PartialAdmission: Workload `PodSet.minCount` can now be set to `0`, allowing PodSets with zero replicas. Previously, `minCount` had to be at least `1`. (#14720, @vladikkuzn)
- TAS: Allowed mutating `Topology.spec.levels` when `kubernetes.io/hostname` is the lowest level both before and after the change. Workloads left pending under the previous levels are automatically retried, and the usage of already-admitted workloads is preserved across the change. (#13910, @tomsen02)
- TAS: Allowed updating `spec.nodeLabels` of a ResourceFlavor with `topologyName` set. Admitted workloads keep their quota reservation and topology assignment, pending workloads are requeued against the new node set, and usage of workloads admitted on overlapping flavors is counted exactly once. (#13738, @tomsen02)
- TAS: ResourceFlavor spec.tolerations can now be updated when spec.topologyName is set. (#13622, @tomsen02)

### Feature

- CLI: Added ACTIVE and REASON columns to wide output for ClusterQueue and LocalQueue resources. (#15633, @prash2512)
- CLI: Added an `ACTIVE` column and an `--active` flag to `kueuectl list localqueue`, allowing users to see and filter LocalQueues by whether they have an active connection to their ClusterQueue (`--active=true` for active, `--active=false` for inactive). (#15866, @henry3260)
- CLI: The importer mapping file now supports a `resources` list in the `match` block, selecting only the Pods that request a non-zero amount of all the listed resources. (#15573, @Huang-Wei)
- ClusterQueue: Graduated `RejectUpdatesToCQWithInvalidOnFlavors` to Beta (enabled by default), which rejects ClusterQueue updates that reference invalid ResourceFlavor names in `admissionCheckStrategy.onFlavors`. (#14776, @tenzen-y)
- ConcurrentAdmission: Increased the maximum number of `ResourceFlavors` per `ResourceGroup` from 16 to 32 for `ClusterQueues` with `ConcurrentAdmissionPolicy` configured. (#15949, @ResidentMario)
- Controllers: Increased the maximum concurrent API updates per reconcile from 8 to 32 via the `HighMaxParallelismWithinReconcile` feature gate (Beta, enabled by default in v0.20). (#16336, @olekzabl)
- DRA: Added `DeviceTaintRule` support to the `KueueDRADeviceFeasibility` device check, so Kueue no longer admits Workloads onto tainted devices. (#16081, @sohankunkerkar)
- DRA: Added the `KueueDRADeviceFeasibility` feature gate, Alpha and disabled by default. Kueue checks device availability per node before admitting a Workload that uses ResourceClaimTemplates or DRA-backed extended resources, so quota is not reserved for a Workload kube-scheduler cannot place. (#15577, @sohankunkerkar)
- DRA: Added the `KueueDRAIntegrationPrioritizedList` feature gate (alpha, disabled by default). When enabled, a DRA `firstAvailable` request whose alternatives all ask for the same device count on DeviceClasses mapped to one logical resource is charged that count once. A request whose alternatives differ in count or in logical resource, or use a counter-backed or capacity-backed mapping, is refused. Kueue does not check that any alternative is satisfiable, and MultiKueue does not support `firstAvailable` requests. (#14130, @thc1006)
- DRA: Device feasibility checks now include taints from ResourceSlices and DeviceTaintRules. A Workload’s device requests must tolerate these taints. Requires both the KueueDRAIntegrationDeviceTaints and KueueDRADeviceFeasibility feature gates. (#16169, @sohankunkerkar)
- DRA: Device requests with `adminAccess: true` are now accepted without DRA quota charges. Other resource requests are counted normally. (#13642, @sohankunkerkar)
- DRA: With UnadmittedWorkloadsObservability enabled, Workloads with unresolved DRA resources now report DRAResourcesUnresolved on QuotaReserved=False and Requeued=False. The underlying_cause metric label changes accordingly. (#16123, @PannagaRao)
- DynamicQuotaOrchestration: Added distribution of discovered capacity among Cohorts and ClusterQueues in the configured subtree, in proportion to their nominal quotas. Kueue writes the resulting quotas to status.effectiveQuotas. Conflicting orchestrators report Distributed=False and do not distribute quotas. Requires the DynamicQuotaOrchestration feature gate. (#15283, @pajakd)
- ElasticJobsViaWorkloadSlices: Added Alpha support for using ProvisioningRequest admission checks with elastic WorkloadSlices, including incremental capacity requests and per-pod provisioning identity, via the `ElasticJobsViaWorkloadSlicesForProvisioningRequests` feature gate (disabled by default). (#14316, @neilb-dotcom)
- Fair Sharing: Added the alpha `FairSharingRefill` feature gate, disabled by default. When enabled together with Fair Sharing, a ClusterQueue that admits a Workload can bring its next Workload into the same scheduling cycle to compete under the recomputed Fair Sharing ordering, bounded by a per-cycle refill budget. (#13729, @apullo777)
- Helm: Add enableAlphaAPIs flag (default false) to conditionally render alpha CRDs (eg. CapacityProvider, DynamicQuotaOrchestrator). (#15117, @pajakd)
- Helm: Added support for setting `affinity` on the kueue-controller-manager Deployment via `controllerManager.affinity`. (#14955, @HsiuChuanHsu)
- Helm: the controller-manager Deployment now supports optional `controllerManager.strategy`, `controllerManager.hostNetwork`, and `controllerManager.dnsPolicy` values. (#13817, @dinhxuanvu)
- Increased the default client-side rate limits to 1000 QPS and 1000 Burst across client connections. (#15206, @alien1403)
- KueueViz: Added an opt-in Helm configuration that lets users serve the dashboard and backend from one host through a path-routed Ingress. (#15574, @HsiuChuanHsu)
- KueueViz: The backend now sends WebSocket ping messages every 30 seconds, including when dashboard data has not changed. (#13970, @amirialy)
- MultiKueue: Added a new metric `multikueue_cluster_status` that reports the active status of each worker cluster, per manager ClusterQueue referencing it, labeled by `cluster_queue`, `cluster`, `active`, and `replica_role`. (#13798, @Mostafahassen1)
- MultiKueue: Added support for forwarding in-place `serveConfigV2` (Ray Serve application config) updates on a `RayService` from the manager to the worker cluster, so editing the Serve config on the manager now takes effect on the worker promptly. Controlled by the `MultiKueueRemoteSpecSync` feature gate (Beta, enabled by default in v0.20). Changes to `rayClusterConfig`/`upgradeStrategy` (zero-downtime upgrade) are not yet propagated. (#14036, @kevin85421)
- MultiKueue: Added support for reusing clientConnection configuration (QPS and Burst) for worker clusters via the `MultiKueueReuseClientConnectionConfigForWorkers` Beta feature gate. (#15280, @alien1403)
- MultiKueue: Added worker-side in-tree autoscaling for elastic RayClusters and RayJobs. Requires MultiKueueRayInTreeAutoscaling. (#13435, @kevin85421)
- MultiKueue: Fixed a bug where evicted elastic workloads left stale remote objects on worker clusters, preventing re-admission from the manager-cluster specification. (#15871, @kevin85421)
- MultiKueue: Graduated `MultiKueueKubeConfigPathValidation` to Beta (enabled by default), which restricts `locationType=Path` kubeconfig references to paths under `/etc/multikueue/kubeconfigs/`. Disabling the gate restores the legacy behavior of allowing any file path. (#13706, @kannon92)
- MultiKueue: Graduated `MultiKueueOrchestratedPreemption` to Beta (enabled by default), which orchestrates preemption in MultiKueue worker clusters to prevent concurrent preemptions from disrupting other workloads. (#16235, @kevin85421)
- MultiKueue: Reject elastic RayJob and RayService in-tree autoscaling unless the MultiKueueRayInTreeAutoscaling feature gate is enabled. (#16260, @kevin85421)
- MultiKueue: The `MultiKueueCluster` `Active` condition message now surfaces the reconnect backoff progress (failed connection attempts and next retry time) while the cluster is disconnected, so connectivity and reconnect status are visible via `kubectl` without reading controller logs. (#13726, @kevin85421)
- Observability: Added `dynamic_quota_orchestrator` label to `kueue_cluster_queue_info` and `kueue_cohort_info` metrics, reporting the managing orchestrator when dynamic effective quota is active. (#15201, @j-skiba)
- Observability: Added `kueue_pending_scheduling_hashes` metric to count distinct scheduling equivalence hashes among pending Workloads per ClusterQueue, split by `status` (`active`/`inadmissible`). Reported only when the `SchedulingEquivalenceHashing` feature gate is enabled. (#12520, @RooobinYe)
- Observability: Added `kueue_preemption_target_recomputations_total` metric to track the result of overlapping preemption target recomputations within a scheduling cycle. (#14494, @SatishChoudhary642)
- Observability: Added `kueue_workload_recovery_wait_time_seconds` and `kueue_local_queue_workload_recovery_wait_time_seconds` metrics to measure the time taken for workloads to recover when `WaitForPodsReady` recovery is enabled. (#14766, @alien1403)
- Observability: Added a Warning event on the object whose kueue.x-k8s.io/priority-class label names a missing WorkloadPriorityClass. (#13775, @thc1006)
- Observability: Added kueue_execution_time_seconds and kueue_local_queue_execution_time_seconds histograms. At Workload completion, they record total execution time across all admissions, including readmissions after eviction. (#13420, @sohankunkerkar)
- Observability: Added the `multikueue_workloads_evicted_total` metric, counting remote workload evictions on a worker cluster by `cluster_queue`, `cluster`, `reason` and `replica_role`. (#15288, @Mostafahassen1)
- Observability: Enabled the UnadmittedWorkloadsObservability feature gate by default, reporting granular reasons (e.g., WaitingForQuota, ExceedsMaxQuota, WaitingForPodsReady, Misconfigured, or Suspended) in the QuotaReserved status condition and metrics for unadmitted workloads. (#13063, @j-skiba)
- Observability: Support Workload custom labels in LocalQueue admitted workload metrics when CustomMetricLabels feature gate is enabled. (#13635, @Vaishnav88sk)
- Observability: The kueue_pending_workloads metric now supports configured Workload labels through metrics.customLabels. Requires the CustomMetricLabels feature gate. (#13469, @Singularity23x0)
- Observability: `kueue_local_queue_pending_workloads` now emits one series per workload label combination when the `CustomMetricLabels` feature gate is enabled with a `SourceKindWorkload` custom label. (#14167, @carmal891)
- Ray integrations: Kueue supports KubeRay v1.7 History Server options in MultiKueue and accounts for collector sidecar resources in Ray workload quotas. (#14670, @YQ-Wang)
- Scheduling: The `WorkloadPriorityClassDefaulting` feature gate is graduated to Beta and enabled by default in v0.20, automatically assigning the `default` WorkloadPriorityClass to workloads that do not specify one. (#13719, @sanskar-singh-2403)
- Security: Promote TLSOptions to stable. (#13373, @kannon92)
- TAS: Added a new alpha feature gate `TASReplaceMultipleFailedNodes` (default off). When enabled, a Topology-Aware Scheduling workload with multiple failed nodes has those nodes replaced incrementally instead of being evicted, keeping the workload admitted. (#12344, @tg123)
- TAS: Added requeueing of Workloads rejected by `KueueDRADeviceFeasibility`, allowing them to be admitted once a ResourceSlice, DeviceClass, ResourceClaim or DeviceTaintRule change makes the devices available. Node changes now requeue only the ClusterQueues that use the affected TAS flavor. (#16098, @sohankunkerkar)
- TAS: Added support for PodSet slicing alongside PodSet grouping, allowing workloads such as LeaderWorkerSet to co-locate grouped leader PodSets with sliced worker PodSets. Controlled by the `TASGroupedPodSetSlicing` feature gate (Beta, enabled by default in v0.20). (#15111, @pajakd)
- TAS: Added support for spreading Workloads, such as LeaderWorkerSet groups, across racks or zones while keeping each group’s Pods together. Use kueue.x-k8s.io/podset-topology-spreading and enable TASTopologySpreading. (#14820, @reruno)
- TAS: Added the `TASNodeFeasibilityForAllLevels` feature gate, Beta and enabled by default. Topologies that do not declare `kubernetes.io/hostname` as their lowest level now check capacity and node feasibility per node instead of per aggregated domain, so node taints, node selectors and node affinity exclude individual nodes inside a domain. Workloads that fit a domain's total capacity but no single node are no longer admitted. Requires `TopologyAwareScheduling`. (#14191, @sohankunkerkar)
- TAS: Enable hostPort conflict detection to node feasibility checks, skipping nodes with occupied host ports when `SchedulerLibraryIntegration` is enabled. (#13555, @sohankunkerkar)
- TAS: Made the `SchedulerLibraryIntegration` feature gate depend on `TopologyAwareScheduling` (#16362, @alien1403)
- TAS: Reduced CPU time and memory allocations for snapshot creation by reusing cached topology trees when scheduling-relevant Node data is unchanged. Controlled by the `TASCacheTopologyTree` feature gate, which is Beta and enabled by default. (#13819, @akshay-pm)
- WaitForPodsReady: Added the `kueue.x-k8s.io/pod-group-max-not-ready-count` annotation for Pod groups (including StatefulSet and LeaderWorkerSet Pod templates), gated by the `WaitForPodsReadyMaxNotReady` alpha feature gate. It sets the maximum number of not-ready Pods tolerated before the `WaitForPodsReady` startup and recovery timeouts evict the Workload. (#16059, @j-skiba)
- WaitForPodsReady: Individual Workloads can now set startup and recovery timeouts through timeoutSeconds and recoveryTimeoutSeconds in the kueue.x-k8s.io/wait-for-pods-ready annotation. Values cannot exceed waitForPodsReady.maxTimeoutOnWorkload. Requires the WorkloadLevelWaitForPodsReady feature gate. (#15503, @MaysaMacedo)
- WaitForPodsReady: Report WorkloadWaitForScheduling when admitted workloads have unscheduled pods and WaitForPodsReadyUnscheduledTimeout is enabled. (#15434, @tenzen-y)
- WaitForPodsReady: Workloads whose required Pods remain unscheduled are evicted after waitForPodsReady.unscheduledTimeout, measured from admission, and requeued after backoff. Requires a positive timeout and the WaitForPodsReadyUnscheduledTimeout feature gate. (#15402, @tenzen-y)
- WorkloadAwareScheduler: Added the kueue.x-k8s.io/workload annotation to Pods created by Kueue-managed jobs when the SchedulerLibraryIntegration feature gate is enabled; previously only TopologyAwareScheduling added it. (#14551, @Singularity23x0)
- WorkloadAwareScheduler: Delegated TAS node readiness and `spec.unschedulable` checks to the `scheduler-library` instead of applying them when building the TAS node cache. Controlled by the `SchedulerLibraryIntegration` feature gate, which is Alpha and disabled by default. (#14203, @alien1403)
- WorkloadAwareScheduler: Scheduling simulations now include resources reserved by Workloads with TAS assignments before their Pods are scheduled. Real Pods and simulated Pods for the same Workload are not counted twice. Requires the SchedulerLibraryIntegration feature gate. (#15720, @alien1403)

### Documentation

- Website: Added a Light / Dark / System theme switcher to the documentation site. (#13492, @Shreesha001)

### Bug or Regression

- AFS: Fixed a bug that could modify cached Workload data while calculating LocalQueue fair-sharing usage, potentially producing inconsistent scheduling snapshots. (#13180, @aburan28)
- AFS: Fixed a bug where LocalQueues with fairSharing.weight: 0 could be preferred for admission when AdmissionFairSharing was enabled. (#13481, @sumanthd032)
- AFS: Fixed a bug where resource usage smaller than one milli-unit was truncated to zero before it could accumulate, so with a long `usageHalfLifeTime` the `consumedResources` for CPU and extended resources such as GPUs stayed at `0` permanently and were ignored by fair sharing. (#13621, @Shreesha001)
- AFS: Fixed a bug where transient LocalQueue lookup errors in the heap comparator could flip the scheduling order between fair-sharing and priority-based, causing inconsistent workload admission when Admission Fair Sharing was enabled. (#13570, @sanskar-singh-2403)
- AFS: Fixed a bug where workloads admitted via AdmissionChecks could keep their entry penalty permanently, inflating LocalQueue fair-sharing usage and deprioritizing later workloads. (#12786, @apullo777)
- AFS: Fixed a bug where workloads could be scheduled in priority order instead of fair-sharing order when Admission Fair Sharing was enabled. (#16241, @abhayjoshi201)
- AFS: Fixed entry-penalty accounting leaks that could inflate LocalQueue fair-sharing usage when a Workload was re-admitted or exited before settlement. (#14153, @apullo777)
- AFS: Fixed pending Workload snapshot ordering when a referenced LocalQueue is missing. (#13427, @YQ-Wang)
- AFS: Fixed preemption ordering for Workloads from same-named LocalQueues in different namespaces so that LocalQueue usage is considered. (#14547, @tomsen02)
- AFS: Fixed stale fair-sharing usage caused by entry penalties being applied to non-usage-based ClusterQueues or reapplied during second scheduling passes. (#13844, @apullo777)
- AFS: Fixed transient LocalQueue lookup errors causing a pending-Workload snapshot to mix
  fair-sharing comparisons with standard queue ordering, resulting in a non-transitive comparator and inconsistent
  admission order. When a lookup fails, the entire snapshot now falls back to standard queue ordering. (#13433, @YQ-Wang)
- AdmissionChecks: Fix a bug where the Workload has an Admitted=True condition regardless of AdmissionCheck Rejection state. (#14309, @TapanManu)
- AppWrapper: Added editor and viewer ClusterRoles for AppWrappers (#16096, @HsiuChuanHsu)
- CLI: Fix kueuectl ClusterQueue resource-group validation to detect overlaps consistently and preserve distinct resource groups. (#14929, @DevaanshPathak)
- CLI: Fix kueuectl version to honor --namespace when looking up the controller manager image. (#15963, @DevaanshPathak)
- CLI: Fixed a bug where `create clusterqueue` silently dropped a `--borrowing-limit` or `--lending-limit` entry for a resource not listed in `--nominal-quota`, and rejected omitting a limit for some nominal-quota resources. Limits are now optional per resource, and a limit for a resource without a nominal quota is reported as an error naming the flag and resource. (#15433, @henry3260)
- CLI: Fixed a bug where `kueuectl create clusterqueue` accepted a resource listed more than once in the same `--nominal-quota`, `--borrowing-limit` or `--lending-limit` flag. The command now rejects the input with an error naming the resource and the flag. (#15514, @henry3260)
- CLI: Fixed a bug where `kueuectl create clusterqueue` rejected a quota flag value with a trailing semicolon, such as `--nominal-quota "alpha:cpu=1;"`, with a misleading `invalid resource quota` error. The trailing semicolon is now accepted, as the flag's format validation already allowed it. (#15491, @henry3260)
- CLI: Fixed a bug where `kueuectl create clusterqueue` rejected valid decimal quantities such as `cpu=1.5` or `memory=1.5Gi` in `--nominal-quota`, `--borrowing-limit` and `--lending-limit` with `invalid resources specification`. (#15299, @henry3260)
- CLI: Fixed a bug where `kueuectl list pods --for pod/NAME` printed `No resources found` instead of listing the group members, when the Pod group name was stored in the `kueue.x-k8s.io/pod-group-name` annotation rather than the label. (#15739, @henry3260)
- CLI: Fixed a bug where `kueuectl list workload --clusterqueue` never matched pending Workloads, so combining it with `--status pending` always returned no results. (#15336, @henry3260)
- CLI: Fixed a bug where `kueuectl list workload` could print the JOB TYPE and JOB NAME columns in a random order for Workloads with multiple owner references, such as pod groups. (#15357, @henry3260)
- CLI: Fixed a bug where `kueuectl list` with `-o yaml` or `-o json` produced invalid output when the result spanned more than one page (`KUEUECTL_LIST_REQUEST_LIMIT`, 100 by default). All pages are now merged into a single document. (#15348, @henry3260)
- CLI: Fixed a bug where `list pods --for pod/NAME` printed `No resources found` for a Pod that is not part of a pod group. The command now lists that Pod itself. (#15435, @henry3260)
- CLI: Fixed a bug where kueuectl delete workload could delete a recreated owner with a different UID. (#14831, @DevaanshPathak)
- CLI: Fixed a bug where kueuectl list workload --for did not finish when -l included kueue.x-k8s.io/job-uid and no Workloads matched. It now reports no matching Workloads and exits. (#16040, @DevaanshPathak)
- CLI: Fixed kueuectl list clusterqueue ignoring KUEUECTL_LIST_REQUEST_LIMIT. The command now uses the configured request limit and fetches results in pages. (#14864, @ErikJiang)
- CLI: Fixed kueuectl list pods incorrectly treating any output format containing "wide" as -o wide, causing JSONPath and similar expressions to be silently ignored. (#15156, @DevaanshPathak)
- CLI: Fixed shell completion for the `--clusterqueue` and `--localqueue` flags, which returned no suggestions once a positional argument was typed, for example in `kueuectl create localqueue NAME -c <TAB>`. `kueuectl delete workload` completion now also includes inactive Workloads. (#15375, @henry3260)
- CLI: Fixed shell completion for  `kueuectl stop workload`  and  `kueuectl resume workload` , which continued suggesting additional Workload names after the single required name was entered, potentially producing commands rejected for too many arguments (#15449, @weizhoublue)
- CLI: Fixed the `--status` flag help text and error message of `kueuectl list workload` to include the supported `quotareserved` value. (#15330, @henry3260)
- CLI: kueuectl list pods --for ... now returns matching Pods in one PodList for -o json and -o yaml. Previously, each Pod was printed separately. (#15376, @weizhoublue)
- ClusterQueue, Cohort & LocalQueue: Fixed a bug where the status was written to the API server on every reconcile even when nothing changed. Kueue now skips the update when the status is unchanged. (#15237, @henry3260)
- ClusterQueue: Fixed a bug where a terminating ClusterQueue (one with a deletion timestamp still retained by the resource-in-use finalizer because workloads are reserving quota) stopped updating `status.pendingWorkloads`, `status.admittedWorkloads`, and `status.reservingWorkloads` and never set its `Active` condition to `Terminating`, leaving stale status. Kueue now keeps the status of a terminating ClusterQueue accurate. (#13680, @kaushik229)
- Cohorts: Fixed a possible controller hang after an invalid Cohort hierarchy cycle update. ClusterQueues in a cyclic Cohort now surface a clear `CohortCycleDetected` condition instead of hanging. (#13774, @Dasmat13)
- ConcurrentAdmission: Fix preemption ordering by waiting for more-preferred variants to be evaluated for admission before opening the preemption gate for a less-preferred variant. (#14272, @yuluo-yx)
- ConcurrentAdmission: Fixed a bug where the preemption gate could still be opened for a less favorable Workload Variant while a more favorable one was waiting to be evaluated, when that Variant already carried a `QuotaReserved` condition with reason `PendingEvaluation`. The more favorable Variant stayed blocked until the preemption timeout expired. This completes the fix released in 0.19, which only covered Variants carrying no `QuotaReserved` condition at all. (#15553, @ivnovakov)
- ConcurrentAdmission: Fixed a panic that left a parent Workload without variants when its name contained no "-". (#15781, @rjgoyln)
- DRA: Fixed DeviceClass validation errors reporting a duplicated request field path with an incorrect request index in counter-based and capacity-based quota paths. (#13826, @cryo-zd)
- DRA: Fixed a bug where a Workload that had been marked inadmissible kept reporting Requeued=False with reason Inadmissible after its DRA resources were resolved, because the condition was only cleared in memory and never written back. Kueue now persists Requeued=True with reason DRAResourcesResolved. (#15888, @PannagaRao)
- DRA: Fixed a bug where a negative extended-resource request quantity (reachable only when the `WorkloadValidateResourcesAreNonNegative` validation is disabled, or on a Workload created before that validation existed) could be merged as a negative DRA quota charge, silently offsetting a legitimate charge on the same logical resource. Negative extended-resource requests are now dropped the same way zero-valued ones already are. (#14367, @pujitha24)
- DRA: Fixed a bug where a workload requeued after backoff lost its DRA-preprocessed resources, causing the queue to fall back to raw pod-spec requests. (#13967, @vibhordubey333)
- DRA: Fixed a bug where deactivating a pending Workload caused Kueue's internal resource adjustments (RuntimeClass overhead, LimitRange defaults, limits-derived requests) to be written back into the user's Workload spec. (#15095, @tomsen02)
- DRA: Fixed a bug where extended resource quota could be charged against a DeviceClass the scheduler would not allocate from when multiple DeviceClasses share the same `extendedResourceName`. (#14044, @thc1006)
- DRA: Fixed a startup crash when `KueueDRAIntegrationPartitionableDevices` or `KueueDRAIntegrationConsumableCapacity` feature gates are enabled but the ResourceSlice API (`resource.k8s.io/v1`) is not available on the cluster. (#13629, @MaysaMacedo)
- DRA: Fixed config validation silently accepting capacity names with more than one slash, which produced a mapping that never matched any device. (#14951, @NasitSony)
- DRA: Fixed quota undercount when two extended resource names sharing a deviceClassMappings key were requested by different containers in the same PodSet. (#14200, @pujitha24)
- Deployment: The Workload of a Deployment-managed Pod now carries the Deployment UID in the `kueue.x-k8s.io/job-uid` label instead of the Pod UID, matching StatefulSet and LeaderWorkerSet. Gated by `DeploymentJobUIDLabel`, Beta and enabled by default. (#15641, @rjgoyln)
- DynamicQuotaOrchestration: Fixed a bug where a waiting DQO could stay blocked from taking over a ClusterQueue after the previous owner's Distributed condition became False. (#15505, @thuongvu)
- ElasticJobsViaWorkloadSlices & ProvisioningRequest: Fixed scale-from-zero admission for elastic jobs. Kueue now
  omits zero-count PodSets, which are invalid in a ProvisioningRequest. If there are no other PodSets requiring ProvisioningRequests the AdmissionCheck is marked Ready. (#13975, @neilb-dotcom)
- ElasticJobsViaWorkloadSlices: Fixed a bug that could assign an incompatible ResourceFlavor when an elastic Workload was re-admitted with zero pods. Kueue now selects a flavor that supports the Workload’s per-pod resource requirements. (#15444, @prash2512)
- ElasticJobsViaWorkloadSlices: Fixed a bug where a replacement Workload slice was rejected when using a different ResourceFlavor for a PodSet that had zero Pods in the previous slice, leaving the Workload permanently Pending. Controlled by the `ElasticJobsViaWorkloadSlicesFlavorChangeFromZero` feature gate. (#16400, @neilb-dotcom)
- ElasticJobsViaWorkloadSlices: Fixed elastic jobs (e.g. autoscaling RayClusters via `ElasticJobsViaWorkloadSlices`) leaving scaled-up pods stuck `SchedulingGated` after the origin workload slice was deleted. (#14139, @dinhxuanvu)
- ElasticJobsViaWorkloadSlices: Fixed the bug that changes to the `kueue.x-k8s.io/priority-class` label were not
  reflected on the live Workload slices. (#13780, @thc1006)
- ElasticJobsViaWorkloadSlices: Wait for an evicted Job's active Pods to stop before releasing the reservation when a scale-up slice is pending. (#15661, @garg02)
- FailureRecovery: Fixed a bug where, with the FailureRecoveryPolicy feature gate enabled, Kueue added a duplicate KueueFailureRecovery Pod condition and emitted a duplicate KueueForcefullyDeleted warning event
  every time it reconciled a Pod stuck in termination. Kueue now sets the condition once and emits the event only when the condition changes. (#16033, @ErikJiang)
- FairSharing: Fix a bug where Kueue could miss valid preemption targets after selecting workloads from the preemptor's own ClusterQueue and lowering its DRS. The fix is guarded by the Alpha `FairSharingReevaluatePreemptionCandidates` feature gate, which is disabled by default. Enabling the gate may increase exposure to the known fair-sharing preemption-loop issue tracked in #14543. (#14128, @lightZebra)
- FairSharing: Skip the FairSharing preemption tournament when the preemptor's dominant resource share is +Inf, since no candidate can be preempted, avoiding wasted per-candidate evaluation and its V(4) log volume. (#14490, @venuchitta)
- Fix a bug where invalid PodSet info errors to report the expected and actual PodSet counts in the correct order. (#13671, @cryo-zd)
- Fixed a bug where a prebuilt or externally created Workload could be treated as equivalent to its Job even when the Job's pod template declared pod-level `resources` or `resourceClaims` that the Workload's PodSet omitted, letting the Workload reserve less quota than its Pods actually request. (#14436, @pujitha24)
- Fixed a bug where a transient ProvisioningRequest or PodTemplate creation error could remain in Workload status and later be reported as the cause of an unrelated deactivation. (#13785, @apullo777)
- Fixed a bug where deleting a child object whose owner was already deleted (e.g. mixed foreground/background propagation during namespace teardown) could leave the child stuck in Terminating, because Kueue webhooks denied the garbage collector's finalizer-removal request with "workload owner not found". The tolerance applies only to objects already being deleted, and is gated by the new `SkipAncestorCheckForDeletedWorkloads` feature gate (Beta, enabled by default). (#13857, @tomsen02)
- Fixed a bug where elastic-job worker pods could remain SchedulingGated for up to ~90s after a scale rollover when the ungater requeued a slice that had already finished. (#14261, @dinhxuanvu)
- Fixed a bug where, with TASFailedNodeReplacementFailFast disabled, replacement pods for a workload whose node became unhealthy were ungated onto that same unhealthy node and immediately terminated, exhausting the pod recreation budget instead of waiting for a replacement domain. (#14099, @varunsyal)
- Fixed a controller panic triggered by Namespace updates after a ClusterQueue failed to initialize because its Cohort had a cycle. (#13571, @YQ-Wang)
- Fixed a quantity larger than `int64` on a resource other than `cpu` being converted to a number of another magnitude, or of another sign, when Kueue computes a Workload's requests. A large enough resource transformation product could arrive negative and then be floored to zero, so the Workload was admitted against no quota at all. (#14042, @thc1006)
- Fixed elastic job pods being ungated against a workload slice that was already being evicted, which allowed more pods to start than the slice still holding the reservation granted. (#13914, @thc1006)
- Fixed missing UpdatedWorkload event when the AdmissionGatedBy annotation is propagated from a StatefulSet to its Workload. (#13931, @Shreesha001)
- Fixed overly broad ClusterRole permissions by scoping webhook configuration and CRD access to only Kueue's own resources using `resourceNames` (#13098, @prash2512)
- Fixed resource totals wrapping to a negative number when two contributions to the same resource sum past the int64 range. Both Requests implementations now saturate in Add and Sub, as they already did in Mul, so an unrepresentable total is no longer read as an empty request. (#14100, @thc1006)
- HA: Fix a data race between concurrent reconciles in non-leading replicas, where the leader-aware decorator used one shared object as the destination for every lookup. (#13978, @thc1006)
- HA: Fix the leader election lease client sharing the client-side rate limiter with the controllers, which could delay lease renewals under a low `clientConnection.qps` and restart the manager with "leader election lost". (#15538, @KR-Ravindra)
- Helm: Add `kueueViz.{backend,frontend}.ingress.tlsEnabled` to explicitly enable or disable TLS independently of `tlsSecretName`, allowing TLS without a chart-managed Secret. When unset, the existing `tlsSecretName`-based behavior is preserved. (#13784, @meln5674)
- Helm: Fix a bug where user-defined metricsService labels are not propagated to the rendered manifests. (#14999, @HsiuChuanHsu)
- Helm: Fixed ServiceMonitor metrics scraping to verify the cert-manager-issued certificate when enableCertManager is true and no custom tlsConfig is set. (#16252, @HsiuChuanHsu)
- Helm: Fixed a bug where an empty `kueueViz.backend.ingress.host` generated an invalid WebSocket URL. The chart now uses the same `backend.kueueviz.local` default as the KueueViz Ingress. (#15242, @HsiuChuanHsu)
- Importer: Fixed a bug where `importer import --concurrent-workers=0` could report success without checking or importing any pod. The importer now rejects the flag with an error asking for at least 1 worker. (#15490, @henry3260)
- Importer: Fixed a bug where the Pod importer picked a single ResourceFlavor for the whole Pod, so Pods whose resources map to different flavors could be imported with a wrong flavor assignment. Flavors are now resolved per requested resource. (#12924, @mszadkow)
- Importer: Fixed a bug where the importer reported success and exited 0 when listing Pods failed, for example due to insufficient RBAC or a wrong namespace. The importer now returns an error in that case. (#15484, @henry3260)
- JAXJob & TrainJob: Fixed a bug where jobs deactivated by Kueue were not deleted after the `objectRetentionPolicies.workloads.afterDeactivatedByKueue` period because Kueue lacked the `delete` permission on these resources. (#15565, @henry3260)
- Job: Fixed a bug where a Job with `parallelism` greater than `completions` could release the quota of its still-running Pods once some Pods succeeded, allowing the ClusterQueue to admit Workloads beyond its quota. (#16111, @henry3260)
- Job: Fixed a bug where failed indexes of Indexed Jobs using "backoffLimitPerIndex" continued to hold quota after being recorded in "status.failedIndexes". (#13486, @garg02)
- Job: Reject partial-admission minimum parallelism values outside the int32 range. (#15499, @cryo-zd)
- JobFramework: Fix a nil pointer dereference and unauthorized deletion/modification of foreign Workloads in the job framework: FindMatchingWorkloads now only considers Workloads controlled by the reconciled job. Workloads with non-controller ownerReferences to a served job previously caused a permanent reconcile error-loop for that job, and Workloads controlled by other objects could be deleted or have their spec overwritten by kueue. (#13573, @Mayveskii)
- JobFramework: Fixed ancestor resolution to verify that each controller ownerReference's UID matches the referenced object. Previously an object whose ownerReference named a Kueue-managed ancestor with a stale or mismatched UID was treated as managed by that ancestor and was skipped by Kueue (not suspended/gated and no Workload created). (#13802, @vladikkuzn)
- JobFramework: Kueue no longer suspends managed child jobs based on the ancestor Workload’s state when SkipChildJobSuspension is enabled. (#16370, @kevin85421)
- KueueViz: Fix Workloads page crash when no workloads exist by adding the missing Alert import. (#16394, @Dasmat13)
- KueueViz: Fixed a bug that displayed thousands of duplicate error notifications when a Workload was preempted. Users receive a single notification for each preemption. (#13175, @Vaishnav88sk)
- KueueViz: Fixed a bug where the dashboard failed to load when no backend WebSocket URL was configured. (#15293, @HsiuChuanHsu)
- KueueViz: Fixed an incorrect WebSocket 1005 error message shown after selecting a namespace on the dashboard. (#14788, @mykysha)
- KueueViz: Fixed crashes that occurred when the UI displayed error details containing values that could not be serialized. (#13984, @Dasmat13)
- Kueuectl: Fixed a bug where `kueuectl list workload --for TYPE/NAME` listed all workloads in the namespace when the referenced resource did not exist. It now prints only "No resources found". (#15248, @henry3260)
- LeaderWorkerSet & StatefulSet: Fixed a bug where evicted Workloads with no remaining Pods kept their quota reserved. Kueue now releases that quota. (#14578, @gola)
- LeaderWorkerSet & StatefulSet: Fixed a bug where, during a rolling update, Pods at the current revision were ungated before the Workload was admitted, so they could run without quota, and StatefulSet Pods recreated during the rollout could stay gated indefinitely. Kueue now ungates these Pods only when the Workload is admitted. (#16329, @henry3260)
- LeaderWorkerSet & StatefulSet: Fixed reconciliation errors in one independent branch cancelling the other branches. 
  LeaderWorkerSet Workload creation, update, and deletion branches now continue independently, as do StatefulSet 
  Pod finalization and Workload reconciliation. (#13921, @thc1006)
- LeaderWorkerSet: Fixed a bug where a rolling update with a percentage `maxSurge` (such as `50%`) had its surge groups' Workloads deleted while those groups were still running. The value was read as zero, so Kueue treated the update as having no surge. (#14405, @thc1006)
- LeaderWorkerSet: Fixed a bug where pods recreated from a LeaderWorkerSet whose pod templates were never stamped with the `kueue.x-k8s.io/queue-name` label stayed permanently scheduling-gated, eventually deactivating the Workload. (#14138, @anguszzzz)
- LeaderWorkerSet: Fixed a race when an existing Workload’s queue name and the LWS’s
  kueue.x-k8s.io/admission-gated-by annotation changed during the same reconciliation. Kueue now persists both
  changes atomically, preventing the Workload from entering the queue without its admission gate if the second
  update is delayed or fails. (#14143, @tenzen-y)
- MPIJob: Fixed TAS defaulting for runLauncherAsWorker jobs with missing or additional replica-spec entries, preventing a webhook panic and preserving rank-based topology placement. (#14421, @thc1006)
- MPIJob: Hardened `orderedReplicaTypes` against a nil `ReplicaSpec` value in `mpiReplicaSpecs`, avoiding a nil pointer dereference if such an object is ever constructed. Kubernetes API server schema pruning already prevents this from being reached through normal cluster usage. (#13714, @pujitha24)
- ManagedJobsNamespaceSelector: Fixed a bug that added the queue-name label and suspended Jobs in excluded namespaces. Jobs in excluded namespaces are left unchanged. (#13375, @PannagaRao)
- MultiKueue & LeaderWorkerSet: Fixed a bug that prevented workloads from using PrebuiltWorkloads whose names exceeded the 63-character label limit when "WorkloadIdentifierAnnotations" was disabled. Kueue falls back to annotations for these Workloads. (#13636, @Dasmat13)
- MultiKueue: Fixed a bug where a remote workload finishing with reason
  OwnerNotFound was mirrored back verbatim, permanently finishing the manager
  Workload and leaving the manager Pod's scheduling gates stuck. Such finishes
  are now treated as a sync failure and reset for re-dispatch, matching
  existing OutOfSync handling. (#14997, @NasitSony)
- MultiKueue: Fixed a bug where a stale `status.nominatedClusterNames` could cause Server-Side Apply field manager conflicts with external dispatchers. Kueue now clears the field through a MutatingAdmissionPolicy when a Workload is admitted or evicted. (#13749, @vic-comm)
- MultiKueue: Fixed a bug where completed Jobs were dispatched again when TTL cleanup deleted the worker Job before the manager recorded completion. New worker Jobs omit spec.ttlSecondsAfterFinished when MultiKueueBatchJobClearingTTLSecondsAfterFinishedOnWorkerCluster is enabled. (#14734, @kevin85421)
- MultiKueue: Fixed a bug where observedGeneration on a MultiKueueCluster’s Active condition was not updated after configuration changes that left the condition’s status unchanged. It now records the latest evaluated generation. (#15962, @weizhoublue)
- MultiKueue: Fixed a bug where scaling an elastic job managed through workload slices could delete the running remote objects of the replaced slice mid-handover, disrupting the job's pods. The replaced slice is now finished with reason `WorkloadSliceReplaced`, matching the scheduler, so its remote objects are kept during the handover. (#13489, @kevin85421)
- MultiKueue: Fixed a bug where the WorkloadPriorityClass controller incorrectly updated the priority of MultiKueue remote workloads when a WorkloadPriorityClass value changed. Remote workloads are now skipped during priority synchronization. (#14963, @weizhoublue)
- MultiKueue: Fixed a bug where the quota automation condition could retain a stale ObservedGeneration after a ClusterQueue spec update. Kueue now refreshes it after successful evaluation. (#16140, @weizhoublue)
- MultiKueue: Fixed an issue where remote-cluster watcher goroutines could continue running after a worker cluster was removed, disconnected, or reconfigured. (#13705, @andrewseif)
- MultiKueue: Fixed stale observedGeneration on the AdmissionCheckActive condition after updating to a MultiKueueConfig that preserves the cluster health result. (#14838, @cryo-zd)
- MultiKueue: Fixed watch establishment to prevent timeouts from blocking indefinitely on delayed watch responses. (#14020, @Dasmat13)
- MultiKueue: RayJob worker-side autoscaling now reacts directly to child RayCluster updates instead of waiting for RayJob status propagation. (#16315, @kevin85421)
- MultiKueue: The example `create-multikueue-kubeconfig.sh` now grants `update` and `patch` on `ray.io/rayclusters` to the MultiKueue worker ServiceAccount. Without this, elastic RayCluster worker-group replica changes made on the management cluster (via the `ElasticJobsViaWorkloadSlices` feature gate) were rejected on the worker cluster with a 403 Forbidden and never propagated. (#13649, @kevin85421)
- MultiKueue: The example worker-cluster RBAC generated by `create-multikueue-kubeconfig.sh` now grants `update` on `workloads`, which is required to propagate scale-down of elastic workloads (`ElasticJobsViaWorkloadSlices`) to the worker cluster. Without it, scaling an elastic workload down failed with a Forbidden error and the Workload reconcile looped. (#13692, @kevin85421)
- MultiKueue: Truncate quota automation condition messages so unsupported manager/worker resource configurations can be reported successfully. (#14985, @cryo-zd)
- MultiKueue: an elastic RayCluster (ElasticJobsViaWorkloadSlices) managed by MultiKueue is now rejected at admission if `enableInTreeAutoscaling` is set. Previously such a RayCluster was accepted but deleted right after admission due to inconsistent autoscaler-sidecar accounting between the manager and the worker. (#13244, @kevin85421)
- MultiKueue: share one rate limiter across per-worker MultiKueue REST clients. (#15310, @weizhoublue)
- Observability: Aligned controller logger names so that event-handler and reconcile logs of the same controller share one name. Core controllers use `<kind>-reconciler` (for example `clusterqueue-reconciler`), and the `multikueue`, `provisioning` and `tas` controllers use `<subcomponent>-<kind>-reconciler` (for example `multikueue-workload-reconciler`, `tas-node-reconciler`). Log filters that match on the previous logger names need to be updated. (#15259, @henry3260)
- Observability: FairSharing preemption logs at verbosity 4 now group candidate evaluations into one entry per ClusterQueue. Dominant resource share values are written as strings, including +Inf. (#14348, @venuchitta)
- Observability: Fixed Admitted events reporting 0s when quota was reserved before admission. Events now show the actual time between quota reservation and admission. (#15829, @Kunal241207)
- Observability: Fixed `kueue_pod_scheduling_gate_removal_seconds` observing negative durations when the controller clock trails the apiserver clock. The negative observations made the histogram's `_sum` decrease, which broke `rate()` over that series. (#14474, @Antrikshgwal)
- Observability: Fixed a bug where Kueue metrics could silently report incorrect quota and usage values for very large resource quantities due to integer overflow, potentially misleading dashboards and alerts. Metrics now preserve large values correctly and report unlimited quotas as "+Inf". (#13585, @benkermani)
- Observability: Fixed a bug where a LocalQueue could continue reporting stale admitted/reserving workload counts and resource usage after its referenced ClusterQueue was deleted. (#13708, @andrewseif)
- Observability: Fixed a bug where the `kueue_cluster_queue_resource_pending` metric could be permanently inflated when a LocalQueue resync pushed a workload that was already tracked as inadmissible in the ClusterQueue. (#13660, @RooobinYe)
- Observability: Fixed a bug where the `kueue_pod_scheduling_gate_removal_seconds` metric was missing the `replica_role` label (`leader`, `follower`, or `standalone`) carried by the other Kueue metrics. (#14488, @gangadhar-res)
- Observability: Fixed a bug where the `kueue_ready_wait_time_seconds`, `kueue_admitted_until_ready_wait_time`, `kueue_local_queue_ready_wait_time_seconds` and `kueue_local_queue_admitted_until_ready_wait_time_seconds` metrics were emitted after failure recovery, skewing the metric towards longer wait times. (#14626, @kshalot)
- Observability: Fixed a panic that could crash the manager when `CustomMetricLabels` is enabled with a ClusterQueue-sourced label and a Pod's Kueue scheduling gate is removed. (#14419, @thc1006)
- Observability: Fixed kueue_cohort_subtree_admitted_active_workloads after Cohort hierarchy changes so it reflects admitted Workloads in the current subtree. (#16398, @apullo777)
- Observability: Scheduling hash re-computations are now logged at V5 via the contextual logger. (#15055, @apullo777)
- Pending Workloads rejected by a LimitRange are requeued when the LimitRange's max, min, or maxLimitRequestRatio change, or the LimitRange is deleted. (#14967, @tomsen02)
- Pod: Fixed a bug where Pod groups could receive different ResourceFlavor assignments depending on client-provided role-hash values. PodSets are now ordered by scheduling shape rather than role-hash, making flavor assignment deterministic. Controlled by the `PodGroupSchedulingShapeOrdering` feature gate (Beta, enabled by default). (#14809, @amirialy)
- Pod: Fixed a bug where a pod group could be evicted after `waitForPodsReady.recoveryTimeout` once one of its pods completed, because a succeeded pod was counted as not ready. Succeeded pods now count as ready for `PodsReady`. The previous behavior can be restored by disabling the `PodIntegrationCountSucceededPodsAsReady` feature gate (Beta, enabled by default). (#15734, @henry3260)
- Pod: Fixed a bug where a serving pod group's evicted pod could be left stuck in `Terminating` forever, since its `kueue.x-k8s.io/managed` finalizer was only removed for a Workload deletion, not for other evictions (e.g. a `recoveryTimeout` eviction). This could cause a legitimate replacement pod to be deleted as excess instead, or permanently block a same-name (StatefulSet-owned) replacement from ever being created. Kueue now removes the finalizer as soon as an evicted pod has actually terminated. (#14632, @mszadkow)
- Pod: No Workload is (re)created for a pod group whose pods are all terminating once no Workload remains, and the pods' remaining Kueue finalizers are removed so stuck teardowns complete; previously such a pod could regain a permanently unschedulable Workload built from its admission-mutated spec. (#15154, @anguszzzz)
- PodGroup integration: Fixed a bug where a Pod could bypass ClusterQueue quota by setting `kueue.x-k8s.io/pod-group-name` to another Workload's name. Kueue now only adopts Workloads created by the pod-group framework (stamped with `kueue.x-k8s.io/is-group-workload`), and no longer finalizes a foreign Workload that merely shares the pod group name, which previously marked it Finished and released its quota while its pods were still running. (#13960, @vladikkuzn)
- ProvisioningRequest: Fix an infinite ProvisioningRequest create/delete loop for workloads whose generated request name needed truncation. (#14916, @vladikkuzn)
- ProvisioningRequest: Fixed a bug where a pre-existing `PodTemplate` at the deterministic provisioning name could be referenced verbatim, letting a user who can write `PodTemplate` objects decouple the capacity requested from Cluster Autoscaler from the quota-checked Workload PodSets. Kueue now replaces divergent specs with Kueue derived contents. Gated by `EnforceProvisioningPodTemplateContents` (enabled by default). (#13015, @vladikkuzn)
- ProvisioningRequest: Fixed a bug where the `Active` condition's `observedGeneration` on a ProvisioningRequest AdmissionCheck was not updated when a configuration change kept the check healthy, leaving `observedGeneration` permanently behind `metadata.generation`. (#14931, @weizhoublue)
- RBAC: Fixed a bug where a subject bound to `kueue-batch-admin-role` had no access to `AdmissionCheck`, `MultiKueueCluster`, `MultiKueueConfig`, `ProvisioningRequestConfig` and `WorkloadPriorityClass` (#16028, @HsiuChuanHsu)
- Ray integrations: Reject Kueue-managed jobs whose head Pod has no containers during admission. (#16067, @kevin85421)
- RayCluster: Improved the error message for autoscaling RayClusters that are not configured as elastic jobs. It now tells users to enable ElasticJobsViaWorkloadSlices and set kueue.x-k8s.io/elastic-job to "true". (#13996, @kevin85421)
- RayJob, RayCluster, RayService, and SparkApplication: Fixed a bug where removing the `kueue.x-k8s.io/queue-name` label from an unsuspended job was accepted, so the job stopped being managed by Kueue while its pods kept running and its resources were no longer counted against quota. Removing the label is now rejected, both from an unsuspended job and from a suspended job in a namespace with a default LocalQueue. Controlled by the `ValidateRayAndSparkJobUpdates` feature gate, which is Beta and enabled by default. (#13293, @ivnovakov)
- RayJob: Fixed a bug where Workloads created for KubeRay RayJobs that ended in `ValidationFailed` could remain admitted and continue holding quota indefinitely. (#13415, @amirialy)
- RayJob: Fixed a bug where a RayJob using the default submitter Job (`submissionMode: K8sJobMode` without `submitterPodTemplate`) and a head Pod template with no containers caused the Kueue webhook and reconciler to panic. Kueue now returns an error instead. (#16055, @henry3260)
- RayService: Fixed a bug where elastic (autoscaling) RayService pods could stay stuck in `SchedulingGated` on `kueue.x-k8s.io/elastic-job` after the origin workload slice was deleted, leaving the RayCluster below its desired replica count. (#14703, @kevin85421)
- ResourceTransformations × DRA: Fixed negative generated totals so they no longer reduce retained Pod requests or DRA logical-resource charges. Negative outputs can still offset other generated outputs, and contributions to the same resource are now summed deterministically. Also fixed `multiplyBy` to scale generated outputs only; with `Retain`, the original input quantity remains unchanged. (#13986, @thc1006)
- ResourceTransformations: Fixed a bug where excluding a transformation input could let a workload bypass ClusterQueue quota accounting. Kueue now accounts for the transformed output. (#16041, @weizhoublue)
- ResourceTransformations: Fixed incorrect transformed quota accounting when an excluded resource was used as a multiplier. Kueue now applies the multiplier while excluding the resource from direct quota accounting. (#15954, @weizhoublue)
- Scheduler: The scheduler now persists NoMatchingFlavor for workloads that request both covered and uncovered resources. (#15304, @PannagaRao)
- Scheduling: Fix a bug in BestEffortFIFO where a workload with failed preemption could remain sticky at the queue head. (#14863, @vic-comm)
- Scheduling: Fix preemption thrashing/loops caused by desynchronized eviction completion times by prioritizing preemptor workloads at the head of the scheduling queue. This is guarded by the PrioritizePreemptorWorkloads Alpha feature gate, disabled by default. (#13797, @Nilsachy)
- Scheduling: Fix workloads becoming stranded after scheduling snapshot failures, and stale pending accounting when a LocalQueue moves to another ClusterQueue. (#13885, @apullo777)
- Scheduling: Fixed a bug that could leave workloads pending when preemption target selection omitted `pods` quota or used the spec count for a partially admitted workload-slice replacement. Kueue now sizes preemption targets using the assigned counts and resources. (#16167, @apullo777)
- Scheduling: Fixed a bug where PreemptionOverBorrowing selected a ResourceFlavor with no preemption candidates instead of another flavor that could admit the Workload. (#13616, @YQ-Wang)
- Scheduling: Fixed a bug where Workloads differing only in PodSet names formed separate equivalence classes, so BestEffortFIFO queues re-evaluated each one individually and admission slowed on busy clusters. Controlled by the new SchedulingEquivalenceHashingIgnorePodSetName gate, enabled by default. (#14784, @venuchitta)
- Scheduling: Fixed a bug where Workloads repeatedly retried one ResourceFlavor without trying the others. This fix is controlled by the FlavorFungibilityPreserveScanProgress feature gate. (#13956, @varunsyal)
- Scheduling: Fixed a bug where a Workload deactivated with a derived `DeactivatedDueTo<Cause>` reason (such as `DeactivatedDueToRequeuingLimitExceeded`) could remain stuck after reactivation because its `WorkloadRequeued` condition was not transitioned. Such Workloads are now reactivated correctly. (#14874, @adibmbrk)
- Scheduling: Fixed a bug where a Workload whose usage reached `math.MaxInt64` in a resource was counted as unlimited, so removing it together with another Workload left the ClusterQueue, LocalQueue and Cohort usage below the real value until the controller restarted. Quota, `borrowingLimit` and `lendingLimit` values past that range are now accounted exactly rather than as unlimited, so an oversized lending limit keeps the difference local and an oversized borrowing limit still bounds borrowing; metrics still report `+Inf` at or past `math.MaxInt64`. (#15026, @thc1006)
- Scheduling: Fixed a bug where editing the `nodeTaints` of a non-TAS ResourceFlavor did not retry workloads that had been made inadmissible by the taint, leaving them pending until an unrelated event triggered a retry. (#13670, @tomsen02)
- Scheduling: Fixed a bug where editing the `tolerations` or `nodeLabels` of a non-TAS ResourceFlavor did not retry workloads that had been left inadmissible by the previous spec, leaving them pending until an unrelated event triggered a retry. (#13734, @tomsen02)
- Scheduling: Fixed a bug where negative container resource requests or limits
  could create artificial ClusterQueue quota credit, allowing Workloads to bypass
  configured quota limits. Kueue now floors negative values to zero during quota
  accounting and rejects them during Workload validation by default. The
  validation is controlled by the Beta
  `WorkloadValidateResourcesAreNonNegative` feature gate. (#12838, @vladikkuzn)
- Scheduling: Fixed a bug where preemption for workloads with non-adjacent members of a kueue.x-k8s.io/podset-group-name group could use incorrect resource requests or flavors, causing a scheduler panic or leaving a Workload pending. Kueue now matches PodSets by name. (#16273, @apullo777)
- Scheduling: Fixed a bug where requeueing a Workload recomputed its scheduling equivalence hash even when neither the Workload nor its effective resource requests had changed, adding avoidable CPU and allocation overhead on the scheduler's requeue path. (#14958, @apullo777)
- Scheduling: Fixed a bug which would charge the quota based on the LimitRange (if specified) for workloads
  with only limits specified. That could create a mismatch between the charged quota and the resources actually
  used by the running Pods. (#15023, @tomsen02)
- Scheduling: Kueue now recomputes an assignment calculated during nomination if its preemption targets overlap
  with targets selected for workloads processed earlier in the same scheduling cycle. This fixes a starvation scenario
  in which a large “hero” workload, on a busy cluster, could repeatedly conflict with earlier workloads on preemption
  targets and remain unscheduled; see #13320 for details.
  
  The behavior is controlled by the Beta `RecomputeAssignmentUponPreemptionTargetsOverlap` feature gate. (#13863, @pajakd)
- SparkApplication: Fixed a bug where a SparkApplication that only set the SparkApplication-level `spec.nodeSelector` permanently lost it after the first eviction, letting the driver and executor pods be scheduled onto any node once re-admitted. The selector is now recorded in the Workload PodSets, so it also participates in ResourceFlavor matching. (#15649, @henry3260)
- SparkApplication: Fixed a bug where a SparkApplication with `restartPolicy` `OnFailure` or `Always` could run outside ClusterQueue quota after the Spark operator retried a failed submission. Kueue now keeps the Workload admitted while the application is in `SUBMISSION_FAILED`. (#16364, @henry3260)
- SparkApplication: Fixed a bug where errors adding volumes or volume mounts to driver and executor Pods were silently ignored. Configuration errors are reported during reconciliation instead. (#13548, @onkar717)
- SparkApplication: Fixed a bug where workloads using dynamic allocation could remain unready after executor scale-down. Workloads are now considered ready when the configured minimum number of executors is running. (#14505, @zhengchenyu)
- StatefulSet: Fixed a bug that allowed invalid TAS annotations in StatefulSet updates when TopologyAwareScheduling is enabled. Kueue now validates TAS metadata during updates. (#16039, @thuongvu)
- StatefulSet: Fixed a bug where changing the `kueue.x-k8s.io/queue-name` label after the Pods were ungated but before any was Ready made the StatefulSet reconciler fail on every retry, and could keep a Pod scheduling-gated during a rolling update. Kueue now only updates the queue name on Pods that are still gated. (#16270, @henry3260)
- StatefulSet: Fixed a bug where scaling a StatefulSet to zero and then back up to a different number of replicas left the Workload with the original pod count, causing it to be admitted and charged quota for the wrong number of pods. (#15279, @sohankunkerkar)
- TAS × ElasticJobsViaWorkloadSlices: Fix double-counting of a replaced elastic Workload slice's topology usage, which could incorrectly classify growth that fits as requiring preemption. (#15579, @garg02)
- TAS × ElasticJobsViaWorkloadSlices: Fix elastic replacement Pods remaining topology-gated because the ungater used stale slice admission or inconsistent expectation keys. (#15578, @garg02)
- TAS: Fix a bug where StatefulSet integration didn't validate pod template metadata for topology annotations. (#15857, @weizhoublue)
- TAS: Fix node replacement on clusters where a Node's `kubernetes.io/hostname` label differs from its object name. A Ready node is no longer reported in `status.unhealthyNodes`, and a failed node's workloads are now evicted. (#15575, @rishabhsai)
- TAS: Fixed a bug that could cause workload admission to fail with topology level not specified when the unconstrained topology annotation was set to "false". Kueue now rejects this value when the TASRejectFalseUnconstrainedTopology feature gate is enabled. (#15262, @cryo-zd)
- TAS: Fixed a bug that could prevent admission of otherwise feasible LeaderWorkerSet workloads when the selected leader domain reduced the capacity available to workers. For example, a 1-CPU leader and four 2-CPU workers can now be placed across 2-, 4-, and 3-CPU hosts in one rack by assigning the leader to the 3-CPU host, leaving capacity for all four workers. (#13383, @YQ-Wang)
- TAS: Fixed a bug where a Node or TAS ResourceFlavor change requeued inadmissible Workloads in every ClusterQueue instead of only the ClusterQueues that use that flavor. (#16152, @sohankunkerkar)
- TAS: Fixed a bug where a PodSet group whose leader and workers use different Pod templates could be admitted to a domain the leader cannot run in, leaving it Pending while the Workload held quota. Gated by `TASLeaderPodSetFeasibility`. (#15447, @sohankunkerkar)
- TAS: Fixed a bug where a completed PodSet in a multi-PodSet workload kept its topology domain occupied, preventing admission of pending workloads that had sufficient quota. This behavior is gated by the ReclaimablePods feature gate. (#15219, @kshalot)
- TAS: Fixed a bug where a grouped PodSet (e.g. an LWS leader) with no requests for the TAS-managed resource was rejected with "no TAS flavor assigned". (#12562, @mszadkow)
- TAS: Fixed a bug where a node whose hostname matched the value of the topology's top level was silently excluded from placement. The node stayed Ready with free capacity but never received pods, because its domain was recorded as its own parent and never registered as a topology root. (#14010, @akshay-pm)
- TAS: Fixed a bug where cross-flavor TAS usage was matched against topology domains a ResourceFlavor does not hold, adding redundant per-node work and V(3) log lines to every scheduling cycle. (#14174, @venuchitta)
- TAS: Fixed a bug where in-place pod resize or node migration of a non-TAS pod on a TAS-relevant node never updated the scheduler's usage cache, causing TAS workloads to see stale capacity until the pod terminated. (#13764, @sohankunkerkar)
- TAS: Fixed a bug where inadmissible TAS workloads were not automatically requeued when non-TAS pods terminated, potentially leaving workloads stuck pending despite available capacity. (#8709, @sohankunkerkar)
- TAS: Fixed a bug where node replacement treated sibling topology domains with a common string prefix as the same domain. (#14292, @tomsen02)
- TAS: Fixed a bug where node replacement waited for running Pods from other Workloads or unmanaged Pods
  on the failed node. Kueue now checks only the affected Workload’s Pods when TASReplaceNodeOnPodTermination
  is enabled. (#15365, @tenzen-y)
- TAS: Fixed a bug where preemption was not attempted when the only thing blocking a Workload was a conflict held by the Workload that would be preempted, such as a host port. Affects clusters with SchedulerLibraryIntegration enabled. (#15436, @sohankunkerkar)
- TAS: Fixed a bug where preemption-target recomputation used outdated resource usage for ResourceFlavors that share nodes. Kueue now updates usage for all affected flavors. This applies when TASHandleOverlappingFlavors and RecomputeAssignmentUponPreemptionTargetsOverlap are enabled. (#14366, @tenzen-y)
- TAS: Fixed a bug where replacing an unhealthy node could assign a workload to a node already claimed by another workload in the same scheduling cycle, leaving its pod permanently Unschedulable until the PodsReady timeout evicted it. (#14572, @varunsyal)
- TAS: Fixed a bug where resource accounting was incorrect after a ResourceFlavor was deleted and recreated, including ClusterQueues with multiple TAS flavors, allowing workloads to be admitted against topology capacity already used by other admitted workloads. (#13606, @tomsen02)
- TAS: Fixed a bug where scaling up an elastic workload (`ElasticJobsViaWorkloadSlicesWithTAS`) with a leader/workers pod set group could overwrite the running leader pod's `TopologyAssignment` with a newly computed placement, causing the leader pod to be restarted and lose state. Kueue now preserves the leader's existing assignment and only places the newly added workers. (#13574, @RooobinYe)
- TAS: Fixed a bug where the scheduler panicked and crash-looped when logging the snapshot at verbosity `>= 6`, if a topology domain had capacity but no admitted TAS workloads. (#13560, @venuchitta)
- TAS: Fixed a bug where updating `spec.nodeTaints` on a ResourceFlavor with `spec.topologyName` set did not retry inadmissible workloads, leaving them Pending until an unrelated event triggered a requeue. (#13647, @tomsen02)
- TAS: Fixed a bug where workloads were rejected when a node capacity-to-request ratio exceeded the int32 range and the VectorizedResourceRequests feature gate was disabled. (#13528, @tomsen02)
- TAS: Fixed a bug where, with the `SchedulerLibraryIntegration` feature gate enabled, ResourceFlavor tolerations and admission-check PodSetUpdates (for example a ProvisioningRequest nodeSelector) were not applied to the simulated pod, so a workload could stay pending on a tainted node or be assigned to a node its nodeSelector excludes. (#15456, @nsega)
- TAS: Fixed an issue in queue management where workloads requiring a second pass of scheduling could be pre-queued multiple times concurrently, causing duplicate backoff timer callbacks. (#13745, @j-skiba)
- TAS: Fixed an issue where workloads taking a second pass to complete a delayed topology assignment or replace a failed node could lose their existing quota reservation when `waitForPodsReady.blockAdmission` was enabled. Replacing a failed node could also clear the admission of a running workload. (#13685, @apullo777)
- TAS: Fixed inconsistent use of the vectorized `SliceRequests` implementation introduced in #2953 to 
  optimize TAS hot paths. The remaining direct uses of `MapRequests` in non-hot paths are now replaced
  with the `Requests` abstraction, with the implementation selected by factory functions based on the
  `VectorizedResourceRequests` feature gate. The previous `MapRequests` implementation remains available
  when the feature gate is disabled. (#13338, @j-skiba)
- TAS: Fixed node replacement potentially assigning replacement Pods outside a required topology domain when the domain of the remaining assignment cannot be determined. (#16321, @tomsen02)
- TAS: Fixed regression where admission failure events for Topology-Aware Scheduling (TAS) missed reporting the limiting resource when a node's remaining capacity was zero. (#13395, @j-skiba)
- TAS: Introduced the Beta feature gate `TASPartialSlices` (enabled by default) to support scheduling PodSets whose count is not an exact multiple of the slice size. (#15640, @pajakd)
- TAS: Prebuilt Workloads whose topology request differs from their Job or single Pod are now rejected as out of sync instead of being adopted. For TAS Indexed Jobs, the prebuilt Workload's `podIndexLabel` must also match the Job-derived value. Pod groups are unaffected. (#14585, @tomsen02)
- TAS: Reduced excessively large assumptions-violation logs to a short summary. Operators can view the individual leaf domain IDs at verbosity 6 when detailed diagnostics are needed. (#14242, @venuchitta)
- TAS: The MPIJob and LeaderWorkerSet webhooks now reject a `kueue.x-k8s.io/pod-index-offset` annotation that is set together with `kueue.x-k8s.io/podset-group-name`, or whose value is not a non-negative integer. The MPIJob webhook additionally prevents the annotation from being removed or changed on update. This enforces the annotation contract that Topology-Aware Scheduling relies on for Pod rank ordering, preventing configurations that previously left Pods stuck gated. (#14485, @adibmbrk)
- TAS: Workload PodSetTopologyRequest PodSetSliceSize is now validated to be at least 1. Creating or updating workloads with PodSetSliceSize set to 0 is rejected by API validation. (#13634, @mszadkow)
- The Workload validating webhook panicked when the `QuotaReserved` condition was set while `status.admission` was absent, so the API server refused the request with an internal error rather than one naming the field. It is now refused as a validation error. An update that leaves a Workload in the state it was already in is allowed through, so an object that entered etcd without passing through admission, from a restore or a migration, can still be updated and removed. (#14014, @thc1006)
- TrainJob: Fixed a bug where admitting or suspending a TrainJob could remove fields from newer Trainer API versions. Kueue now uses merge patches instead of replacing the whole object. (#14836, @robert-bell)
- TrainJob: Fixed a bug where an evicted or unadmitted TrainJob emitted a `Stopped` event and sent a redundant PATCH request on every reconcile. (#15652, @henry3260)
- TrainJob: Fixed a bug where the TrainJob mutating webhook added a duplicate Kueue-owned runtimePatch entry on every update, causing spec.runtimePatches to accumulate stale entries. (#15213, @kannon92)
- TrainJob: Fixed admission dropping runtime-defined tolerations when ResourceFlavor tolerations were applied, which could leave pods Pending on tainted nodes. (#15162, @izturn)
- VisibilityOnDemand: Fixed a bug where the `PositionInLocalQueue` on the ClusterQueue `pendingworkloads` was being inflated when two LocalQueues in different namespaces share the same name (for example, the auto-created `default` LocalQueue). (#14431, @pujitha24)
- VisibilityOnDemand: Fixed a panic in the pending-workloads endpoints when Prebuilt Workloads (BYOW) w/o priority are created (#14411, @thc1006)
- Workload: Fixed a bug where Workloads with invalid labels or annotations in PodSet template metadata could be admitted and fail later when creating Pods. Kueue now rejects them during admission, controlled by the WorkloadValidationForPodSetMetadata feature gate (Beta, enabled by default). (#13679, @Dasmat13)
- WorkloadAwareScheduler: Fixed assignment failures caused by PodSets that specify a scheduler name other than default-scheduler. The WAS simulator ignores the PodSet scheduler name during feasibility checks. (#15635, @tenzen-y)
- WorkloadPriorityClass: Fixed a bug where a Workload that had reserved quota was repeatedly written with
  a priorityClassRef the API server rejects, when its owner's WorkloadPriorityClass label was removed. (#14565, @gangadhar-res)
- WorkloadPriorityClass: Fixed the WorkloadPriorityClass controller to update workloads referencing a changed class through a bounded, cancellable worker pool instead of a serial, uninterruptible loop, and to report a single update error instead of one per failed workload. (#14737, @pujitha24)
- WorkloadPriorityClassDefaulting: Fixed the defaulting webhook setting the `kueue.x-k8s.io/priority-class: default` label on jobs created in namespaces excluded by `managedJobsNamespaceSelector`. (#15851, @rjgoyln)
- Workloads: Fixed a bug that caused an incorrect pointer value in admission errors when resourceUsage was not divisible by the assigned pod count. Kueue now reports the actual pod count. (#15736, @Kunal241207)
- Workloads: Fixed a bug that could crash the Kueue controller when a namespace-scoped user created a Workload without a controller owner. Kueue now ignores the unrelated Workload. (#15346, @mbobrovskyi)
- Workloads: Fixed a bug where a Workload with pod-level requests smaller than its aggregate container requests could reserve too little quota. Kueue now accounts for at least the aggregate container requests and adds Pod overhead. (#16047, @Dasmat13)
- Workloads: Fixed a bug where a workload requeued after a backoff period was accounted using its raw spec rather than its effective resources, dropping requests derived from limits, LimitRange defaults, and RuntimeClass overhead. Kueue now correctly accounts the adjusted resources on requeue, preventing ClusterQueue overcommitment. (#15096, @tomsen02)

### Other (Cleanup or Flake)

- DRA: Narrowed ResourceSlice change notifications to only ClusterQueues covering DRA-mapped resources, reducing unnecessary inadmissible workload requeue churn. (#13639, @sohankunkerkar)
- FairSharing: Improved preemption performance by up to 20% by precomputing lendable Cohort capacity instead of recalculating it for each preemption candidate. (#15955, @venuchitta)
- Helm: Aligned the default integration framework ordering with the Kustomize
  controller configuration. This does not change the set of enabled integrations
  or their runtime behavior. (#13314, @YQ-Wang)
- Helm: Set the default Cohort controller concurrency to 1 for Helm installations. (#15858, @HsiuChuanHsu)
- KueueViz: Added a generated Ingress manifest for non-Helm installations that serves the dashboard and backend from a single host, routing `/ws`, `/api`, and `/auth` to the backend and `/` to the frontend. (#15863, @HsiuChuanHsu)
- KueueViz: Removed debug console.log and console.error statements from the frontend. WebSocket connection events, flavor data updates, and message-parse errors no longer appear in the browser developer console. Errors are still visible in the KueueViz UI through normal React state handling. (#13983, @Dasmat13)
- LeaderWorkerSet & StatefulSet: The legacy parent-suspended Pod finalizer cleanup has been removed. (#13316, @YQ-Wang)
- MultiKueue: The `MultiKueueBatchJobClearingTTLSecondsAfterFinishedOnWorkerCluster` feature gate is now Alpha and disabled by default. Enable it explicitly to omit `ttlSecondsAfterFinished` from worker Jobs. (#15126, @kevin85421)
- Observability: Fixed logs at verbosity 6 and below that did not conform to the JSON Lines format, allowing log collectors to parse them consistently. (#13637, @Dasmat13)
- RayJob, RayCluster, RayService: Kueue no longer writes the internal, write-only `kueue.x-k8s.io/raycluster-podset-replica-sizes` annotation on Ray workloads. It was superseded by the `kueue.x-k8s.io/raycluster-generation` annotation and was not read by any controller code. (#13605, @kevin85421)
- StatefulSet: Consolidated pod defaulting, queue label synchronization, and ungating into a single patch request per pod, reducing API server requests during StatefulSet pod admission. (#14597, @kavix)
- TAS: The Workload API now rejects negative `spec.podSets[].topologyRequest.subGroupCount` values, which previously produced only a deprecation warning. (#13108, @reruno)

