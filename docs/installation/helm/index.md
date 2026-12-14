# Deploy HAMi-WebUI using Helm Charts

This topic includes instructions for installing and running HAMi-WebUI on Kubernetes using Helm Charts.

The examples below use `kubectl port-forward` for local access. Configure
`~/.kube/config` so `kubectl` and Helm can reach the target cluster.

[Helm](https://helm.sh/) is an open-source command line tool used for managing Kubernetes applications. It is a graduate project in the [CNCF Landscape](https://www.cncf.io/projects/helm/).

The HAMi-WebUI community publishes a Helm chart for Kubernetes. Report problems
in the [HAMi-WebUI repository](https://github.com/Project-HAMi/HAMi-WebUI/issues).

> This page follows the Chart source in the current Git branch. The published
> Helm repository may contain an older release. Always select a Chart version
> explicitly and use the values packaged with that same version;
> `values.yaml` from `main` is not compatible with every released Chart.

## Prerequisites

To install HAMi-WebUI using Helm, ensure you meet these requirements:

1. `kubectl` on your localhost.

2. [HAMi](https://github.com/Project-HAMi/HAMi#documentation) (see version
   compatibility below). WebUI reads HAMi's device configuration ConfigMap for
   vendor resource keys and Ascend models/templates, and queries Prometheus for
   metrics scraped from HAMi's device-plugin monitor Service. If HAMi is not the
   `hami` release in `kube-system`, set both `hami.deviceConfig` (`name` and
   `namespace`) and `hamiServiceMonitor.svcNamespace`; see the
   [Ascend guide](../../providers/ascend.md).

3. External mode requires a reachable Prometheus-compatible HTTP API
   (Prometheus > 2.8.0 or VictoriaMetrics). Using the Chart's `ServiceMonitor`
   resources also requires a running Prometheus Operator and its CRD; the raw
   scrape path documented below does not. Self-contained mode provisions the
   API, Operator, and CRDs together.

4. Kubernetes >= 1.19 and Helm > 3.0. The Kubernetes minimum matches the
   bundled monitoring dependencies and guarantees the stable Ingress
   `pathType: Prefix` contract.

### Version compatibility

> _**Important**_: HAMi-WebUI v1.2.0+ uses the HAMi 2.9.0 metrics schema (renamed metrics/labels). If you upgrade HAMi-WebUI without upgrading HAMi, dashboards may break.

| HAMi-WebUI version | Supported HAMi version | Metrics schema | Notes |
| --- | --- | --- | --- |
| <= v1.1.0 | >= 2.4.0, < 2.9.0 | old labels: `deviceuuid`, `devicetype`, `podnamespace`, `podname`, `ctrname` | For existing HAMi deployments before the metrics rename |
| >= v1.2.0, < v2.0.0 | >= 2.9.0 | new labels: `device_uuid`, `device_type`, `namespace`, `pod`, `container` | Required after the HAMi 2.9.0 metrics rename |
| v2.0.0 | 2.10.x, 2.11.x (verified with v2.11.1) | schema-2 `hami_webui_*` + HAMi 2.9.0+ labels | Metrics labels follow HAMi 2.9.0+, while About recognizes 2.10.x and 2.11.x; adds scoped shared-monitoring, pure-K8s MLU/MetaX inventory, MIG layouts, dual-view NVIDIA compute, and Ascend ENPU |

## Install HAMi-WebUI using Helm

### Deploy the HAMi-WebUI Helm charts

To set up the HAMi-WebUI Helm repository so that you download the correct HAMi-WebUI Helm charts on your machine, complete the following steps:

1. To add the HAMi-WebUI repository, use the following command syntax:

   ```bash
   helm repo add hami-webui https://project-hami.github.io/HAMi-WebUI
   helm repo update
   helm search repo hami-webui/hami-webui --versions
   ```

2. Select the release you want to install, set its version, and retrieve the
   defaults from that exact package:

   ```bash
   # Replace X.Y.Z with a version listed by helm search.
   CHART_VERSION="X.Y.Z"
   helm show values hami-webui/hami-webui \
     --version "${CHART_VERSION}" > values.yaml
   ```

   Review and edit `values.yaml` for your cluster, then install the same version:

   ```bash
   : "${CHART_VERSION:?Set CHART_VERSION to the version used to generate values.yaml}"
   PROMETHEUS_ADDRESS="http://<prometheus-service>.<namespace>.svc.cluster.local:9090"
   PROMETHEUS_RELEASE="<kube-prometheus-stack-release>"
   helm install my-hami-webui hami-webui/hami-webui \
     --version "${CHART_VERSION}" \
     --namespace kube-system \
     --values values.yaml \
     --set externalPrometheus.enabled=true \
     --set-string externalPrometheus.address="${PROMETHEUS_ADDRESS}" \
     --set-string serviceMonitor.additionalLabels.release="${PROMETHEUS_RELEASE}" \
     --set-string hamiServiceMonitor.additionalLabels.release="${PROMETHEUS_RELEASE}" \
     --set-string dcgm-exporter.serviceMonitor.additionalLabels.release="${PROMETHEUS_RELEASE}"
   ```

   Replace both placeholders. This example uses an existing
   kube-prometheus-stack release whose default selector is
   `release=<Helm release>`. If your Prometheus uses another selector, apply its
   labels to the enabled ServiceMonitors instead. Its
   `serviceMonitorNamespaceSelector` must include the HAMi-WebUI namespace.
   The label does not enable `dcgm-exporter`. Chart 2 disables it by default,
   while 1.3.0 enables it. Set `--set dcgm-exporter.enabled=true` only if you
   need the bundled exporter. Use `false` if another exporter already runs.
   Do not copy the `main` values file into an older Chart release.

3. Verify both the workload and the scrape contract:

   ```bash
   kubectl get pods -n kube-system | grep webui
   kubectl get servicemonitor -n kube-system \
     -l app.kubernetes.io/instance=my-hami-webui
   ```

   A successful Chart 2 installation has one Ready HAMi-WebUI Pod;
   every HAMi-WebUI Pod contains one application container. When the bundled
   dcgm-exporter is enabled, its DaemonSet schedules Pods on nodes matching its
   node selector. Pod readiness does not prove that an external Prometheus has
   selected or scraped these ServiceMonitors; use the query checks in
   [Prometheus scrape configuration](#prometheus-scrape-configuration).

### Open HAMi-WebUI

Forward the primary Service to your workstation:

```bash
kubectl port-forward service/my-hami-webui 3000:http --namespace=kube-system
```

For more information, see Kubernetes
[Use Port Forwarding to Access Applications in a Cluster](https://kubernetes.io/docs/tasks/access-application-cluster/port-forward-access-application-cluster/).

Open `http://localhost:3000/` in a browser. If `frontend.basePath` is
configured, append that normalized path instead; the `helm install` and
`helm get notes` output prints the exact URL.

The HAMi-WebUI resource overview appears.

### Upgrade from Chart 1.3 to 2.0

Chart 2 replaces the Chart 1.x frontend/backend image pair with one application
image and one container. This is an intentional major-version boundary: do not
pass a Chart 1.x values file to Chart 2 and do not use `--reuse-values`.

First save the effective values, rendered manifest, and revision used by the
current release (use `-a` so Chart 1.x defaults such as `dcgm-exporter.enabled: true`
are visible):

```bash
helm get values my-hami-webui --namespace kube-system -a --output yaml > values-v1-backup.yaml
helm get manifest my-hami-webui --namespace kube-system > manifest-v1-backup.yaml
helm history my-hami-webui --namespace kube-system
```

Create a new `values-v2.yaml` from the Chart 2 defaults, then copy only the
settings you still need. Chart 2 disables the bundled DCGM exporter by default.
If your Chart 1.x release relied on its DaemonSet, enable it in the existing
`dcgm-exporter` section of `values-v2.yaml` before upgrading with `--reset-values`:

```yaml
dcgm-exporter:
  enabled: true
```

Carry over its `nodeSelector` and `serviceMonitor` labels. If you scrape without
the Operator, also set `enabled: false` under the exporter's `serviceMonitor`
section. Leave the exporter disabled if another deployment provides it.

Chart 2 also supports
external Prometheus authentication and TLS settings, ServiceMonitor labels,
Ingress, scheduling, security contexts, `frontend.basePath`, and
`frontend.frameAncestors`; copy only settings that are actually present in your
deployment.

Do not copy these Chart 1.x settings:

- `image.frontend` or `image.backend`; configure the flat `image` value;
- `resources.frontend` or `resources.backend`; choose one `resources` budget;
- `env.frontend` or `env.backend`; use the single `env` list;
- container-specific probes; use the top-level `probes` settings; or
- `frontend.proxyTimeout`, `backend.grpc`, or `service.legacyBackendPort`, which
  no longer apply to the in-process API and single-container Service topology.

HAMi-WebUI 2.0 also removes legacy dual-port and duplicate API prefixes:

- External callers must target `/api/v1/*` (or `<frontend.basePath>api/v1/*`)
  on port `3000`. The legacy `/api/vgpu/v1/*`, unprefixed `/v1/*`, and `/q/`
  OpenAPI/Swagger routes, as well as the standalone `cmd/server` binary, are
  removed in 2.0.
- Port `8000` serves only `/readyz` and `/metrics` for probes and Prometheus
  scraping; business API endpoints are no longer exposed on `:8000`.
- All `hami_*` Prometheus metric names and labels (aside from the
  `hami_device_hardware_health` -> `hami_device_last_xid_error_code` rename
  below), `/readyz`, `/health_check`, `frontend.basePath`,
  `frontend.frameAncestors`, and `/admin/vgpu/*` SPA route redirects remain
  preserved.

Chart 2 also renames the NVIDIA device metric
`hami_device_hardware_health` to `hami_device_last_xid_error_code`. The value
is the raw DCGM XID diagnostic code (`DCGM_FI_DEV_XID_ERRORS` on legacy
collectors or `DCGM_FI_DEV_XID_ERROR` on `4.9.0+`): `0` means that no XID
error was reported, non-zero values are diagnostic codes rather than a health
status, and unavailable telemetry leaves the series absent. Dashboards that
must query retained Chart 1.3 history can temporarily use:

```promql
hami_device_last_xid_error_code or hami_device_hardware_health
```

After Chart 2.0.0 is published, upgrade with Helm defaults reset so removed
values cannot leak from release history:

```bash
helm upgrade my-hami-webui hami-webui/hami-webui \
  --namespace kube-system \
  --version 2.0.0 \
  --reset-values \
  --values values-v2.yaml \
  --wait
```

Chart 2 rejects known Chart 1.x value shapes instead of silently ignoring them.
If rollback is needed, restore the complete previous Helm revision—not an old
frontend or backend image inside the Chart 2 Pod:

```bash
helm rollback my-hami-webui <CHART-1-REVISION> \
  --namespace kube-system \
  --wait
```

That rollback restores the Chart 1.3 templates, values, and two-image runtime
together. Use `--reset-values` again when moving forward to Chart 2.

### Select a Prometheus ownership mode

Chart 2 requires exactly one Prometheus mode. Helm rejects an installation when
neither mode is configured, when both are enabled, or when external mode has no
absolute HTTP(S) address. This prevents a healthy-looking Pod from querying a
guessed Service that the Chart never created.

The recommended production path is an independently managed Prometheus and
Prometheus Operator. Enable `externalPrometheus` as shown in the installation
command, then make the Operator's Prometheus resource select the enabled
ServiceMonitors and their namespaces. Keep this Chart's `hamiServiceMonitor`
enabled and leave the HAMi Chart's `prometheus.enabled=false` default: this
monitor sets `honorLabels: true`. Disable it only when another selected monitor
owns the same endpoint and is confirmed to preserve those workload labels.

For a self-contained evaluation cluster with no existing Prometheus or
Operator, use:

```yaml
externalPrometheus:
  enabled: false
kube-prometheus-stack:
  enabled: true
  crds:
    enabled: true
  prometheusOperator:
    enabled: true
```

This mode installs cluster-scoped CRDs and an Operator as part of the WebUI
release. Helm does not upgrade or delete CRDs as ordinary release resources, so
manage the monitoring stack as a separate release for long-lived production
clusters.

If a compatible Operator and CRDs already exist but a separate Prometheus
instance is desired, enable only `kube-prometheus-stack.enabled`; the Chart's
defaults deliberately leave that dependency's CRDs and Operator disabled. The
existing Operator must watch the HAMi-WebUI namespace.

### Authenticate to an external Prometheus

Use an existing Kubernetes Secret in the HAMi-WebUI namespace. The Chart does
not accept inline credentials and does not copy Secret values, names, or data
keys into its ConfigMap or Pod environment. It mounts only the selected keys at
fixed file paths. The examples read credentials from local files so their values
do not become command-line arguments or shell history.

For a bearer token or another HTTP Authorization scheme, create the Secret and
select its data key:

```bash
kubectl create secret generic hami-webui-prometheus-auth \
  --namespace kube-system \
  --from-file=token=/secure/path/prometheus-token
```

```yaml
externalPrometheus:
  enabled: true
  address: "https://prometheus.example.com"
  authorization:
    type: Bearer
    existingSecret: hami-webui-prometheus-auth
    credentialsKey: token
```

For HTTP Basic Authentication, use one Secret containing both fields:

```bash
kubectl create secret generic hami-webui-prometheus-basic-auth \
  --namespace kube-system \
  --from-file=username=/secure/path/prometheus-username \
  --from-file=password=/secure/path/prometheus-password
```

```yaml
externalPrometheus:
  enabled: true
  address: "https://prometheus.example.com"
  basicAuth:
    existingSecret: hami-webui-prometheus-basic-auth
    usernameKey: username
    passwordKey: password
```

`authorization` and `basicAuth` are mutually exclusive. The Chart rejects
credentials embedded in `externalPrometheus.address` such as
`https://user:password@prometheus.example.com`; URL credentials are readily
exposed by configuration output and logs. Basic Authentication and bearer
tokens should use HTTPS unless transport security is provided elsewhere.
Authenticated redirects are followed only when the scheme, host and effective
port remain the same; cross-origin redirects fail before a request is sent to
the new origin.

The Prometheus client reads these files for every request. After Kubernetes
propagates a Secret update to the mounted volume, new requests use the
rotated credentials without restarting the Pod. The Chart deliberately mounts
the directory rather than using `subPath`, because a `subPath` mount does not
receive automated Secret updates.

The direct server configuration field `prometheus.auth` remains available for
pre-2.0 compatibility but is deprecated. New direct configurations should use
`prometheus.authorization.credentials_file` or
`prometheus.basic_auth.username_file` and `password_file`; these modes are
mutually exclusive with the legacy field.

### HTTPS external Prometheus

HAMi-WebUI verifies HTTPS certificates with the container's system trust store
by default. No TLS values are required for a publicly trusted endpoint.

For a private CA, create a Secret in the HAMi-WebUI namespace and reference its
data key:

```bash
kubectl create secret generic hami-webui-prometheus-tls \
  --namespace kube-system \
  --from-file=ca.crt=/path/to/prometheus-ca.crt
```

```yaml
externalPrometheus:
  enabled: true
  address: "https://prometheus.example.com"
  tls:
    existingSecret: hami-webui-prometheus-tls
    caKey: ca.crt
```

When Prometheus requires mutual TLS, add the client certificate and key to the
same Secret and configure `certKey` and `keyKey` together. `serverName` is
available when certificate verification must use a name different from the URL
host. Secret contents are mounted only into the HAMi-WebUI application
container; they are not copied into the rendered ConfigMap.

`insecureSkipVerify: true` remains available only as an explicit temporary
escape hatch. It disables certificate-chain and host-name verification and
should not replace configuring the correct CA.

HAMi-WebUI 2.0.0 enables certificate verification by default; earlier versions
silently skipped it for every HTTPS Prometheus endpoint. Before upgrading an
installation that relies on an untrusted self-signed certificate, configure its
CA as shown above or explicitly opt into the temporary insecure setting.

### Query a shared multi-cluster Prometheus

Leave `externalPrometheus.externalLabelMatchers` and `externalPrometheus.headers`
at their empty defaults (`{}`) when the configured Prometheus or VictoriaMetrics
instance scrapes only this cluster.

Configure these settings when a single-cluster HAMi-WebUI queries a shared
central monitoring endpoint (such as Thanos Querier, Grafana Mimir,
VictoriaMetrics Cluster, or a federated/remote-write Prometheus) that aggregates
metrics from multiple clusters or tenants:

- **`externalLabelMatchers`**: exact-equality cluster-level label matchers
  automatically injected into every telemetry, `up` probe, workload, sensor,
  and trend PromQL selector issued by HAMi-WebUI. Use only cluster-level
  external labels injected by the cluster's scraper (for example Prometheus
  `external_labels` or `vmagent -remoteWrite.label`). Do not put workload or
  host labels such as `namespace`, `pod`, or `node` here, because they filter
  out `up` and exporter-level series that do not carry those labels. Only exact
  equality (`=`) is applied; empty values and `__*` internal label names are
  rejected at startup. The only intentional unscoped query is the cached About
  scope self-check below.
- **`headers`**: optional custom HTTP headers required by a multi-tenant query
  gateway (for example `X-Scope-OrgID` for Grafana Mimir or Cortex). Each header
  references an existing Secret and key in the HAMi-WebUI namespace. The Chart
  mounts each value as a read-only file without `subPath` so Secret rotation
  takes effect on subsequent requests without copying values into the ConfigMap
  or Pod environment.

First create a Secret if the endpoint requires custom headers:

```bash
kubectl create secret generic monitoring-query-identity \
  --namespace kube-system \
  --from-file=tenant=/secure/path/mimir-tenant-id
```

Then configure the cluster label scope and headers in `values.yaml`:

```yaml
externalPrometheus:
  enabled: true
  address: "https://monitoring-query.example.com/prometheus"
  externalLabelMatchers:
    env: prod
    k8s_cluster: sh-01
  headers:
    X-Scope-OrgID:
      existingSecret: monitoring-query-identity
      key: tenant
```

High-availability scraper deduplication (for example removing duplicate `replica`
or `prometheus_replica` series) must be handled by the monitoring query layer
(such as Thanos `--query.replica-label`, VictoriaMetrics
`-dedup.minScrapeInterval`, or Mimir HA Tracker). For VictoriaMetrics,
`-dedup.minScrapeInterval` deduplicates only series with identical label sets,
so HA scrapers must emit identical labels for the same target (including
omitting or dropping per-scraper `replica` / `prometheus_replica` labels before
ingestion). HAMi-WebUI intentionally does not guess replica deduplication in
PromQL and drops ambiguous duplicate producer series rather than double-counting
them.

For integrity-sensitive telemetry and uniqueness checks, HAMi-WebUI also
conservatively degrades readings when the upstream backend signals an
incomplete response (non-empty `warnings` from Prometheus/Thanos or top-level
`"isPartial": true` from VictoriaMetrics Cluster), without tripping the
availability circuit breaker or emitting false zeroes. Standard Prometheus
`"infos"` annotations do not trigger degradation. On VictoriaMetrics Cluster or
Thanos Querier, prefer disabling partial responses on the query frontend when
strict completeness is required (for example VictoriaMetrics
`-search.denyPartialResponse` or Thanos `partial_response=false`).

After installation, open the About dialog in HAMi-WebUI to verify the query
scope:

- When `externalLabelMatchers` or `headers` is set, HAMi-WebUI skips the
  single-instance `/api/v1/targets` check and reports that target discovery was
  skipped for a shared monitoring endpoint.
- HAMi-WebUI runs a lightweight scalar scope self-check against the configured
  matchers. When no scoped series are found, About may issue a single cached
  unscoped `count(up)` check using the same tenant headers: if upstream targets
  exist, About warns to verify the configured label matchers (for example
  `prod_a` instead of `prod-a`); otherwise it reports that scope could not be
  confirmed. Business telemetry and trend readings always stay scoped.

### Prometheus scrape configuration

ServiceMonitor objects are discovery requests, not proof of collection. The
running Prometheus resource must select their labels through
`serviceMonitorSelector` and must select the HAMi-WebUI namespace through
`serviceMonitorNamespaceSelector`. A common kube-prometheus-stack installation
selects `release=<its Helm release>`; the first-install command above applies
that label to the WebUI and HAMi ServiceMonitors. If you enable the bundled
DCGM exporter, apply the same label to its ServiceMonitor as shown above.

HAMi's vgpu-monitor exposes workload identity as `namespace`, `pod`, and
`container`. When Prometheus adds scrape-target labels with the same names and
source labels are not honored, it renames the workload labels to `exported_*`.
HAMi-WebUI's queries then return no series, and workload utilization is displayed
as unavailable (`--`) rather than a valid reading.

The included ServiceMonitor sets `hamiServiceMonitor.honorLabels: true` and
targets `hamiServiceMonitor.svcNamespace` (default `kube-system`). If HAMi is
installed in another namespace, set `hamiServiceMonitor.svcNamespace` to that
namespace so the ServiceMonitor discovers HAMi's device-plugin monitor Service.
If an external Prometheus discovers this ServiceMonitor, no additional scrape
job is needed. For a separately managed scrape, set `honorLabels: true` on its
ServiceMonitor or use the equivalent raw Prometheus setting:

```yaml
scrape_configs:
  - job_name: hami-device-plugin-monitor
    honor_labels: true
    # ...
```

The CPU, memory, and container-limit queries also depend on kube-state-metrics
object labels: `node`, `namespace`, `pod`, `container`, and `uid`. Preserve
these labels as exported by kube-state-metrics. When scrape-target labels can
collide, set `honorLabels: true` on its ServiceMonitor as well. The bundled
kube-prometheus-stack does this by default.

`Prometheus.spec.overrideHonorLabels: true` forces
`honorLabels` off for every ServiceMonitor, including both monitors above.

If the same Prometheus selects both this Chart's monitor and HAMi's built-in
device-plugin ServiceMonitor, the endpoint is scraped twice. The HAMi monitor
does not currently set `honorLabels: true`, so prefer this Chart's monitor and
leave HAMi's `prometheus.enabled=false`. Use another owner only after confirming
that its monitor preserves the workload labels, and select exactly one.

For a Prometheus installation without the Operator, keep external mode enabled
and turn off the Operator custom resources (the bundled `dcgm-exporter` subchart
is already disabled by default). To opt in without a ServiceMonitor, add
`--set dcgm-exporter.enabled=true --set dcgm-exporter.serviceMonitor.enabled=false`
to the install command:

```yaml
externalPrometheus:
  enabled: true
  address: "http://<prometheus-address>:9090"
serviceMonitor:
  enabled: false
hamiServiceMonitor:
  enabled: false
```

The manually managed scrape configuration must collect all of these targets:

- the generated `my-hami-webui-backend` Service on port `8000`, path `/metrics`;
- HAMi's device-plugin monitor Service on `monitorport`, path `/metrics`, with
  `honor_labels: true`;
- kube-state-metrics for Kubernetes allocatable CPU/memory and container
  limits. Preserve its `node`, `namespace`, `pod`, `container`, and `uid`
  workload labels; when scrape-target labels can collide, set
  `honor_labels: true`;
- every vendor exporter or monitor used by the enabled hardware providers. The
  consumed metric families include `DCGM_*` for NVIDIA, `npu_*` for Ascend,
  `dcu_*`/`vdcu_*` for legacy DCU, `hcu_*`/`vhcu_*` for HCU, `mlu_*` for MLU,
  and `mx_*` for MetaX. See the [Hygon DCU/HCU contract](../../providers/hygon.md)
  for HCU HAMi-mode registration and exporter label requirements.

For MetaX C500, WebUI reads sGPU physical cards registered in
`metax-tech.com/node-gpu-devices` as well as native MetaX deployments that
advertise `metax-tech.com/gpu` node capacity (pairing native cards with
`mxExporter` board telemetry when available).

Preserve mxExporter's native `Hostname`, `uuid`, `deviceId`, `modelName` and
`die_id` labels on `mx_gpu_state`, `mx_gpu_usage` and the `type="vram"` samples
of `mx_memory_used` and `mx_memory_total`. Keep all dies in the scrape. The
overview accepts single-die C500 cards reporting `die_id="0"` and excludes XTT
system memory and sGPU quotas. Exporter configurations that omit `die_id`
cannot establish a whole-card reading and produce an identity conflict.

Service names and discovery labels depend on the releases already installed in
the cluster, so the Chart cannot safely write this external configuration. Raw
scraping is therefore an advanced, user-managed path.

After installation, query the selected Prometheus rather than relying only on
Pod readiness. At minimum verify:

```promql
hami_vgpu_count or hami_core_size
kube_node_status_allocatable
```

Then query a metric that matches the installed hardware:

| Hardware | Example query |
| --- | --- |
| NVIDIA (HAMi-core / whole-GPU) | `{__name__=~"DCGM_FI_DEV_GPU_UTIL(_RATIO)?"}` |
| NVIDIA (MIG) | `{__name__=~"DCGM_FI_DEV_FB_USED(_BYTES)?",GPU_I_ID!=""}` |
| Ascend | `npu_chip_info_utilization` |
| DCU | `dcu_utilizationrate` |
| HCU | `hcu_utilizationrate` |
| MLU | `mlu_utilization` |
| MetaX | `mx_gpu_usage` |

For NVIDIA whole-GPU or HAMi-core nodes, `{__name__=~"DCGM_FI_DEV_GPU_UTIL(_RATIO)?"}`
is a presence check matching both legacy DCGM collectors (`3.x` through `4.8.4`,
which emit `DCGM_FI_DEV_GPU_UTIL`) and `4.9.0+` defaults
(`DCGM_FI_DEV_GPU_UTIL_RATIO`). On **pure-MIG** nodes, NVIDIA DCGM does not emit
parent-card `DCGM_FI_DEV_GPU_UTIL(_RATIO)?`: verify `up` for the DCGM target plus
`{__name__=~"DCGM_FI_DEV_FB_USED(_BYTES)?",GPU_I_ID!=""}` (for MIG instance memory),
and optionally `{__name__=~"DCGM_FI_PROF_GR_ENGINE_(ACTIVE|UTIL_RATIO)",GPU_I_ID!=""}`
when external DCGM profiling is enabled for MIG container utilization and
slice-weighted whole-card MIG utilization.

#### Enable bundled DCGM exporter (optional)

The bundled `dcgm-exporter` subchart stays on `3.5.0` for broad baseline
compatibility and is **disabled by default** (`dcgm-exporter.enabled=false`). If
the cluster already runs an NVIDIA GPU Operator `dcgm-exporter`, leave the
bundled subchart disabled and reuse that exporter rather than installing a
second collector. On NVIDIA clusters without an existing `dcgm-exporter`, enable
the bundled subchart with `--set dcgm-exporter.enabled=true` and match your
Prometheus Operator's ServiceMonitor selector (for example
`--set-string dcgm-exporter.serviceMonitor.additionalLabels.release="${PROMETHEUS_RELEASE}"`
on kube-prometheus-stack, then confirm the target is scraped). On MIG clusters
that also want whole-card parent temperature and power sensors alongside MIG
metrics, leave `dcgm-exporter.enabled=false`, deploy a standalone external
`dcgm-exporter` `4.10.0+`, and verify that the selected Prometheus scrapes that
target. If a **custom** counter CSV is configured on `dcgm-exporter` `4.8.3` or
`4.8.4`, select `DCGM_FI_DEV_GPU_UTIL` instead of `DCGM_FI_DEV_GPU_UTIL_RATIO`:
those two releases map the `_RATIO` name to the legacy percentage field, so a
ratio-based decoder cannot distinguish `1%` from `100%`.

For HAMi-core NVIDIA workloads, also query `hami_container_device_utilization_ratio`
while a workload is active (for MIG workloads, container compute utilization comes
from DCGM profiling above rather than `hami_container_device_utilization_ratio`).
This is NVIDIA container telemetry, not a cross-vendor installation check. Missing
applicable series means the address, selector, namespace selector, scrape
ownership, or vendor exporter is still incomplete.

### Single-container service boundary

Chart 2 runs the SPA, browser API, metrics collector, and Kubernetes providers
in one Go process and one container. The process keeps two listeners:

- port `3000` is exposed by the primary Service and is the supported browser
  entry for the SPA and `/api/v1/*`;
- port `8000` is exposed only through the generated internal `*-backend`
  ClusterIP Service and serves strictly `/readyz` and `/metrics`.

Port `8000` does not serve application API or Swagger routes in 2.0. The
primary Service never exposes port `8000`, and Chart 2 removes
`service.legacyBackendPort`.

For local diagnostics against `/metrics` or `/readyz`, forward the internal
Service instead of changing the primary Service type:

```bash
kubectl port-forward service/my-hami-webui-backend 8000:8000 --namespace=kube-system
```

ClusterIP controls discovery and exposure through the primary Service; it does
not by itself authorize callers inside the cluster.

The included ServiceMonitor selects only the internal Service and preserves the
existing Prometheus `job` label through an explicit Service label. The generated
`service` target label is the generated internal Service name. Update custom
rules that match `service` before upgrading.

Custom ServiceMonitors that still select the primary Service—whether by
`component: hami-webui` or only the common name and instance labels—and port
`metrics` must move to `component: backend` and port `backend-http`; otherwise
they no longer find a target in Chart 2.

### Resource sizing

HAMi-WebUI strips bulky unused Pod and Node metadata in its shared informer
caches and publishes immutable indexed snapshots for lock-free lookups. Treat
these `resources` tiers as starting points based on total watched Pods across
all namespaces and tune from observed peak CPU and memory:

| Cluster size | Watched Pods (cluster-wide) | Starting `resources` |
| --- | --- | --- |
| Small (default) | `< 1,000` Pods | requests: `cpu: 250m`, `memory: 750Mi`; limits: `cpu: 500m`, `memory: 750Mi` |
| Medium | `1,000 - 5,000` Pods | `cpu: 500m`, `memory: 1Gi` |
| Large | `5,000 - 10,000` Pods | `cpu: 1000m`, `memory: 2Gi` |

On clusters with hundreds of distinct GPU controllers (for example, hundreds of
independent Deployments or Jobs), controller-owner resolution issues on-demand
metadata `GET` requests when the owner cache is cold or expires. If that adds
unwanted API server load or slow initial `/workloads` responses, set
`workloads.ownerLookup=false` to group Pods by their immediate owner reference
without additional Kubernetes API lookups.

### Serve from a URL prefix or embed in a platform

To host HAMi-WebUI below a path such as `/hami/` or embed the whole application
in an internal portal, configure the runtime base path and an explicit framing
policy. See [Serve and embed HAMi-WebUI under a URL prefix](../embedding.md).

## Troubleshooting

This section includes troubleshooting tips you might find helpful when deploying HAMi-WebUI on Kubernetes via Helm.

### Collect logs

It is important to view the HAMi-WebUI server logs while troubleshooting any issues.

To check the HAMi-WebUI logs, run the following command:

```bash
kubectl logs --namespace=kube-system deployment/my-hami-webui
```

For more information about accessing Kubernetes application logs, refer to [Pods](https://kubernetes.io/docs/reference/kubectl/cheatsheet/#interacting-with-running-pods) and [Deployments](https://kubernetes.io/docs/reference/kubectl/cheatsheet/#interacting-with-deployments-and-services).

### Workloads return HTTP 503 (`POD_SOURCE_UNAVAILABLE`)

The `/api/v1/workloads` group list and `/api/v1/workloads/{uid}` detail endpoints fail closed with HTTP `503` (error reason `POD_SOURCE_UNAVAILABLE`) whenever the shared Kubernetes Pod informer experiences an explicit LIST or WATCH failure (reported in the error message detail as `list_*`, `watch_*`, or `watch_deadline_exceeded`) so stale cached allocations are not shown as current. Routine `410 Gone` / `Expired` relists and clean watch stream EOFs continue returning HTTP `200`. After connectivity recovers, requests continue to return HTTP `503` with reason `POD_SOURCE_UNAVAILABLE` (message detail `consumer_pending`) until the local informer index catches up to the completed relist and watch stream.

Check Kubernetes API server reachability, RBAC permissions (`list` and `watch` on `pods`), and HAMi-WebUI server logs. Recovery is automatic once LIST and WATCH succeed and the local index catches up; restart the `hami-webui` Deployment only as a last resort if a proxy or network interruption leaves the watch permanently wedged.


## Uninstall the HAMi-WebUI deployment

To uninstall the HAMi-WebUI deployment, run the command:

`helm uninstall <RELEASE-NAME> --namespace <NAMESPACE-NAME>`

```bash
helm uninstall my-hami-webui --namespace kube-system
```

This deletes the objects managed by that Helm release. It does not delete the
namespace.
