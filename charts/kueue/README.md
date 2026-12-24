# kueue

![Version: 0.21.2](https://img.shields.io/badge/Version-0.21.2-informational?style=flat-square) ![Type: application](https://img.shields.io/badge/Type-application-informational?style=flat-square) ![AppVersion: v0.21.2](https://img.shields.io/badge/AppVersion-v0.21.2-informational?style=flat-square)

Kueue is a set of APIs and controllers for job queueing. It is a job-level manager that decides when a job should be admitted to start (as in pods can be created) and when it should stop (as in active pods should be deleted).

### Installation

Quick start instructions for the setup and configuration of kueue using Helm.

#### Prerequisites

- [Helm](https://helm.sh/docs/intro/quickstart/#install-helm) 3.14 or newer
- (Optional) [Cert-manager](https://cert-manager.io/docs/installation/)

#### Installing the chart

##### Install chart using Helm v4+

Either clone the kueue repository:

```bash
$ git clone git@github.com:kubernetes-sigs/kueue.git
$ cd kueue/charts
$ helm install kueue kueue/ --create-namespace --namespace kueue-system
```

Or use the charts pushed to `oci://registry.k8s.io/kueue/charts/kueue`:

```bash
helm install kueue oci://registry.k8s.io/kueue/charts/kueue --version="0.21.2" --create-namespace --namespace=kueue-system
```

For more advanced parametrization of Kueue, we recommend using a local overrides file, passed via the `--values` flag. For example:

```yaml
controllerManager:
  featureGates:
    - name: TopologyAwareScheduling
      enabled: true
  replicas: 2
  manager:
    resources:
      limits:
        cpu: "2"
        memory: 2Gi
      requests:
        cpu: "2"
        memory: 2Gi
```

```bash
helm install kueue oci://registry.k8s.io/kueue/charts/kueue --version="0.21.2" \
  --create-namespace --namespace=kueue-system \
  --values overrides.yaml
```

You can also use the `--set` flag. For example, to enable a feature gate (e.g., `TopologyAwareScheduling`):

```bash
helm install kueue oci://registry.k8s.io/kueue/charts/kueue --version="0.21.2" \
  --create-namespace --namespace=kueue-system \
  --set "controllerManager.featureGates[0].name=TopologyAwareScheduling" \
  --set "controllerManager.featureGates[0].enabled=true"
```

##### Offline manifest generation

When generating manifests offline, set the destination Kubernetes version explicitly. Without `--kube-version`, Helm uses the client's built-in Kubernetes version, and Kustomize uses the same default when `kubeVersion` is omitted. A client default of 1.36 or later renders the enabled MutatingAdmissionPolicy and binding even for a destination cluster older than 1.36. For example, with Helm:

```bash
helm template kueue oci://registry.k8s.io/kueue/charts/kueue --version="<FIXED_CHART_VERSION>" \
  --namespace kueue-system --kube-version v1.36.0 --set enableMutatingAdmissionPolicy=true
```

For Kustomize's Helm integration with Helm v4, use Kustomize v5.8.1 or later and this `kustomization.yaml`:

```yaml
helmCharts:
  - name: kueue
    repo: oci://registry.k8s.io/kueue/charts
    version: <FIXED_CHART_VERSION>
    kubeVersion: v1.36.0
    releaseName: kueue
    namespace: kueue-system
    valuesInline:
      enableMutatingAdmissionPolicy: true
```

Replace `<FIXED_CHART_VERSION>` with a chart version that can render MutatingAdmissionPolicy and its binding from the target Kubernetes version when API discovery is unavailable, set the target version to the Kubernetes version of the destination cluster, and run `kustomize build --enable-helm .`. Helm or Kustomize must first be able to retrieve the chart; for offline Kustomize builds, prefetch it under `charts/kueue-<FIXED_CHART_VERSION>/kueue`.

##### Verify that controller pods are running properly.

```bash
$ kubectl get deploy -n kueue-system
NAME                           READY   UP-TO-DATE   AVAILABLE   AGE
kueue-controller-manager       1/1     1            1           7s
```

##### Cert Manager

Kueue has support for third-party certificates.
One can enable this by setting `enableCertManager` to true.
By default the chart creates a self-signed `Issuer`. To reuse an existing
`Issuer` or `ClusterIssuer`, set `certManager.issuerRef`, for example:

```yaml
enableCertManager: true
certManager:
  issuerRef:
    group: cert-manager.io
    kind: ClusterIssuer
    name: my-cluster-issuer
```

If you reference a namespace-scoped `Issuer`, it must already exist in the
same namespace as the Helm release.
The referenced issuer must provide the CA data required by Kueue's cert-manager
integration, including `ca.crt` in the generated Secrets and the CA bundle used
for webhook and visibility API injection.

This will use certManager to generate a secret, inject the CABundles and set up the TLS.

Check out the [site](https://kueue.sigs.k8s.io/docs/tasks/manage/productization/cert_manager/)
for more information on installing cert manager with our Helm chart.

##### Prometheus

Kueue supports Prometheus metrics.
Check out the [site](https://kueue.sigs.k8s.io/docs/tasks/manage/productization/prometheus/)
for more information on installing kueue with metrics using our Helm chart.

### Configuration

#### Manager configuration

When `managerConfig.mode` is omitted, a supplied
`managerConfig.controllerManagerConfigYaml` takes precedence as a
complete configuration, including an explicitly empty string. Otherwise,
`managerConfig.structuredOverrides` merges with chart defaults. The manager and
job webhooks use the same resolved configuration. Null values for `mode`,
`controllerManagerConfigYaml`, or `structuredOverrides` are treated as absent
when selecting the configuration.

| Inputs (mode omitted) | Behavior |
|---|---|
| Neither supplied | Use chart defaults. |
| Only `structuredOverrides` | Merge overrides with chart defaults. An empty map uses defaults. |
| `controllerManagerConfigYaml` supplied | Use the YAML as a complete replacement; ignore structured overrides. |
| `controllerManagerConfigYaml: ""` | Keep the legacy empty configuration: Kueue uses its built-in defaults, not the chart defaults. Certificate-management settings still apply. |

Select an input explicitly with optional `managerConfig.mode`:

| Mode | Behavior |
|---|---|
| Omitted or `null` | Use the precedence above. |
| `structured` | Merge structured overrides with chart defaults; ignore YAML. |
| `yaml` | Use supplied YAML, including `""`; otherwise use chart defaults. Ignore structured overrides. |

Wrapper charts can leave mode unset so their consumers' YAML customizations
continue to take precedence over the wrapper's structured settings.

For structured configuration, specify only your customizations:

```yaml
managerConfig:
  structuredOverrides:
    clientConnection:
      qps: 600
    integrations:
      frameworks: ["batch/job", "pod"]
```

Maps merge recursively, lists and scalars replace, and `null` removes fields
inside `structuredOverrides`. A removed field falls back to Kueue's built-in
default, which can differ from the chart default. A replaced list, such as
`integrations.frameworks`, no longer picks up entries that later chart versions
add to its default. For removals during upgrades, follow
[Removing overrides during upgrades](#removing-overrides-during-upgrades) below.
When structured configuration is selected, absent, null, or empty
`structuredOverrides` uses chart defaults when no saved overrides are reused.
The two inputs are never merged together. Existing certificate-management
defaults still apply when `internalCertManagement` is not set.

The active defaults are defined only in
[templates/manager/_config.tpl](templates/manager/_config.tpl). They stay separate
from saved user values so settings without an override in the effective Helm
values follow the selected chart version's defaults. Reuse flags retain
previously saved overrides, even when omitted from the new values file.

Tools that read the default YAML string directly from `values.yaml` must instead
read the rendered manager ConfigMap. Full YAML configuration remains supported;
existing YAML users do not need to migrate.

##### Migrating to structured overrides

Copy intentional customizations from your YAML into `structuredOverrides`.
The YAML settings are not converted automatically.

To migrate while retaining other saved Helm values, explicitly supply
`managerConfig.mode: structured` along with your overrides:

```yaml
managerConfig:
  mode: structured
  structuredOverrides:
    clientConnection:
      qps: 600
```

```sh
helm upgrade kueue <chart> --namespace kueue-system \
  --reset-then-reuse-values --values values.yaml
```

Use `--reset-then-reuse-values` rather than
`--reuse-values` when moving to a new chart version. `--reuse-values` also keeps
the previous chart version's defaults, which can include its default YAML
configuration and its image tag.

Structured mode ignores retained YAML. Keep the mode in your values file for
subsequent upgrades. To switch back, explicitly set `mode: yaml` and supply the
full YAML configuration; omitting mode from a file does not clear a saved mode
when reusing values.

To drop the old chart's inherited YAML default while reusing values, you can
also set `controllerManagerConfigYaml: null` alongside your structured overrides.
Helm may retain this null in saved release values; subsequent upgrades treat it
as absent. Unlike null, `controllerManagerConfigYaml: ""` still selects an empty
YAML configuration. Removing explicitly saved settings is subject to Helm's
value-merging rules; see [Removing overrides during upgrades](#removing-overrides-during-upgrades).

Alternatively, leave mode unset, remove the `controllerManagerConfigYaml` key,
and use `--reset-values` with a values file containing all customizations you
want to retain, including settings outside `managerConfig`. Setting YAML to
`""` still selects an empty YAML configuration, not structured overrides.
Ensure that a parent chart or another values file does not supply the YAML key.

Without explicit structured mode, any `--reuse-values` upgrade can carry
the old chart's default YAML even if you never supplied it, causing structured
overrides to be ignored. Supply mode in your upgrade values; new wrapper defaults
alone may not take effect with reuse. Mode does not change Helm's handling of
omitted overrides or `null`; see
[Removing overrides during upgrades](#removing-overrides-during-upgrades).
When Kueue is a dependency, nest the settings under its dependency name or alias.
After an install or upgrade of this chart, Helm prints notes that warn when
structured overrides or the YAML configuration are ignored.
When Kueue is a dependency, Helm prints these notes only with
`--render-subchart-notes`.

| Subsequent upgrade options | Behavior |
|---|---|
| `--reuse-values` | Reuse the previous release's Helm values, including its chart defaults, then merge new values. This can retain the old chart's YAML default. Omitted saved settings remain. For removals, follow the instructions below. |
| `--reset-then-reuse-values` | Start from the new chart's defaults, then merge saved settings and new values. This drops an old chart's YAML default, but retains YAML explicitly saved by the user. Omitted saved settings remain. For removals, follow the instructions below. |
| `--reset-values` | Use chart defaults and the supplied values. Include all customizations you want to retain. |
| No reuse or reset flag | Helm retains saved values if no new values are supplied; supplying nonempty new values replaces the saved inputs. |

These flags control Helm values. When structured configuration is selected,
settings without an override in the effective values still follow the target
chart's manager configuration defaults.

Helm rejects unknown keys directly under `managerConfig`. The only allowed keys
are `mode`, `structuredOverrides`, and `controllerManagerConfigYaml`. Each accepts
`null`, meaning absent. Non-null mode must be `yaml` or `structured`. Non-null
configuration inputs must have the correct type even when not selected:
`structuredOverrides` is a map, and `controllerManagerConfigYaml` is a string.
Empty maps and empty YAML strings are valid. Fields inside the selected
configuration are validated by Kueue when it loads the configuration. Run
`helm lint <chart> --values values.yaml` before upgrading and review the rendered
configuration.

When upgrading, remove or correct unknown manager input keys and incorrectly
typed inputs. These values may previously have been ignored.

##### Removing overrides during upgrades

Reuse flags retain saved overrides omitted from your new values file. They can
also discard `null` removal instructions before the chart sees them.

Setting a saved override to `null` has a different effect with each upgrade option:

| Upgrade option | `null` over a saved override |
|---|---|
| `--reuse-values` | No effect: the saved value is still rendered. |
| `--reset-then-reuse-values` | Restores the chart default. |
| `--reset-values` | Removes the field. |

To remove an override or configuration field reliably, use `--reset-values` and
change `structuredOverrides` as follows:

| Intent | Change in `structuredOverrides` |
|---|---|
| Restore the chart default | Omit the override |
| Remove the rendered field | Set it to `null` |

Supply a values file containing **all customizations you want to retain**,
including those outside `managerConfig`, then run:

```sh
helm upgrade kueue <chart> --namespace kueue-system \
  --reset-values --values values.yaml
```

Keep `mode: structured` if you use it; otherwise omit `controllerManagerConfigYaml`.
Resetting values discards saved customizations not included in the file.

#### Chart values

The following table lists the configurable parameters of the kueue chart and their default values.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| certManager.issuerRef | object | `{}` | Override the default self-signed cert-manager issuer reference. When set, the chart skips creating its own Issuer and uses this reference for webhook, metrics, and visibility certificates. The referenced issuer must provide the CA data required by Kueue's cert-manager integration. |
| controllerManager.affinity | object | `{}` | ControllerManager's affinity |
| controllerManager.dnsPolicy | string | `""` | ControllerManager pod's dnsPolicy. Set to ClusterFirstWithHostNet when hostNetwork is enabled. |
| controllerManager.featureGates | list | `[]` | ControllerManager's feature gates |
| controllerManager.hostNetwork | bool | `false` | Run the ControllerManager pod on the host network. Needed where the API server reaches the webhook/visibility endpoints via node IPs rather than pod IPs. |
| controllerManager.imagePullSecrets | list | `[]` | ControllerManager's imagePullSecrets |
| controllerManager.livenessProbe.failureThreshold | int | `3` | ControllerManager's livenessProbe failureThreshold |
| controllerManager.livenessProbe.initialDelaySeconds | int | `15` | ControllerManager's livenessProbe initialDelaySeconds |
| controllerManager.livenessProbe.periodSeconds | int | `20` | ControllerManager's livenessProbe periodSeconds |
| controllerManager.livenessProbe.successThreshold | int | `1` | ControllerManager's livenessProbe successThreshold |
| controllerManager.livenessProbe.timeoutSeconds | int | `1` | ControllerManager's livenessProbe timeoutSeconds |
| controllerManager.manager.containerSecurityContext | object | `{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true}` | ControllerManager's container securityContext |
| controllerManager.manager.image.pullPolicy | string | `"Always"` | ControllerManager's image pullPolicy. This should be set to 'IfNotPresent' for released version |
| controllerManager.manager.image.repository | string | `"us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue"` | ControllerManager's image repository |
| controllerManager.manager.image.tag | string | `"main"` | ControllerManager's image tag |
| controllerManager.manager.logLevel | int | `2` | Zap log level. Higher values increase verbosity. |
| controllerManager.manager.podAnnotations | object | `{}` |  |
| controllerManager.manager.podSecurityContext | object | `{"runAsNonRoot":true,"seccompProfile":{"type":"RuntimeDefault"}}` | ControllerManager's pod securityContext |
| controllerManager.manager.priorityClassName | string | `nil` | ControllerManager's pod priorityClassName |
| controllerManager.manager.resources | object | `{"limits":{"cpu":"2","memory":"512Mi"},"requests":{"cpu":"500m","memory":"512Mi"}}` | ControllerManager's pod resources |
| controllerManager.nodeSelector | object | `{}` | ControllerManager's nodeSelector |
| controllerManager.podDisruptionBudget.enabled | bool | `false` | Enable PodDisruptionBudget |
| controllerManager.podDisruptionBudget.minAvailable | int | `1` | PodDisruptionBudget's minAvailable |
| controllerManager.readinessProbe.failureThreshold | int | `3` | ControllerManager's readinessProbe failureThreshold |
| controllerManager.readinessProbe.initialDelaySeconds | int | `5` | ControllerManager's readinessProbe initialDelaySeconds |
| controllerManager.readinessProbe.periodSeconds | int | `10` | ControllerManager's readinessProbe periodSeconds |
| controllerManager.readinessProbe.successThreshold | int | `1` | ControllerManager's readinessProbe successThreshold |
| controllerManager.readinessProbe.timeoutSeconds | int | `1` | ControllerManager's readinessProbe timeoutSeconds |
| controllerManager.replicas | int | `1` | ControllerManager's replicas count |
| controllerManager.strategy | object | `{}` | ControllerManager Deployment's update strategy. When hostNetwork is enabled the manager's ports bind to the node, so the default RollingUpdate surge cannot schedule a second pod onto an already-occupied node; set maxSurge: 0 to roll in place. |
| controllerManager.tolerations | list | `[]` | ControllerManager's tolerations |
| controllerManager.topologySpreadConstraints | list | `[]` | ControllerManager's topologySpreadConstraints |
| enableAlphaAPIs | bool | `false` | Enable Alpha APIs (e.g. DynamicQuotaOrchestrator, CapacityProvider) |
| enableCertManager | bool | `false` | Enable x509 automated certificate management using cert-manager (cert-manager.io) |
| enableKueueViz | bool | `false` | Enable KueueViz dashboard |
| enableMutatingAdmissionPolicy | bool | `false` | Enable MutatingAdmissionPolicy for clearing nominatedClusterNames on admission or eviction (requires K8s 1.36+ or the admissionregistration.k8s.io/v1 MutatingAdmissionPolicy API) |
| enablePrometheus | bool | `false` | Enable Prometheus |
| enableVisibilityAPF | bool | `false` | Enable API Priority and Fairness configuration for the visibility API |
| enableVisibilityAuthReaderRoleBinding | bool | `true` | Enable the visibility server's auth-reader RoleBinding. It is always created in the kube-system namespace because it binds to the built-in extension-apiserver-authentication-reader Role, which only exists there. Disable when deploying under a GitOps project that cannot target kube-system, then create the RoleBinding out-of-band. |
| fullnameOverride | string | `""` | Override the resource name |
| integrationWebhooks.objectSelector | object | `{}` | objectSelector for the mutating and validating webhooks of the job integrations (every webhook except those for Kueue's own API group and those for Pods). Empty means no selector. |
| kubernetesClusterDomain | string | `"cluster.local"` | Kubernetes cluster's domain |
| kueueViz.backend.auth.mode | string | `"Disabled"` | Authentication mode: "Disabled" or "TokenReview" (Alpha, disabled by default). Use this value instead of setting KUEUEVIZ_AUTH_MODE in kueueViz.backend.env. |
| kueueViz.backend.auth.tokenReviewConfig | object | `{"audiences":"","cacheTTL":"60s","negativeCacheTTL":"5s"}` | TokenReview-specific configuration (only used when mode is "TokenReview") |
| kueueViz.backend.auth.tokenReviewConfig.audiences | string | `""` | Optional comma-separated list of audiences for TokenReview |
| kueueViz.backend.auth.tokenReviewConfig.cacheTTL | string | `"60s"` | TTL for successful authentication cache |
| kueueViz.backend.auth.tokenReviewConfig.negativeCacheTTL | string | `"5s"` | TTL for failed authentication cache (prevents API server abuse) |
| kueueViz.backend.containerSecurityContext | object | `{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true}` | KueueViz backend container securityContext |
| kueueViz.backend.env | list | `[{"name":"KUEUEVIZ_ALLOWED_ORIGINS","value":"https://frontend.kueueviz.local"}]` | Environment variables for KueueViz backend deployment |
| kueueViz.backend.image.pullPolicy | string | `"Always"` | KueueViz dashboard backend image pullPolicy. This should be set to 'IfNotPresent' for released version |
| kueueViz.backend.image.repository | string | `"us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueueviz-backend"` | KueueViz dashboard backend image repository |
| kueueViz.backend.image.tag | string | `"main"` | KueueViz dashboard backend image tag |
| kueueViz.backend.imagePullSecrets | list | `[]` | Sets ImagePullSecrets for KueueViz dashboard backend deployments. This is useful when the images are in a private registry. |
| kueueViz.backend.ingress.annotations | object | `{"nginx.ingress.kubernetes.io/rewrite-target":"/","nginx.ingress.kubernetes.io/ssl-redirect":"true"}` | KueueViz dashboard backend ingress annotations |
| kueueViz.backend.ingress.enabled | bool | `true` | Enable KueueViz dashboard backend ingress |
| kueueViz.backend.ingress.host | string | `"backend.kueueviz.local"` | KueueViz dashboard backend ingress host |
| kueueViz.backend.ingress.ingressClassName | string | `nil` | KueueViz dashboard backend ingress class name |
| kueueViz.backend.ingress.tlsEnabled | string | `nil` | If true, enable KueueViz dashboard backend ingress tls. Defaults to true if tlsSecretName is set. |
| kueueViz.backend.ingress.tlsSecretName | string | `"kueueviz-backend-tls"` | KueueViz dashboard backend ingress tls secret name |
| kueueViz.backend.nodeSelector | object | `{}` | KueueViz backend nodeSelector |
| kueueViz.backend.podSecurityContext | object | `{"runAsNonRoot":true,"seccompProfile":{"type":"RuntimeDefault"}}` | KueueViz backend pod securityContext |
| kueueViz.backend.priorityClassName | string | `nil` | Enable PriorityClass for KueueViz dashboard backend deployments |
| kueueViz.backend.resources | object | `{"limits":{"cpu":"500m","memory":"512Mi"},"requests":{"cpu":"500m","memory":"512Mi"}}` | KueueViz backend pod resources |
| kueueViz.backend.tolerations | list | `[]` | KueueViz backend tolerations |
| kueueViz.frontend.containerSecurityContext | object | `{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true}` | KueueViz frontend container securityContext |
| kueueViz.frontend.env | list | `[]` | Environment variables for KueueViz frontend deployment |
| kueueViz.frontend.image.pullPolicy | string | `"Always"` | KueueViz dashboard frontend image pullPolicy. This should be set to 'IfNotPresent' for released version |
| kueueViz.frontend.image.repository | string | `"us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueueviz-frontend"` | KueueViz dashboard frontend image repository |
| kueueViz.frontend.image.tag | string | `"main"` | KueueViz dashboard frontend image tag |
| kueueViz.frontend.imagePullSecrets | list | `[]` | Sets ImagePullSecrets for KueueViz dashboard frontend deployments. This is useful when the images are in a private registry. |
| kueueViz.frontend.ingress.annotations | object | `{"nginx.ingress.kubernetes.io/rewrite-target":"/","nginx.ingress.kubernetes.io/ssl-redirect":"true"}` | KueueViz dashboard frontend ingress annotations |
| kueueViz.frontend.ingress.enabled | bool | `true` | Enable KueueViz dashboard frontend ingress |
| kueueViz.frontend.ingress.host | string | `"frontend.kueueviz.local"` | KueueViz dashboard frontend ingress host |
| kueueViz.frontend.ingress.ingressClassName | string | `nil` | KueueViz dashboard frontend ingress class name |
| kueueViz.frontend.ingress.tlsEnabled | string | `nil` | If true, enable KueueViz dashboard frontend ingress tls. Defaults to true if tlsSecretName is set. |
| kueueViz.frontend.ingress.tlsSecretName | string | `"kueueviz-frontend-tls"` | KueueViz dashboard frontend ingress tls secret name |
| kueueViz.frontend.nodeSelector | object | `{}` | KueueViz frontend nodeSelector |
| kueueViz.frontend.podSecurityContext | object | `{"runAsNonRoot":true,"runAsUser":1000,"seccompProfile":{"type":"RuntimeDefault"}}` | KueueViz frontend pod securityContext |
| kueueViz.frontend.priorityClassName | string | `nil` | Enable PriorityClass for KueueViz dashboard frontend deployments |
| kueueViz.frontend.resources | object | `{"limits":{"cpu":"500m","memory":"512Mi"},"requests":{"cpu":"500m","memory":"512Mi"}}` | KueueViz frontend pod resources |
| kueueViz.frontend.tolerations | list | `[]` | KueueViz frontend tolerations |
| kueueViz.ingress.annotations | object | `{}` | Path-routed ingress annotations. Do not set `nginx.ingress.kubernetes.io/rewrite-target` here: rewriting the path breaks routing of the backend prefixes. |
| kueueViz.ingress.enabled | bool | `false` | Enable a single path-routed ingress serving the KueueViz dashboard and its backend on one host. While enabled, the per-component `backend.ingress` and `frontend.ingress` objects are not rendered. |
| kueueViz.ingress.host | string | `"kueueviz.local"` | Host serving both the dashboard and the backend |
| kueueViz.ingress.ingressClassName | string | `nil` | Path-routed ingress class name |
| kueueViz.ingress.tlsEnabled | string | `nil` | If true, enable tls on the path-routed ingress. Defaults to true if tlsSecretName is set. |
| kueueViz.ingress.tlsSecretName | string | `""` | Path-routed ingress tls secret name |
| managerConfig | object | `{}` | Manager configuration inputs. Defaults are defined in templates/manager/_config.tpl. |
| metrics.prometheusNamespace | string | `"monitoring"` | Prometheus namespace |
| metrics.serviceMonitor.authorization | object | `{}` | ServiceMonitor's authorization config referencing a Secret in the release namespace (for example, `type: Bearer` and `credentials: {name: ..., key: ...}`). When set, the ServiceMonitor renders `authorization` and omits `bearerTokenFile`. When empty, it keeps the default `bearerTokenFile`. |
| metrics.serviceMonitor.tlsConfig | object | `{}` | ServiceMonitor's tlsConfig. When empty, the chart verifies the metrics certificate issued by cert-manager if `enableCertManager` is true, and skips verification otherwise. When set, it replaces the generated tlsConfig, and `insecureSkipVerify` defaults to true unless set explicitly. |
| metricsService.annotations | object | `{}` | metricsService's annotations |
| metricsService.labels | object | `{}` | metricsService's labels |
| metricsService.ports | list | `[{"name":"https","port":8443,"protocol":"TCP","targetPort":8443}]` | metricsService's ports |
| metricsService.type | string | `"ClusterIP"` | metricsService's type |
| mutatingWebhook.reinvocationPolicy | string | `"Never"` | MutatingWebhookConfiguration's reinvocationPolicy |
| nameOverride | string | `""` | Override the resource name |
| networkPolicy.enabled | bool | `false` | Enable ingress NetworkPolicies for the Kueue components. Requires NetworkPolicy enforcement. ControllerManager policies are skipped when controllerManager.hostNetwork is enabled because enforcement for host-network pods depends on the CNI plugin. |
| networkPolicy.extraIngress | list | `[]` | Additional ingress rules appended to the ControllerManager's NetworkPolicy. Ingress rules are additive, so these permit extra traffic and cannot narrow the built-in rules. |
| webhookService.ipDualStack.enabled | bool | `false` | webhookService's ipDualStack enabled |
| webhookService.ipDualStack.ipFamilies | list | `["IPv6","IPv4"]` | webhookService's ipDualStack ipFamilies |
| webhookService.ipDualStack.ipFamilyPolicy | string | `"PreferDualStack"` | webhookService's ipDualStack ipFamilyPolicy |
| webhookService.ports | list | `[{"port":443,"protocol":"TCP","targetPort":9443}]` | webhookService's ports |
| webhookService.type | string | `"ClusterIP"` | webhookService's type |
