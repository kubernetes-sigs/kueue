---
title: "Configure Prometheus with TLS"
date: 2025-03-14
weight: 2
description: >
  Configure Prometheus with TLS using cert-manager
---

{{% alert title="Note" color="primary" %}}
For basic Prometheus setup without TLS, see [Setup Prometheus](/docs/tasks/manage/observability/setup_prometheus).
This page covers advanced TLS configuration with cert-manager.
{{% /alert %}}

This page shows how to configure Kueue to use Prometheus metrics with TLS encryption.

The page is intended for a [batch administrator](/docs/tasks#batch-administrator).

## Before you begin

Make sure the following conditions are met:

- A Kubernetes cluster is running.
- The kubectl command-line tool has communication with your cluster.
- [Kueue is installed](/docs/installation).
- Prometheus is [installed](https://prometheus-operator.dev/docs/getting-started/installation/)
- Cert Manager can be optionally [installed](https://cert-manager.io/docs/installation/)

Kueue supports either Kustomize or installation via a Helm chart.

### Kustomize Installation

1. Enable `prometheus` in `config/default/kustomization.yaml` and uncomment all sections with 'PROMETHEUS'.
2. To authorize scrapes with a dedicated ServiceAccount token, also uncomment all sections with 'PROMETHEUS-SCRAPER'.

#### Kustomize Prometheus with certificates

If you want to enable TLS verification for the metrics endpoint, follow the directions below.

  1. Set `internalCertManagement.enable` to `false` in the kueue configuration.
  2. Comment out the `internalcert` folder in `config/default/kustomization.yaml`.
  3. Enable `cert-manager` in `config/default/kustomization.yaml` and uncomment all sections with 'CERTMANAGER'.
  4. To enable secure metrics with TLS protection, uncomment all sections with 'PROMETHEUS-WITH-CERTS'.

### Helm Installation

#### Prometheus installation

Kueue can also supports helm deployment for Prometheus.

1. Set `enablePrometheus` in your values.yaml file to true.

#### Helm Prometheus with certificates

If you want to secure the metrics endpoints with external certificates:

1. Set both `enableCertManager` and `enablePrometheus` to true. Setting `enableCertManager` also disables internal cert management, unless you set `internalCertManagement` explicitly in `managerConfig`.
2. The chart configures the ServiceMonitor to verify the metrics certificate issued by cert-manager, so no `tlsConfig` is needed.

To customize it, set `metrics.serviceMonitor.tlsConfig`. It replaces the generated configuration, so set `serverName` and `ca` yourself. Certificate verification stays disabled unless you set `insecureSkipVerify: false`. For example:

```yaml
...
metrics:
  prometheusNamespace: monitoring
# tls configs for serviceMonitor
  serviceMonitor:
    tlsConfig:
      serverName: kueue-controller-manager-metrics-service.kueue-system.svc
      insecureSkipVerify: false
      ca:
        secret:
          name: kueue-metrics-server-cert
          key: ca.crt
      cert:
        secret:
          name: kueue-metrics-server-cert
          key: tls.crt
      keySecret:
        name: kueue-metrics-server-cert
        key: tls.key
```

#### Helm ServiceMonitor Secret-based authorization

By default, the Helm chart configures the ServiceMonitor with `bearerTokenFile`. If your Prometheus instance disables filesystem access through ServiceMonitors (for example, `spec.arbitraryFSAccessThroughSMs.deny: true`), configure `metrics.serviceMonitor.authorization` to reference a Secret in the Kueue release namespace instead:

```yaml
metrics:
  serviceMonitor:
    authorization:
      type: Bearer
      credentials:
        name: kueue-metrics-token
        key: token
```

When `metrics.serviceMonitor.authorization` is set, the chart renders `spec.endpoints[0].authorization` and omits `bearerTokenFile`. Create the Secret in the same namespace as the Kueue release and ensure the token's identity is permitted to scrape `GET /metrics` (for example, via a ClusterRoleBinding to the `<release-fullname>-metrics-reader` ClusterRole).

#### Helm ServiceMonitor chart-managed scraper ServiceAccount (opt-in)

If you do not want to create and bind the token yourself, the chart can create a scraper ServiceAccount for you. This is disabled by default (`metrics.serviceMonitor.createServiceAccount: false`). Enable it together with `enablePrometheus`:

```yaml
enablePrometheus: true
metrics:
  serviceMonitor:
    createServiceAccount: true
```

When enabled, the chart creates a ServiceAccount, a long-lived token Secret for it, and a ClusterRoleBinding to the `<release-fullname>-metrics-reader` ClusterRole, which permits `GET /metrics`. The ServiceMonitor then authorizes scrapes with that token Secret.

`metrics.serviceMonitor.createServiceAccount` is mutually exclusive with `metrics.serviceMonitor.authorization`. Set only one of them.

{{% alert title="Note" color="primary" %}}
A chart-managed long-lived token does not rotate. Where possible, prefer the Secret-based authorization above with an existing Secret whose token is rotated independently of the Kueue release.
{{% /alert %}}
