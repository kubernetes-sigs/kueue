---
title: "Run SparkApplications in Multi-Cluster"
linkTitle: "SparkApplication"
weight: 5
date: 2026-12-02
description: >
  Run a MultiKueue scheduled SparkApplication.
---

{{< feature-state state="alpha" for_version="v0.22" >}}

## Before you begin

Check the [MultiKueue installation guide](/docs/tasks/manage/setup_multikueue) on how to properly setup MultiKueue clusters.

In the manager cluster and in every worker cluster:

- Use Kueue v0.22.0 or later.
- Enable the SparkApplication integration, as described in [Run a SparkApplication](/docs/tasks/run/kubeflow/sparkapplications/#before-you-begin).
- Install [Spark Operator](https://www.kubeflow.org/docs/components/spark-operator/getting-started/#installation) v2.6.0 or later.
  Earlier versions do not have the `spec.managedBy` field.

In every worker cluster:

- Create the service account of the Spark driver in the namespace of the SparkApplication,
  and add that namespace to the [Spark job namespaces](https://www.kubeflow.org/docs/components/spark-operator/getting-started/#about-spark-job-namespaces) of the Spark Operator.
- Allow the manager cluster to manage SparkApplications.
  The [MultiKueue kubeconfig script](/docs/tasks/manage/setup_multikueue/#multikueue-specific-kubeconfig) grants this access.
  If you created the kubeconfig with an earlier version of the script, add rules for `sparkapplications` and
  `sparkapplications/status` in the `sparkoperator.k8s.io` API group to the role of the MultiKueue service account.

{{% alert title="Note" color="primary" %}}
The manager cluster watches the SparkApplications in every worker cluster.
If a worker cluster does not have the SparkApplication CRD or the access rules above, the `MultiKueueCluster` stays `Active`, and after `workerLostTimeout` the `Active` condition message reports the failing `SparkApplication` watch.
Prepare the worker clusters before you enable the SparkApplication integration in the manager cluster.
{{% /alert %}}

## MultiKueue integration

Once the setup is complete you can test it by running the SparkApplication [`sample-sparkapplication.yaml`](/docs/tasks/run/kubeflow/sparkapplications/#sample-sparkapplication),
with the `kueue.x-k8s.io/queue-name` label set to a LocalQueue that uses MultiKueue.

{{% alert title="Note" color="primary" %}}
Kueue defaults the `spec.managedBy` field to `kueue.x-k8s.io/multikueue` on the manager cluster for SparkApplication.

This allows the Spark Operator to ignore the SparkApplications managed by MultiKueue on the manager cluster, and in particular skip submitting them.

The Pods are created and the actual computation will happen on the mirror copy of the SparkApplication on the selected worker cluster.
The mirror copy of the SparkApplication does not have the field set.
{{% /alert %}}

Kueue copies the status of the SparkApplication from the worker cluster to the manager cluster,
so you can follow the application in the manager cluster:

```shell
kubectl get sparkapplication spark-pi
```

The status shows the state of the application in the worker cluster, such as `RUNNING` or `COMPLETED`.

## Limitations

- MultiKueue does not support [dynamic allocation](/docs/tasks/run/kubeflow/sparkapplications/#d-dynamic-allocation).
  Kueue rejects a SparkApplication that has the `kueue.x-k8s.io/elastic-job: "true"` annotation when it is managed by MultiKueue.
- The executor Pods are not in the manager cluster.
  With [`waitForPodsReady`](/docs/tasks/manage/setup_wait_for_pods_ready) in the manager cluster,
  Kueue considers the SparkApplication ready once its state is `RUNNING`.
  Kueue in the worker cluster checks the executor Pods.
