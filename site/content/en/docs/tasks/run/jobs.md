---
title: "Run A Kubernetes Job"
linkTitle: "Kubernetes Jobs"
date: 2022-02-14
weight: 4
description: >
  Run a Job in a Kubernetes cluster with Kueue enabled.
---

This page shows you how to run a Job in a Kubernetes cluster with Kueue enabled.

The intended audience for this page are [batch users](/docs/tasks#batch-user).

## Before you begin

Make sure the following conditions are met:

- A Kubernetes cluster is running.
- The kubectl command-line tool has communication with your cluster.
- [Kueue is installed](/docs/installation).
- The cluster has [quotas configured](/docs/tasks/manage/administer_cluster_quotas).

The following picture shows all the concepts you will interact with in this tutorial:

![Kueue Components](/images/queueing-components.svg)

## 0. Identify the queues available in your namespace

Run the following command to list the `LocalQueues` available in your namespace.

```shell
kubectl -n default get localqueues
# Or use the 'queues' alias.
kubectl -n default get queues
```

The output is similar to the following:

```bash
NAME         CLUSTERQUEUE    PENDING WORKLOADS
user-queue   cluster-queue   3
```

The [ClusterQueue](/docs/concepts/cluster_queue) defines the quotas for the
Queue.

## 1. Define the Job

Running a Job in Kueue is similar to [running a Job in a Kubernetes cluster](https://kubernetes.io/docs/tasks/job/)
without Kueue. However, you must set the `kueue.x-k8s.io/queue-name` label selecting the LocalQueue you want to submit the Job to.
You can also skip setting the "queue name" label if you use [LocalQueue defaulting](/docs/tasks/manage/enforce_job_management/setup_default_local_queue).

You should specify [resource requests or limits](https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/) for each Job Pod.
If you specify only limits, Kueue will treat the limit values as requests. See [how Kueue uses resource requests](/docs/concepts/workload#resource-requests) for details.

Note that you do not need to create the Job in a [suspended state](https://kubernetes.io/docs/concepts/workloads/controllers/job/#suspending-a-job).
Kueue automatically manages the Job's suspension via webhook and decides when it's the best time to start the Job.

Here is a sample Job with three Pods that just sleep for a few seconds.

{{< include "examples/jobs/sample-job.yaml" "yaml" >}}

## 2. Run the Job

You can run the Job with the following command:

```shell
kubectl create -f sample-job.yaml
```

Kueue creates a [Workload](/docs/concepts/workload) for the Job.
List the Workloads in the Job's namespace to find its generated name:

```shell
kubectl -n default get workloads.kueue.x-k8s.io
```

The output will be similar to the following:

```shell
NAME                         QUEUE        RESERVED IN     ADMITTED   FINISHED   AGE
job-sample-job-sl4bm-8d56e   user-queue                                         1s
```

## 3. (Optional) Monitor the status of the workload

For the Job `sample-job-sl4bm`, the example Workload is `job-sample-job-sl4bm-8d56e`.
In the following commands, replace the example names with the Job name from
`kubectl create` and the Workload name from the `NAME` column above.

```shell
kubectl -n default describe workload job-sample-job-sl4bm-8d56e
```

If the ClusterQueue doesn't have enough quota to run the Workload, the output
will be similar to the following:

```shell
Name:         job-sample-job-sl4bm-8d56e
Namespace:    default
Labels:       <none>
Annotations:  <none>
API Version:  kueue.x-k8s.io/v1beta2
Kind:         Workload
Metadata:
  ...
Spec:
  ...
Status:
  Conditions:
    Last Probe Time:       2022-03-28T19:43:03Z
    Last Transition Time:  2022-03-28T19:43:03Z
    Message:               workload didn't fit
    Reason:                Pending
    Status:                False
    Type:                  Admitted
Events:               <none>
```

When the ClusterQueue has enough quota to run the Workload, it will admit
the Workload. To see if the Workload was admitted, run the following command:

```shell
kubectl -n default get workloads.kueue.x-k8s.io
```

The output is similar to the following:

```shell
NAME                         QUEUE        RESERVED IN     ADMITTED   FINISHED   AGE
job-sample-job-sl4bm-8d56e   user-queue   cluster-queue   True                  1s
```

To view the event for the Workload admission, run the following command:

```shell
kubectl -n default describe workload job-sample-job-sl4bm-8d56e
```

The output is similar to the following:

```shell
...
Events:
  Type    Reason    Age   From           Message
  ----    ------    ----  ----           -------
  Normal  Admitted  50s   kueue-manager  Admitted by ClusterQueue cluster-queue
```

To continue monitoring the Workload progress, you can run the following command:

```shell
kubectl -n default describe workload job-sample-job-sl4bm-8d56e
```

Once the Workload has finished running, the output is similar to the following:

```shell
...
Status:
  Conditions:
    ...
    Last Probe Time:       2022-03-28T19:43:37Z                                                                                                                      
    Last Transition Time:  2022-03-28T19:43:37Z                                                                                                                      
    Message:               Job finished successfully                                                                                                                 
    Reason:                JobFinished                                                                                                                               
    Status:                True                                                                                                                                      
    Type:                  Finished
...
```

To review more details about the Job status, run the following command:

```shell
kubectl -n default describe job sample-job-sl4bm
```

The output is similar to the following:

```shell
Name:             sample-job-sl4bm
Namespace:        default
...
Start Time:       Mon, 28 Mar 2022 15:45:17 -0400
Completed At:     Mon, 28 Mar 2022 15:45:49 -0400
Duration:         32s
Pods Statuses:    0 Active / 3 Succeeded / 0 Failed
Pod Template:
  ...
Events:
  Type    Reason            Age   From                  Message
  ----    ------            ----  ----                  -------
  Normal  Suspended         22m   job-controller        Job suspended
  Normal  CreatedWorkload   22m   kueue-job-controller  Created Workload: default/job-sample-job-sl4bm-8d56e
  Normal  SuccessfulCreate  19m   job-controller        Created pod: sample-job-sl4bm-7bqld
  Normal  Started           19m   kueue-job-controller  Admitted by clusterQueue cluster-queue
  Normal  SuccessfulCreate  19m   job-controller        Created pod: sample-job-sl4bm-7jw4z
  Normal  SuccessfulCreate  19m   job-controller        Created pod: sample-job-sl4bm-m7wgm
  Normal  Resumed           19m   job-controller        Job resumed
  Normal  Completed         18m   job-controller        Job completed
```

Since events have a timestamp with a resolution of seconds, the events might
be listed in a slightly different order from which they actually occurred.

## Partial admission

{{< feature-state state="beta" for_version="v0.5" >}}

Kueue provides the ability for a batch user to create Jobs that ideally will run with a parallelism `P0` but can accept a smaller parallelism, `Pn`, if the Job does not fit within the available quota.

Kueue will only attempt to decrease the parallelism after both _borrowing_ and _preemption_ was taken into account in the admission process, and none of them are feasible.

To allow partial admission you can provide the minimum acceptable parallelism `Pmin` in `kueue.x-k8s.io/job-min-parallelism` annotation of the Job, `Pn` should be greater than 0 and less than `P0`. When a Job is partially admitted its parallelism will be set to `Pn`, `Pn` will be set to the maximum acceptable value between `Pmin` and `P0`. The Job's completions count will not be changed.

For example, a Job defined by the following manifest:

{{< include "examples/jobs/sample-job-partial-admission.yaml" "yaml" >}}

When queued in a ClusterQueue with only 9 CPUs available, it will be admitted with `parallelism=9`. Note that the number of completions doesn't change.

Do not combine partial admission with Kubernetes gang scheduling
(`spec.scheduling.schedulingPolicy.gang`). See
[Workload-Aware Scheduling](/docs/concepts/workload_aware_scheduling#gang-scheduling-and-partial-admission).

## ElasticJob

{{< feature-state state="alpha" for_version="v0.13" >}}

Kueue supports the ability for batch users to scale a `Job`'s parallelism **without recreating, restarting, or suspending** the Job.

To enable this feature, ensure the following:

* The `ElasticJobsViaWorkloadSlices` feature gate is set to `true`
* The Job is annotated with `kueue.x-k8s.io/elastic-job: "true"`

For example, a Job defined by the following manifest:

{{< include "examples/jobs/sample-scalable-job.yaml" "yaml" >}}

Once the Job is created, you can scale it by updating the `parallelism` field and applying the change.

When scaling **up**, you should observe:

* A **new workload** created and admitted for the updated parallelism
* The **previous workload** being marked as `Finished`

### Example Walkthrough

#### Create

1. Create a Job using the provided example.
2. Observe the Job, Pod, and Workload objects.

```text
kubectl get job,deploy,rs,pod,workload

NAME                           STATUS    COMPLETIONS   DURATION   AGE
job.batch/sample-elastic-job   Running   0/10          4s         4s

NAME                           READY   STATUS    RESTARTS   AGE
pod/sample-elastic-job-468nl   1/1     Running   0          4s
pod/sample-elastic-job-gd9qn   1/1     Running   0          4s
pod/sample-elastic-job-snk6j   1/1     Running   0          4s

NAME                                                   QUEUE       RESERVED IN   ADMITTED   FINISHED   ACTIVE   POD-COUNT   AGE
workload.kueue.x-k8s.io/job-sample-elastic-job-615b3   user-queue  user-queue    True                  true     3           4s
```

#### Scale Down

1. Update the example, reducing the `parallelism` value from `3` to `1`.
2. Observe changes to the Job, Pod, and Workload objects.

```text
kubectl get job,deploy,rs,pod,workload

NAME                           STATUS    COMPLETIONS   DURATION   AGE
job.batch/sample-elastic-job   Running   0/10          27s        27s

NAME                           READY   STATUS        RESTARTS   AGE
pod/sample-elastic-job-468nl   1/1     Terminating   0          27s <-- 
pod/sample-elastic-job-gd9qn   1/1     Running       0          27s
pod/sample-elastic-job-snk6j   1/1     Terminating   0          27s <--

NAME                                                   QUEUE       RESERVED IN   ADMITTED   FINISHED   ACTIVE   POD-COUNT   AGE
workload.kueue.x-k8s.io/job-sample-elastic-job-615b3   user-queue  user-queue    True                  true     1           4s
```

* Two Pods are terminating, while the remaining Pod continues running.
* No new Workload object is created.

#### Scale Up

1. Update the example, increasing the `parallelism` value from `1` to `4`.
2. Observe changes to the Job, Pod, and Workload objects.

```text
kubectl get job,deploy,rs,pod,workload

NAME                           STATUS    COMPLETIONS   DURATION   AGE
job.batch/sample-elastic-job   Running   1/10          82s        82s

NAME                           READY   STATUS      RESTARTS   AGE
pod/sample-elastic-job-4xtsq   1/1     Running     0          10s 
pod/sample-elastic-job-fl6j4   1/1     Running     0          10s
pod/sample-elastic-job-gd9qn   1/1     Running     0          52s <-- old pod
pod/sample-elastic-job-q482v   1/1     Running     0          10s


NAME                                                   QUEUE       RESERVED IN   ADMITTED   FINISHED   ACTIVE   POD-COUNT   AGE
workload.kueue.x-k8s.io/job-sample-elastic-job-615b3   user-queue  user-queue    True       True       true     1           52s <-- old workload
workload.kueue.x-k8s.io/job-sample-elastic-job-992ea   user-queue  user-queue    True                  true     4           10s <-- new workload
```

* New Pods are created and running.
* A **new Workload** is created with the updated Pod count.
* The **old Workload** is marked as `Finished`.

### Partial scale-up

{{< feature-state state="alpha" for_version="v0.21" >}}

By default, Kueue admits a scale-up only when all the added Pods fit in the quota.
With partial scale-up, Kueue admits as many of the added Pods as the quota allows.

To enable partial scale-up, set up the Job as an ElasticJob as described above, and also do the following:

* Set the `ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp` feature gate to `true`
* Annotate the Job with `kueue.x-k8s.io/elastic-job-scale-up-strategy: "partial"`

If only some of the added Pods fit in the quota, Kueue does the following:

* Admits the new Workload for only the Pods that fit. The Job's `parallelism` stays the same.
* Removes the `kueue.x-k8s.io/elastic-job` scheduling gate only from the added Pods that fit. The other added Pods stay `SchedulingGated`.
* Keeps a separate Workload for the full `parallelism` pending, and admits more of the remaining Pods as quota is freed.

For an `Indexed` Job, Kueue removes the scheduling gate in ascending completion index order.
This order needs the `TopologyAwareScheduling` feature gate, which is enabled by default.
Without that gate, Kueue uses Pod name order.

Do not use partial scale-up for Jobs that get a
[`PodGroup`](/docs/concepts/workload_aware_scheduling#how-kueue-and-was-work-together) on clusters where the
Kubernetes `WorkloadWithJob` feature gate is enabled, including Jobs without gang
scheduling: the added Pods that fit in the quota are not scheduled until the
quota for all added Pods is available. See
[Workload-Aware Scheduling](/docs/concepts/workload_aware_scheduling#elastic-jobs-and-scale-up).

### Partial preemption

{{< feature-state state="alpha" for_version="v0.21" >}}

With [partial preemption](/docs/concepts/preemption/partial_preemption), Kueue can reclaim part of the quota
of a running Job by evicting some of its Pods, instead of suspending the Job.

To use partial preemption, set up the Job as an ElasticJob as described above, and also do the following:

* Set the `PartialPreemption` feature gate to `true`.
* Annotate the Job with `kueue.x-k8s.io/partial-preemption: "true"`.
* Annotate the Pod template with `kueue.x-k8s.io/podset-partial-preemption-min-retained-count`, set to the
  lowest number of Pods that Kueue leaves running. The value must be lower than the number of Pods of the Job,
  which is `parallelism`, or `completions` if it is lower.
* Set `completionMode: Indexed` and `restartPolicy: Never`, and add a `podFailurePolicy` rule that ignores the
  `DisruptionTarget` Pod condition. Kueue rejects a Job that opts in without these settings. Put the
  `DisruptionTarget` rule before any other rule that can match an evicted Pod, because Kubernetes applies the
  first matching rule (Kueue checks only that the rule is present, not its order). With that rule matched first,
  the Pods that Kueue evicts do not count toward `backoffLimit`.

{{< include "examples/jobs/sample-job-partial-preemption.yaml" "yaml" >}}

When Kueue shrinks the Job, the following happens:

* Kueue evicts the Pods with the highest completion indexes.
* The Job controller creates replacement Pods for those indexes. The replacement Pods stay `SchedulingGated`,
  and the Job's `parallelism` stays the same.
* When quota is available again, Kueue removes the scheduling gate from the replacement Pods.

The Job controller creates the replacement Pods after its
[back-off delay for failed Pods](https://kubernetes.io/docs/concepts/workloads/controllers/job/#pod-backoff-failure-policy),
which grows with the number of Pods that Kueue evicts at once. The replacement Pods can therefore appear
minutes after the shrink. Kueue can admit the Job at its full size again before the Job controller creates them.

A Pod that exits with code 0 when it is evicted completes its index. Make sure that the containers of the Job
do not exit successfully on `SIGTERM` before the work of the index is done.
