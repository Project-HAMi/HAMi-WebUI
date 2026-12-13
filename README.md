<picture>
  <source media="(prefers-color-scheme: dark)"
    srcset="brand/svg/hami-webui-horizontal-dark.svg">
  <img src="brand/svg/hami-webui-horizontal-light.svg"
    alt="HAMi WebUI" width="320">
</picture>

English | [简体中文](README_ZH.md) | [日本語](README_JA.md)

An open-source, single-cluster observability UI for heterogeneous accelerators managed by [HAMi](https://github.com/Project-HAMi/HAMi)

[![License](https://img.shields.io/github/license/Project-HAMi/HAMi-WebUI)](LICENSE)

HAMi-WebUI visualizes accelerator inventory, allocation state, and available
vendor telemetry across Kubernetes nodes. It provides:

- **Cluster overview:** Review detected accelerator capacity, allocation, and
  available utilization signals.
- **Node inventory:** Inspect accelerator nodes, their devices, and resource
  state.
- **Accelerator visibility:** Inspect per-device allocation and vendor telemetry.
- **Workload visibility:** Group workloads by controller with container details,
  device/node topology drill-downs, pending scheduling diagnostics, and available
  container telemetry.

Current provider integrations include NVIDIA GPUs, Huawei Ascend NPUs listed in HAMi's device configuration,
Hygon DCUs/HCUs, Cambricon MLUs, and MetaX GPUs/sGPUs. Verified against HAMi v2.11.1.

## Provider support matrix

| Provider | Inventory | Reservations | Physical telemetry | Container telemetry | Historical trends |
| --- | --- | --- | --- | --- | --- |
| NVIDIA (`hami-core`) | Yes (node registration) | Memory, compute quota, slots | Yes (DCGM, incl. PodMapper whole-GPU) | Dual-view compute (quota + board SM), memory (`vGPUmonitor`) | Device, node, cluster, container |
| NVIDIA (`mig`) | Yes (node registration + `migProfiles`) | Scheduled MIG placement layout, memory | Yes (DCGM; MIG instance memory fallback) | Instance SM activity, memory (runtime `MIG-...` UUID) | Device/node/cluster memory & usage, container instance activity & memory |
| Huawei Ascend | Yes (`device-config` + node registration) | Whole card, template (`aiCore` exact rationals), HAMi-core, ENPU mode/quota (runtime `:9395/metrics` and `mem-swap` details planned) | Yes (`npu-exporter`) | Not yet integrated in WebUI | Device, node, cluster |
| Hygon HCU / DCU | Yes (node registration; `resourcePrefix` + legacy `dcu`) | Memory, compute, slots | Yes (`hcu-exporter` / `dcu-exporter`) | HCU virtual-device busy & memory (`vhcu_*`/`hcu_*`); DCU not integrated | Device, node, cluster; HCU container |
| Cambricon MLU (dynamic SMLU) | Yes (pure K8s paired `smlu.vcore`/`vmemory` capacity; whole-card `cambricon.com/mlu`-only nodes not inventoried) | Memory, compute, slots | Yes (`mlu-exporter`) | Not yet integrated in WebUI | Device, node, cluster |
| MetaX sGPU | Yes (`metax-tech.com/node-gpu-devices`) | Memory, compute, slots | Yes (`mxExporter`, single-die C500/MXC500 `die_id="0"`) | Virtual-device busy & memory (`mx_sgpu_*`) | Device, node, cluster, container |
| MetaX native GPU | Yes (`metax-tech.com/gpu` capacity) | Whole-card count | Yes (`mxExporter`, single-die C500/MXC500 `die_id="0"`) | Not supported | Device, node, cluster |

Provider details: [NVIDIA](docs/providers/nvidia.md), [Huawei Ascend](docs/providers/ascend.md), [Hygon DCU/HCU](docs/providers/hygon.md).

## Scope and security

HAMi-WebUI is read-only. It does not schedule resources, create or mutate
workloads, change nodes, provide built-in authentication or user RBAC, or
aggregate multiple clusters. Deploy one instance per cluster and protect it
with an authenticated Ingress or proxy unless it is reachable only from a
trusted network.

When a single-cluster HAMi-WebUI connects to a shared or centralized Prometheus
or VictoriaMetrics backend holding multiple clusters, configure
`externalPrometheus.externalLabelMatchers` (and optional Secret-backed
`headers`) in Helm so every telemetry and trend PromQL query is scoped to this
cluster. The one intentional exception is the About scope diagnostic: when no
scoped series are found, About may run a single cached unscoped `count(up)`
check using the same tenant credentials; if upstream targets exist it warns to
verify the configured label matchers (`scope_mismatch`), otherwise it reports
that scope could not be confirmed (`indeterminate`).
HA replica deduplication remains the responsibility of the monitoring query
layer (Thanos, VictoriaMetrics, or Mimir). See the
[Installation guide](docs/installation/helm/index.md).

## Get started

- [Installation guide](docs/installation/helm/index.md)
- [URL prefix and platform embedding](docs/installation/embedding.md)

## Contributing

If you're interested in contributing to HAMi-WebUI:

- Start by reading the [Contributing guide](CONTRIBUTING.md).
- Set up your local environment by following our [Developer guide](docs/contribute/developer-guide.md).
- Find the reusable logo files and usage guidance in [Brand assets](brand/README.md).
- Explore [good first issues](https://github.com/Project-HAMi/HAMi-WebUI/issues?q=is%3Aopen+is%3Aissue+label%3A%22good+first+issue%22).

## Get involved

HAMi-WebUI is discussed in the HAMi community. See the canonical
[HAMi community channels](https://github.com/Project-HAMi/HAMi#community) for
current meetings, Discord, Slack, and the mailing list.

## License

HAMi-WebUI is distributed under [Apache-2.0](LICENSE). For details, see [LICENSE](LICENSE).
