---
title: "Run LeaderWorkerSet"
linkTitle: "LeaderWorkerSet"
date: 2025-02-17
weight: 6
description: >
   Run a LeaderWorkerSet as a Kueue-managed workload.
---

This page shows how to leverage Kueue's scheduling and resource management
capabilities when running [LeaderWorkerSet](https://github.com/kubernetes-sigs/lws).

We demonstrate how to support scheduling LeaderWorkerSets where a group of Pods constitutes
a unit of admission represented by a Workload. This allows to scale-up and down LeaderWorkerSets
group by group.

This integration is based on the [Plain Pod Group](https://kueue.sigs.k8s.io/v0.20/docs/tasks/run/plain_pods/) integration.

This guide is for [serving users](/v0.20/docs/tasks#serving-user) that have a basic understanding of Kueue.
For more information, see [Kueue's overview](/v0.20/docs/overview).

## Before you begin

1. The `leaderworkerset.x-k8s.io/leaderworkerset` integration is enabled by default.

2. For Kueue v0.15 and earlier, learn how to [install Kueue with a custom manager configuration](/v0.20/docs/installation/#install-a-custom-configured-released-version)
   and ensure that you have the `leaderworkerset.x-k8s.io/leaderworkerset` integration enabled, for example:
   ```yaml
   apiVersion: config.kueue.x-k8s.io/v1beta2
   kind: Configuration
   integrations:
     frameworks:
      - "leaderworkerset.x-k8s.io/leaderworkerset"
   ```
   {{% alert title="Pod integration requirements" color="primary" %}}
   Since Kueue v0.15, you don't need to explicitly enable `"pod"` integration to use the `"leaderworkerset.x-k8s.io/leaderworkerset"` integration.

   For Kueue v0.14 and earlier, `"pod"` integration must be explicitly enabled.

   See [Run Plain Pods](/v0.20/docs/tasks/run/plain_pods/#before-you-begin) for configuration details.
   {{% /alert %}}

3. Check [Administer cluster quotas](/v0.20/docs/tasks/manage/administer_cluster_quotas) for details on the initial Kueue setup.

## Running a LeaderWorkerSet admitted by Kueue

When running a LeaderWorkerSet on Kueue, take into consideration the following aspects:

### a. Queue selection

The target [local queue](/v0.20/docs/concepts/local_queue) should be specified in the `metadata.labels` section of the LeaderWorkerSet configuration.

```yaml
metadata:
  labels:
    kueue.x-k8s.io/queue-name: user-queue
```

### b. Configure the resource needs
The resource needs of the workload can be configured in the `spec.template.spec.containers`.

```yaml
spec:
  leaderWorkerTemplate:
    leaderTemplate:
      spec:
        containers:
          - resources:
              requests:
                cpu: "100m"
    workerTemplate:
      spec:
        containers:
          - resources:
              requests:
                cpu: "100m"
```

### c. Scaling

You can perform scale up or scale down operations on a LeaderWorkerSet `.spec.replicas`.

The unit of scaling is a LWS group. By changing the number of `replicas` in the LWS you can create
or delete entire groups of Pods. As a result of scale up the newly created group of Pods is
suspended by a scheduling gate, until the corresponding Workload is admitted.

### d. Updating the Pod templates

While Kueue manages a LeaderWorkerSet, it rejects changes to the fields of the Pod templates
that affect admission, such as the resource requests, the `nodeSelector` or the `affinity`.

When you enable the alpha `ValidateEffectiveRequestsOnPodTemplateUpdate`
[feature gate](/v0.20/docs/getting-started/installation/#feature-gates-for-alpha-and-beta-features), Kueue also
rejects changes that keep the requests in the templates but change the effective resource requests
of the Pods, which the quota of the Workloads is based on:

- Adding, changing or removing a limit of a container that has no request for that resource.
- Changing a Pod-level limit in `resources.limits` of a resource that has no Pod-level request.
- Turning an init container into a sidecar container with `restartPolicy: Always`.

Kueue computes the effective requests as for the quota of the Workloads: limits are used as missing
requests, for the containers and for the Pod-level resources, then the defaults of the LimitRanges
in the namespace fill in the requests that are still missing. With Pod-level resources, the
effective request of a resource is the larger of the Pod-level request and the requests of the
containers (init containers count at their peak, sidecar containers together with the regular
containers).
A change that leaves the effective requests the same is accepted, for example raising a container
limit that has no request while the container requests stay at or below the Pod-level limit.
To change a Pod-level limit later, set the Pod-level request of that resource when you create the
LeaderWorkerSet: adding a Pod-level request is rejected while Kueue manages the LeaderWorkerSet.

The feature gate is disabled by default. While it is disabled, Kueue accepts these changes, so the
quota of the Workloads can differ from what the new Pods request.

## Example
Here is a sample LeaderWorkerSet:

{{< include "v0.20/examples/serving-workloads/sample-leaderworkerset.yaml" "yaml" >}}

You can create the LeaderWorkerSet using the following command:

```sh
kubectl create -f sample-leaderworkerset.yaml
```

## Configure Topology Aware Scheduling

For performance-sensitive workloads like large-scale inference or distributed training, you may require the Leader and Worker pods to be co-located within a specific network topology domain (e.g., a rack or a data center block) to minimize latency.

Kueue supports Topology Aware Scheduling (TAS) for LeaderWorkerSet by reading annotations from the Pod templates. To enable this:

- [Configure the cluster for Topology Aware Scheduling](/v0.20/docs/concepts/topology_aware_scheduling).
- Add the `kueue.x-k8s.io/podset-required-topology` annotation to both the `leaderTemplate` and the `workerTemplate`.
- Add the `kueue.x-k8s.io/podset-group-name` annotation to both the `leaderTemplate` and the `workerTemplate` with the same value. This ensures that the Leader and Workers are scheduled in the same topology domain.

### Example: Rack-Level Co-location

The following example uses the `podset-group-name` annotation to ensure that the Leader and all Workers are scheduled within the same rack (represented by the `cloud.provider.com/topology-rack` label).

{{< include "v0.20/examples/serving-workloads/sample-leaderworkerset-tas.yaml" "yaml" >}}

When `replicas` is greater than 1 (as in the example above where `replicas: 2`), the topology constraints apply to each replica individually. This means that for each replica, the Leader and its Workers will be co-located in the same topology domain (e.g., rack), but different replicas may be assigned to different topology domains.

## Multikueue
Check [MultiKueue](/v0.20/docs/tasks/run/multikueue/leaderworkerset) for details on running LeaderWorkerSets in MultiKueue environment.

## Troubleshooting

For general troubleshooting guidance, see the [Kueue troubleshooting guide](/v0.20/docs/tasks/troubleshooting).

### Long LeaderWorkerSet names

By default, Kueue stores the pod-group identifier in the
`kueue.x-k8s.io/pod-group-name` label, which inherits Kubernetes'
63-character label value limit. Because Kueue derives this value by appending
a group suffix to the LeaderWorkerSet name, the effective LWS name limit is
**39 characters**.

Enable the alpha
[`WorkloadIdentifierAnnotations`](/v0.20/docs/getting-started/installation/#feature-gates-for-alpha-and-beta-features)
feature gate to store the identifier in an annotation instead, removing
Kueue's label-length constraint. With the feature gate enabled, the effective
limit shifts to the upstream LWS constraint of **51 characters**
(see [Unable to Create LWS Object with a Name Exceeding 51 Characters](https://lws.sigs.k8s.io/docs/troubleshooting/#3-unable-to-create-lws-object-with-a-name-exceeding-51-characters) in the LWS troubleshooting guide).
