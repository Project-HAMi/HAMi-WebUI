# HAMi-WebUI

![Version: 2.0.0](https://img.shields.io/badge/Version-2.0.0-informational?style=flat-square) ![Type: application](https://img.shields.io/badge/Type-application-informational?style=flat-square) ![AppVersion: 2.0.0](https://img.shields.io/badge/AppVersion-2.0.0-informational?style=flat-square)

## Get Repo Info

```console
helm repo add hami-webui https://project-hami.github.io/HAMi-WebUI
helm repo update
```

_See [helm repo](https://helm.sh/docs/helm/helm_repo/) for command documentation._

## Installing the Chart

Choose a released Chart version first. This README follows the Chart source in
its branch, while the published Helm repository may contain an older release.
Never combine `values.yaml` from `main` with a different Chart version.

```console
helm search repo hami-webui/hami-webui --versions
# Replace X.Y.Z with the version you want to install.
CHART_VERSION="X.Y.Z"
helm show values hami-webui/hami-webui \
  --version "${CHART_VERSION}" > values.yaml
# Review and edit values.yaml for your cluster before installing it.
PROMETHEUS_ADDRESS="http://prometheus.monitoring.svc.cluster.local:9090"
PROMETHEUS_RELEASE="<kube-prometheus-stack-release>"
helm install my-hami-webui hami-webui/hami-webui \
  --version "${CHART_VERSION}" \
  --create-namespace \
  --namespace hami \
  --values values.yaml \
  --set externalPrometheus.enabled=true \
  --set-string externalPrometheus.address="${PROMETHEUS_ADDRESS}" \
  --set-string serviceMonitor.additionalLabels.release="${PROMETHEUS_RELEASE}" \
  --set-string hamiServiceMonitor.additionalLabels.release="${PROMETHEUS_RELEASE}" \
  --set-string dcgm-exporter.serviceMonitor.additionalLabels.release="${PROMETHEUS_RELEASE}"
```

Using `helm show values` and `helm install` with the same explicit version keeps
the configuration schema and the installed templates together. For the selected
release, treat the comments in the retrieved values file as authoritative. The
[configuration guide below](#configuration-guide-for-hami-webui-helm-chart)
describes the Chart version shown at the top of this README.

The command above assumes an existing `kube-prometheus-stack` release whose
default `serviceMonitorSelector` matches `release=<Helm release>` (replace or
adjust the label flags to match your Prometheus Operator selector). The
DCGM label only applies when the bundled exporter is enabled (by default
in 1.3.0, optional in Chart 2). The Prometheus resource must also
select the HAMi-WebUI namespace. See [Prometheus modes](#2-about-prometheus)
before installing into a new cluster or one that uses raw scrape configuration.

Chart 2 deploys one `projecthami/hami-webui` image and one container. When
upgrading from Chart 1.3, create a fresh Chart 2 values file and use
`--reset-values`; do not reuse the nested frontend/backend values. See the
[upgrade and rollback procedure](../../docs/installation/helm/index.md#upgrade-from-chart-13-to-20).

## Uninstalling the Chart

To uninstall the release:

```console
helm uninstall my-hami-webui --namespace hami
```

The command removes all the Kubernetes components associated with the chart and deletes the release.

## Requirements

- Kubernetes 1.19 or newer

| Repository | Name | Version |
|------------|------|---------|
| https://nvidia.github.io/dcgm-exporter/helm-charts | dcgm-exporter | 3.5.0 |
| https://prometheus-community.github.io/helm-charts | kube-prometheus-stack | 62.6.0 |

## Values

| Key | Type | Default                                                                            | Description |
|-----|------|------------------------------------------------------------------------------------|-------------|
| affinity | object | `{}`                                                                               |  |
| ascend.annotationlessPodMode | string | `"unknown"` | How to read Ascend Pods without `huawei.com/vnpu-mode` on `hami-vnpu-core` nodes: `unknown`, `node` (ascend-device-plugin v1.4.1 and later) or `template` (v1.4.0). See the [Ascend guide](../../docs/providers/ascend.md). |
| backend.http.timeout | string | `"60s"` | Timeout applied to each incoming API request context. |
| dcgm-exporter.enabled | bool | `false` | Deploy the bundled NVIDIA `dcgm-exporter` subchart (`3.5.0`). Disabled by default; enable only on NVIDIA clusters without an existing `dcgm-exporter`. |
| dcgm-exporter.nodeSelector.gpu | string | `"on"`                                                                             |  |
| dcgm-exporter.serviceMonitor.additionalLabels.jobRelease | string | `"hami-webui-prometheus"`                                                          |  |
| dcgm-exporter.serviceMonitor.enabled | bool | `true`                                                                             | Create a DCGM ServiceMonitor; disable in raw/manual scrape mode. |
| dcgm-exporter.serviceMonitor.honorLabels | bool | `false`                                                                            |  |
| dcgm-exporter.serviceMonitor.interval | string | `"15s"`                                                                            |  |
| env[0].name | string | `"TZ"` | Default environment variable name for the single application container. Use `frontend.*`, not reserved `HAMI_WEBUI_*` variables, for the public path and iframe policy. |
| env[0].value | string | `"Asia/Shanghai"` | Default timezone value. |
| externalPrometheus.address | string | `""` | Required Prometheus or VictoriaMetrics HTTP API address when external mode is enabled. URL user information is rejected; use the Secret-backed authentication values instead. |
| externalPrometheus.authorization.type | string | `"Bearer"` | HTTP Authorization scheme. `Basic` is rejected; use `basicAuth` for HTTP Basic Authentication. |
| externalPrometheus.authorization.existingSecret | string | `""` | Existing same-namespace Secret containing the Authorization credentials. Mutually exclusive with `basicAuth`. |
| externalPrometheus.authorization.credentialsKey | string | `""` | Data key in the Authorization Secret. Configure together with `existingSecret`. |
| externalPrometheus.basicAuth.existingSecret | string | `""` | Existing same-namespace Secret containing the Basic Authentication username and password. Mutually exclusive with `authorization`. |
| externalPrometheus.basicAuth.usernameKey | string | `""` | Data key in the Basic Authentication Secret containing the username. |
| externalPrometheus.basicAuth.passwordKey | string | `""` | Data key in the Basic Authentication Secret containing the password. |
| externalPrometheus.enabled | bool | `false`                                                                            | Use an existing metrics backend. Exactly one of this value and `kube-prometheus-stack.enabled` must be true. |
| externalPrometheus.timeout | string | `"1m"` | Timeout sent with each upstream PromQL request. |
| externalPrometheus.tls.insecureSkipVerify | bool | `false` | Disable HTTPS certificate verification. Use only as a temporary break-glass setting. |
| externalPrometheus.tls.serverName | string | `""` | Optional certificate name override for the HTTPS endpoint. |
| externalPrometheus.tls.existingSecret | string | `""` | Existing Secret containing private-CA or mTLS files. The Chart never creates this Secret. |
| externalPrometheus.tls.caKey | string | `""` | Secret data key containing the CA certificate. |
| externalPrometheus.tls.certKey | string | `""` | Secret data key containing the client certificate; configure with `keyKey`. |
| externalPrometheus.tls.keyKey | string | `""` | Secret data key containing the client private key; configure with `certKey`. |
| frontend.basePath | string | `"/"` | Public URL prefix served by the official Go Web entry; a non-stripping Ingress Prefix must cover it. |
| frontend.frameAncestors | list or null | `null` | CSP framing allowlist. `null` preserves existing behavior, `[]` blocks framing, and a list allows explicit parents. |
| fullnameOverride | string | `""`                                                                               |  |
| hami.deviceConfig.enabled | bool | `true` | Read HAMi's device configuration for vendor resource keys and Ascend models/templates. Grants read access to that one ConfigMap. |
| hami.deviceConfig.key | string | `"device-config.yaml"` | Data key holding the device configuration. |
| hami.deviceConfig.name | string | `"hami-scheduler-device"` | HAMi device configuration ConfigMap, `<HAMi release>-scheduler-device`. |
| hami.deviceConfig.namespace | string | `"kube-system"` | Namespace where HAMi is installed. |
| hamiServiceMonitor.additionalLabels.jobRelease | string | `"hami-webui-prometheus"`                                                          |  |
| hamiServiceMonitor.enabled | bool | `true`                                                                             | Preferred HAMi device-plugin monitor. Disable only when another selected monitor preserves workload labels with `honorLabels: true`, or in raw/manual mode. |
| hamiServiceMonitor.honorLabels | bool | `true`                                                                            | Keep HAMi's workload namespace/pod/container labels when they collide with Prometheus scrape-target labels. |
| hamiServiceMonitor.interval | string | `"15s"`                                                                            |  |
| hamiServiceMonitor.relabelings | list | `[]`                                                                               |  |
| hamiServiceMonitor.svcNamespace | string | `"kube-system"`                                                                    | Namespace where the HAMi monitor Service is installed. |
| image.digest | string | `"sha256:0b08b43c4a47691e128c0bd2493d1c6f621d1c2ddcf0aa0e93f1b1946f0ddccb"` | Immutable manifest digest; takes precedence over `image.tag` when set. |
| image.pullPolicy | string | `"IfNotPresent"` | Pull policy for the application image. |
| image.repository | string | `"projecthami/hami-webui"` | Unified HAMi-WebUI image repository. |
| image.tag | string | `"v2.0.0"` | Used only when `image.digest` is empty; stable releases pin both fields to the same image. |
| imagePullSecrets | list | `[]` | Image pull secrets used by the WebUI Pod. |
| ingress.annotations | object | `{}`                                                                               |  |
| ingress.className | string | `""`                                                                               |  |
| ingress.enabled | bool | `false`                                                                            |  |
| ingress.hosts[0].host | string | `"chart-example.local"`                                                            |  |
| ingress.hosts[0].paths[0].path | string | `"/"`                                                                              |  |
| ingress.hosts[0].paths[0].pathType | string | `"Prefix"` | Required portable path type for SPA deep links, assets, and browser API routes. |
| ingress.tls | list | `[]`                                                                               |  |
| kube-prometheus-stack.alertmanager.enabled | bool | `false`                                                                            |  |
| kube-prometheus-stack.crds.enabled | bool | `false`                                                                            |  |
| kube-prometheus-stack.defaultRules.create | bool | `false`                                                                            |  |
| kube-prometheus-stack.enabled | bool | `false`                                                                            | Create a dedicated Prometheus through the dependency Chart. Mutually exclusive with `externalPrometheus.enabled`. |
| kube-prometheus-stack.grafana.enabled | bool | `false`                                                                            |  |
| kube-prometheus-stack.kube-state-metrics.prometheus.monitor.additionalLabels.jobRelease | string | `"hami-webui-prometheus"`                                                          | Allow the bundled Prometheus to scrape kube-state-metrics for cluster CPU and memory totals. |
| kube-prometheus-stack.kubernetesServiceMonitors.enabled | bool | `false`                                                                            |  |
| kube-prometheus-stack.nodeExporter.enabled | bool | `false`                                                                            |  |
| kube-prometheus-stack.prometheus.prometheusSpec.serviceMonitorSelector.matchLabels.jobRelease | string | `"hami-webui-prometheus"`                                                          |  |
| kube-prometheus-stack.prometheusOperator.enabled | bool | `false`                                                                            |  |
| metricsExporter.interval | string | `"30s"` | Interval between background metric refreshes. |
| metricsExporter.timeout | string | `"60s"` | Per-phase timeout for resource-snapshot refresh and metrics generation in each background cycle. |
| nameOverride | string | `""`                                                                               |  |
| namespaceOverride | string | `""`                                                                               |  |
| nodeSelector | object | `{}`                                                                               |  |
| podAnnotations | object | `{}`                                                                               |  |
| podSecurityContext | object | `{}`                                                                               |  |
| probes.liveness.enabled | bool | `true` | Probe the public `/health_check` endpoint after startup. |
| probes.liveness.failureThreshold | int | `6` |  |
| probes.liveness.initialDelaySeconds | int | `0` |  |
| probes.liveness.periodSeconds | int | `10` |  |
| probes.liveness.timeoutSeconds | int | `3` |  |
| probes.readiness.enabled | bool | `true` | Probe the public `/health_check` endpoint after startup. |
| probes.readiness.failureThreshold | int | `3` |  |
| probes.readiness.initialDelaySeconds | int | `0` |  |
| probes.readiness.periodSeconds | int | `5` |  |
| probes.readiness.timeoutSeconds | int | `3` |  |
| probes.startup.enabled | bool | `true` | Wait for internal `/readyz` and informer synchronization before other probes begin. |
| probes.startup.failureThreshold | int | `60` | Combined with the five-second period, allows up to five minutes for startup. |
| probes.startup.initialDelaySeconds | int | `0` |  |
| probes.startup.periodSeconds | int | `5` |  |
| probes.startup.timeoutSeconds | int | `3` |  |
| replicaCount | int | `1`                                                                                |  |
| resources.limits.cpu | string | `"250m"` | CPU limit for the single application container. |
| resources.limits.memory | string | `"750Mi"` | Memory limit for the single application container. |
| resources.requests.cpu | string | `"250m"` | CPU request for the single application container. |
| resources.requests.memory | string | `"750Mi"` | Memory request for the single application container. |
| scheduling.resourceNames | list | `[]` | Additional accelerator request keys for pending-workload discovery (additive, up to 64 entries). Default NVIDIA keys and exact keys loaded from `hami.deviceConfig` are always included; custom keys retain raw quantities. **Upgrade note:** a nonempty list no longer replaces the default NVIDIA keys. See the [scheduling diagnostics guide](../../docs/operations/scheduling-diagnostics.md). |
| securityContext.allowPrivilegeEscalation | bool | `false` | Disallow privilege escalation in the `hami-webui` application container. |
| securityContext.capabilities.drop | list | `["ALL"]` | Drop all Linux capabilities from the `hami-webui` application container. |
| securityContext.readOnlyRootFilesystem | bool | `true` | Mount the `hami-webui` application container root filesystem read-only. |
| securityContext.runAsNonRoot | bool | `true` | Require the `hami-webui` application container to run as a non-root user (the image runs as `65532:65532` without pinning `runAsUser`). |
| securityContext.seccompProfile.type | string | `"RuntimeDefault"` | Apply the runtime default seccomp profile to the `hami-webui` application container. |
| service.port | int | `3000` | Public SPA and browser API Service port. The internal metrics Service keeps port 8000 separate. |
| service.type | string | `"ClusterIP"`                                                                      |  |
| serviceAccount.annotations | object | `{}`                                                                               |  |
| serviceAccount.create | bool | `true`                                                                             |  |
| serviceAccount.name | string | `""`                                                                               |  |
| serviceMonitor.additionalLabels.jobRelease | string | `"hami-webui-prometheus"`                                                          |  |
| serviceMonitor.enabled | bool | `true`                                                                             | Create a ServiceMonitor for HAMi-WebUI metrics; requires Prometheus Operator CRDs. |
| serviceMonitor.honorLabels | bool | `false`                                                                            |  |
| serviceMonitor.interval | string | `"15s"`                                                                            |  |
| serviceMonitor.relabelings | list | `[]`                                                                               |  |
| tolerations | list | `[]`                                                                               |  |
| vendorNodeSelectors.Ascend | string | `"ascend=on"` | Node-label selector used for Ascend device discovery. |
| vendorNodeSelectors.DCU | string | `"dcu=on"` | Node-label selector used for DCU device discovery. |
| vendorNodeSelectors.HCU | string | `"hcu=on"` | Node-label selector used for HCU HAMi-mode device discovery. |
| vendorNodeSelectors.MLU | string | `"mlu=on"` | Node-label selector used for MLU device discovery. |
| vendorNodeSelectors.Metax | string | `"metax-tech.com/gpu.installed=true"` | Node-label selector used for Metax device discovery. |
| vendorNodeSelectors.NVIDIA | string | `"gpu=on"` | Node-label selector used for NVIDIA device discovery. |
| workloads.frameworks.jobset | bool | `false` | Grant `get` on `jobset.x-k8s.io` `jobsets` (requested by the WebUI client as `PartialObjectMetadata`) when `workloads.ownerLookup` is enabled. |
| workloads.frameworks.ray | bool | `false` | Grant `get` on `ray.io` `rayclusters` (requested by the WebUI client as `PartialObjectMetadata`) when `workloads.ownerLookup` is enabled. |
| workloads.ownerLookup | bool | `true` | Grant `get` (never `list` or `watch`) on `apps` (`replicasets`, `deployments`, `statefulsets`) and `batch` (`jobs`) so the WebUI client can request `PartialObjectMetadata` for controller-level workload grouping. |

## Configuration Guide for HAMi-WebUI Helm Chart

For a non-root URL path and whole-application iframe embedding, see the
[embedding guide](https://github.com/Project-HAMi/HAMi-WebUI/blob/main/docs/installation/embedding.md).
The official Go Web entry requires the Ingress to preserve the configured
`frontend.basePath`. The Chart rejects an Ingress Prefix that cannot route that
path and rejects generic `env` entries that bypass the dedicated frontend
values.

### 1. About `dcgm-exporter`

The bundled `dcgm-exporter` subchart (`3.5.0`) is **disabled by default** so
clusters that already run `dcgm-exporter` (for example, managed by the NVIDIA
GPU Operator), non-NVIDIA clusters, and raw-scrape installations do not deploy a
conflicting collector.

If your NVIDIA cluster does not already run a `dcgm-exporter`, enable the
bundled subchart explicitly:

```yaml
dcgm-exporter:
  enabled: true
```

On NVIDIA MIG clusters that also need whole-card parent temperature and power
sensors, keep `dcgm-exporter.enabled: false` and deploy an external
`dcgm-exporter` `4.10.0+`.

Verify that the selected Prometheus scrapes exactly one `dcgm-exporter` target
per GPU with `{__name__=~"DCGM_FI_DEV_GPU_UTIL(_RATIO)?"}` (or
`{__name__=~"DCGM_FI_DEV_FB_USED(_BYTES)?",GPU_I_ID!=""}` on pure-MIG nodes),
which matches both legacy (`3.x` through `4.8.4`) and `4.9.0+` default metric
names. If an external `dcgm-exporter` `4.8.3` or `4.8.4` installation uses a
custom collector CSV, select `DCGM_FI_DEV_GPU_UTIL` rather than
`DCGM_FI_DEV_GPU_UTIL_RATIO`, because those two versions map the `_RATIO` name
to the legacy percentage field instead of a `0`–`1` ratio.


### 2. About `Prometheus`

HAMi-WebUI does not guess a Prometheus release name or namespace. Select exactly
one mode; rendering fails when neither or both are enabled.

For the recommended existing-Prometheus path, provide its real HTTP API address:

```yaml
externalPrometheus:
  enabled: true
  address: "<your-prometheus-address>"
```

For a self-contained evaluation cluster, enable the dependency together with
its Operator and CRDs:

```yaml
kube-prometheus-stack:
  enabled: true
  crds:
    enabled: true
  prometheusOperator:
    enabled: true
```

The external path requires a running Prometheus Operator and matching
ServiceMonitor label/namespace selectors. The self-contained path creates
cluster-scoped resources. Raw scraping, reuse of an existing Operator, HTTPS
trust and authentication, duplicate-target prevention, and verification queries are documented in
the [installation guide](../../docs/installation/helm/index.md#select-a-prometheus-ownership-mode).

### 3. About `ClusterRole` (`hami-webui-reader`) and `workloads.*` Permissions

The Chart creates a cluster-scoped `ClusterRole` named `hami-webui-reader` and a
cluster-scoped `ClusterRoleBinding` targeting the release `ServiceAccount` in
the release namespace:

- Core discovery grants `get`, `list`, and `watch` on `nodes` and `pods`, plus
  `list` on `events`.
- When `workloads.ownerLookup` is `true` (default), `hami-webui-reader` grants
  `get` (never `list` or `watch`) on `apps` (`replicasets`, `deployments`,
  `statefulsets`) and `batch` (`jobs`); the WebUI client requests
  `PartialObjectMetadata` (`metadata-only` projection) so Pods are grouped under
  their root controller. Set `workloads.ownerLookup=false` to omit these rules.
- Framework CR lookups are disabled by default. Set `workloads.frameworks.ray=true`
  to grant `get` on `ray.io` `rayclusters`, or `workloads.frameworks.jobset=true`
  to grant `get` on `jobset.x-k8s.io` `jobsets` (both requested as
  `PartialObjectMetadata`; requires `workloads.ownerLookup=true`).
