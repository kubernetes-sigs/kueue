---
title: "Installation"
linkTitle: "Installation"
weight: 1
description: >
  Installing Kueue to a Kubernetes Cluster
aliases:
  - /v0.21/docs/installation/
---

<!-- toc -->

- [Before you begin](#before-you-begin)
- [Install a released version](#install-a-released-version)
  - [Install by kubectl](#install-by-kubectl)
  - [Install by Helm](#install-by-helm)
  - [Add metrics scraping for prometheus-operator](#add-metrics-scraping-for-prometheus-operator)
  - [Add API Priority and Fairness configuration for the visibility API](#add-api-priority-and-fairness-configuration-for-the-visibility-api)
  - [Upgrade policy](#upgrade-policy)
  - [Before you uninstall](#before-you-uninstall)
  - [Uninstall](#uninstall)
- [Install a custom-configured released version](#install-a-custom-configured-released-version)
- [Install the latest development version](#install-the-latest-development-version)
  - [Uninstall](#uninstall-1)
- [Build and install from source](#build-and-install-from-source)
  - [Add metrics scraping for prometheus-operator](#add-metrics-scraping-for-prometheus-operator-1)
  - [Uninstall](#uninstall-2)
- [Install via Helm](#install-via-helm)
- [Change the feature gates configuration](#change-the-feature-gates-configuration)
  - [Check which feature gates are enabled](#check-which-feature-gates-are-enabled)
  - [Feature gates for alpha and beta features](#feature-gates-for-alpha-and-beta-features)
  - [Feature gates for graduated or deprecated features](#feature-gates-for-graduated-or-deprecated-features)
- [What's next](#whats-next)

<!-- /toc -->

## Before you begin

Make sure the following conditions are met:

- A Kubernetes cluster is running; Version 1.35 or newer version is recommended as only such versions are officially supported and tested. Learn how to [install the Kubernetes tools](https://kubernetes.io/docs/tasks/tools/).
- The kubectl command-line tool has communication with your cluster.
- If you install with Helm, Helm 3.14 or newer is required.

Kueue publishes [metrics](/v0.21/docs/reference/metrics) to monitor its operators.
You can scrape these metrics with Prometheus.
Use [kube-prometheus](https://github.com/prometheus-operator/kube-prometheus)
if you don't have your own monitoring system.

The webhook server in kueue uses an internal cert management for provisioning certificates. If you want to use
a third-party one, e.g. [cert-manager](https://github.com/cert-manager/cert-manager), follow the [cert manager guide](/v0.21/docs/tasks/manage/productization/cert_manager).

[feature_gate]: https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/

## Install a released version

### Install by kubectl

To install a released version of Kueue in your cluster by kubectl, run the following command:

```shell
kubectl apply --server-side -f https://github.com/kubernetes-sigs/kueue/releases/download/{{< param "version" >}}/manifests.yaml
```

To wait for Kueue to be fully available, run:

```shell
kubectl wait deploy/kueue-controller-manager -nkueue-system --for=condition=available --timeout=5m
```

### Install by Helm

To install a released version of Kueue in your cluster by [Helm](https://helm.sh/), run the following command:

```shell
helm install kueue oci://registry.k8s.io/kueue/charts/kueue \
  --version={{< param "chart_version" >}} \
  --namespace  kueue-system \
  --create-namespace \
  --wait --timeout 300s
```

You can also use the following command:

```shell
helm install kueue https://github.com/kubernetes-sigs/kueue/releases/download/{{< param "version" >}}/kueue-{{< param "chart_version" >}}.tgz \
  --namespace kueue-system \
  --create-namespace \
  --wait --timeout 300s
```

### Add metrics scraping for prometheus-operator

To allow [prometheus-operator](https://github.com/prometheus-operator/prometheus-operator)
to scrape metrics from kueue components, run the following command:

{{% alert title="Note" color="primary" %}}
This feature depends on [servicemonitor CRD](https://github.com/prometheus-operator/kube-prometheus/blob/main/manifests/setup/0servicemonitorCustomResourceDefinition.yaml), please ensure that CRD is installed first.

We can follow [Prometheus Operator Installing guide](https://prometheus-operator.dev/docs/getting-started/installation/) to install it.
{{% /alert %}}

```shell
kubectl apply --server-side -f https://github.com/kubernetes-sigs/kueue/releases/download/{{< param "version" >}}/prometheus.yaml
```

For more detailed setup instructions and optional metrics configuration, see the [Observability guide](/v0.21/docs/tasks/manage/observability/).

### Add API Priority and Fairness configuration for the visibility API

See [Configure API Priority and Fairness](/v0.21/docs/tasks/manage/monitor_pending_workloads/pending_workloads_on_demand/#configure-api-priority-and-fairness) for more details.

### Upgrade policy

When upgrading Kueue, review the following release notes:

- **Minor releases:** The `.0` release notes for each new minor version you cross.
- **Patch releases:** The patch release notes up to and including your target version, but only within your target minor release line.

**Note:** You do not need to review patch notes from previous minor versions, as those changes are covered in the next `.0` release notes.

{{< upgrade-policy-example >}}

### Downgrade to a version before v0.21

Starting in v0.21, the API server verifies the certificate of the
[visibility server](/v0.21/docs/tasks/manage/monitor_pending_workloads/pending_workloads_on_demand/).
Kueue sets a `caBundle` on the `v1beta2.visibility.kueue.x-k8s.io` APIService, while
earlier versions set `insecureSkipTLSVerify: true` instead. The API server rejects
`insecureSkipTLSVerify` while a `caBundle` is present, so downgrading as usual fails on
the APIService and leaves the visibility API unavailable. Installations that use
cert-manager are not affected.

Before downgrading, delete the APIService. The older manifests or chart recreate it:

```shell
kubectl delete apiservice v1beta2.visibility.kueue.x-k8s.io
```

Then downgrade with `kubectl apply` of the older manifests, `helm rollback`, or
`helm upgrade` to the older chart version.

If you only roll back the controller-manager image and keep the newer manifests, update
the APIService instead:

```shell
kubectl patch apiservice v1beta2.visibility.kueue.x-k8s.io --type=json \
  -p='[{"op":"remove","path":"/spec/caBundle"},{"op":"add","path":"/spec/insecureSkipTLSVerify","value":true}]'
```

### Before you uninstall

Kueue adds the `kueue.x-k8s.io/resource-in-use` finalizer to Workloads, ClusterQueues,
ResourceFlavors, AdmissionChecks and Topologies, and the `kueue.x-k8s.io/managed`
finalizer to the Pods it manages. Only the Kueue controller removes these finalizers.
If you uninstall Kueue while these objects exist, the controller is removed with them,
and the objects and their CustomResourceDefinitions stay in `Terminating`.

To avoid this, delete the Kueue objects while the controller is still running, in this
order:

1. Jobs submitted to Kueue, of any kind (Jobs, JobSets, Pods and so on).
2. Workloads. Most are deleted with their jobs; delete any that `kubectl get workloads -A`
   still lists, such as a prebuilt Workload that no job adopted.
3. LocalQueues and ClusterQueues.
4. Cohorts, ResourceFlavors and AdmissionChecks.
5. Topologies.

The [quick start](/v0.21/docs/getting-started/quick-start/#4-clean-up) cleans up in the same order.

If an uninstall is stuck, see [What if Kueue was uninstalled first?](/v0.21/docs/tasks/troubleshooting/troubleshooting_delete_clusterqueue/#what-if-kueue-was-uninstalled-first).

### Uninstall

To uninstall a released version of Kueue from your cluster by kubectl, run the following command:

```shell
kubectl delete -f https://github.com/kubernetes-sigs/kueue/releases/download/{{< param "version" >}}/manifests.yaml
```

To uninstall a released version of Kueue from your cluster by Helm, run the following command:

```shell
helm uninstall kueue --namespace kueue-system
```

## Install a custom-configured released version

To install a custom-configured released version of Kueue in your cluster, execute the following steps:

1. Download the release's `manifests.yaml` file:

```shell
wget https://github.com/kubernetes-sigs/kueue/releases/download/{{< param "version" >}}/manifests.yaml
```

2. With an editor of your preference, open `manifests.yaml`.
3. In the `kueue-manager-config` ConfigMap manifest, edit the
   `controller_manager_config.yaml` data entry. The entry represents
   the default [KueueConfiguration](/v0.21/docs/reference/kueue-config.v1beta2).
   The contents of the ConfigMap are similar to the following:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: kueue-manager-config
  namespace: kueue-system
data:
  controller_manager_config.yaml: |
    apiVersion: config.kueue.x-k8s.io/v1beta2
    kind: Configuration
    namespace: kueue-system
    health:
      healthProbeBindAddress: :8081
    metrics:
      bindAddress: :8443
      # enableClusterQueueResources: true
    webhook:
      port: 9443
    manageJobsWithoutQueueName: true
    internalCertManagement:
      enable: true
      webhookServiceName: kueue-webhook-service
      webhookSecretName: kueue-webhook-server-cert
    waitForPodsReady:
      timeout: 30m
      recoveryTimeout: 5m
    integrations:
      frameworks:
      - "batch/job"
```

**The `integrations.externalFrameworks` field is available in Kueue v0.7.0 and later.**

{{% alert title="Note" color="primary" %}}
See [All-or-nothing with ready Pods](/v0.21/docs/tasks/manage/setup_wait_for_pods_ready) to learn
more about using `waitForPodsReady` for Kueue.
{{% /alert %}}

{{% alert title="Note" color="primary" %}}
Certain Kubernetes distributions might use batch/jobs to perform maintenance operations.
For these distributions, setting `manageJobsWithoutQueueName` to `true` without disabling the
`batch/job` integration may prevent system-created jobs from executing.
{{% /alert %}}

4. Apply the customized manifests to the cluster:

```shell
kubectl apply --server-side -f manifests.yaml
```

## Install the latest development version

To install the latest development version of Kueue in your cluster, run the
following command:

```shell
kubectl apply --server-side -k "github.com/kubernetes-sigs/kueue/config/default?ref=main"
```

The controller runs in the `kueue-system` namespace.

### Uninstall

Delete the Kueue objects first; see [Before you uninstall](#before-you-uninstall).
To uninstall Kueue, run the following command:

```shell
kubectl delete -k "github.com/kubernetes-sigs/kueue/config/default?ref=main"
```

## Build and install from source

To build Kueue from source and install Kueue in your cluster, run the following
commands:

```sh
git clone https://github.com/kubernetes-sigs/kueue.git
cd kueue
IMAGE_REGISTRY=registry.example.com/my-user make image-local-push deploy
```

### Add metrics scraping for prometheus-operator

To allow [prometheus-operator](https://github.com/prometheus-operator/prometheus-operator)
to scrape metrics from kueue components, run the following command:

```shell
make prometheus
```

### Uninstall

Delete the Kueue objects first; see [Before you uninstall](#before-you-uninstall).
To uninstall Kueue, run the following command:

```sh
make undeploy
```

## Install via Helm

To install and configure Kueue with [Helm](https://helm.sh/), follow the [instructions](https://github.com/kubernetes-sigs/kueue/blob/main/charts/kueue/README.md).

For manager configuration and migration from the YAML string, see the chart's
[manager configuration guide](https://github.com/kubernetes-sigs/kueue/blob/main/charts/kueue/README.md#manager-configuration).

## Change the feature gates configuration

Kueue uses a similar mechanism to configure features as described in [Kubernetes Feature Gates](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates).

You can edit the `kueue-manager-config` `ConfigMap` and add the feature gate you would like to manage, for example:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: kueue-manager-config
  namespace: kueue-system
data:
  controller_manager_config.yaml: |
    apiVersion: config.kueue.x-k8s.io/v1beta2
    kind: Configuration
    featureGates:
      PartialAdmission: true
  ...
```

After changing the `ConfigMap`, you need to restart the `kueue-controller-manager` deployment to have the change enforced, for example using: `kubectl rollout restart deploy kueue-controller-manager -n kueue-system`.

Alternatively, you can edit the `kueue-controller-manager` deployment within the kueue installation namespace and change the `manager` container arguments to include

```
--feature-gates=...,<FeatureName>=<true|false>
```

For example, to enable `PartialAdmission`, you should change the manager deployment as follows:

```diff
kind: Deployment
...
spec:
  ...
  template:
    ...
    spec:
      containers:
      - name: manager
        args:
        - --config=/controller_manager_config.yaml
        - --zap-log-level=2
+       - --feature-gates=PartialAdmission=true
```

### Check which feature gates are enabled

The `kueue-controller-manager` reports the state of every Kueue feature gate through the
`kueue_feature_enabled` metric, so you do not need to reconstruct it from the `ConfigMap`
and the `--feature-gates` argument. The metric is `1` when the gate is enabled and `0`
when it is disabled, and the `stage` label reports the maturity of the gate in the
running version (`ALPHA`, `BETA`, `DEPRECATED`, or empty once the gate is generally
available). See [Prometheus Metrics](/v0.21/docs/reference/metrics) for the full reference.

To list the gates that are enabled:

```promql
kueue_feature_enabled == 1
```

To check a single gate across all replicas:

```promql
kueue_feature_enabled{name="PartialAdmission"}
```

Because the metric is reported per replica, it also surfaces a rolling upgrade or a
misconfigured replica where the gates do not match. Feature gates are read once at
startup, so the values only change after the `kueue-controller-manager` pods restart.

### Feature gates for alpha and beta features

{{< feature-gates-table stage="alpha-beta" >}}

{{% alert title="Note" color="primary" %}}
The ShortWorkloadNames features are available starting from versions 0.15.7 and 0.16.4.
{{% /alert %}}

### Feature gates for graduated or deprecated features

{{< feature-gates-table stage="ga-deprecated" >}}

## What's next

- Follow the [Quick Start](/v0.21/docs/getting-started/quick-start) guide to run your first Job with Kueue.

- Read the [API reference](/v0.21/docs/reference/kueue-config.v1beta2/#Configuration) for `Configuration`

