# Accelerator Provider Support Matrix

HAMi-WebUI is a single-cluster, read-only observability UI for heterogeneous
accelerators managed by [HAMi](https://github.com/Project-HAMi/HAMi) (verified
against HAMi `v2.11.1`).

| Provider | Inventory | Reservations | Physical telemetry | Container telemetry | Historical trends |
| --- | --- | --- | --- | --- | --- |
| NVIDIA (`hami-core`) | Yes (node registration) | Memory, compute quota, slots | Yes (DCGM, incl. PodMapper whole-GPU) | Dual-view compute (quota + board SM), memory (`vGPUmonitor`) | Device, node, cluster, container |
| NVIDIA (`mig`) | Yes (node registration) | Scheduled MIG placement layout, memory, exact slice share (when `migProfiles` corroborate the full hardware compute slice denominator) | DCGM (card details can show instance memory separately) | Instance graphics/compute engine activity (external DCGM profiling), memory (`vGPUmonitor` via runtime `MIG-...` UUID) | Device/node/cluster usage (memory requires whole-card samples), container instance activity & memory |
| Huawei Ascend | Yes (`device-config` + node registration) | Whole card, template (`aiCore` exact rationals), HAMi-core, ENPU mode/quota (runtime `:9395/metrics` and `mem-swap` details planned) | Yes (`npu-exporter`) | Not yet integrated in WebUI | Device, node, cluster |
| Hygon HCU / DCU | Yes (node registration; `resourcePrefix` + legacy `dcu`) | Memory, compute, slots | Yes (`hcu-exporter` / `dcu-exporter`) | HCU virtual-device busy & memory (`vhcu_*`/`hcu_*`); DCU not integrated | Device, node, cluster; HCU container |
| Cambricon MLU (dynamic SMLU) | Yes (pure K8s paired `smlu.vcore`/`vmemory` capacity; whole-card `cambricon.com/mlu`-only nodes not inventoried) | Memory, compute, slots | Yes (`mlu-exporter`) | Not yet integrated in WebUI | Device, node, cluster |
| MetaX sGPU | Yes (`metax-tech.com/node-gpu-devices`) | Memory, compute, slots | Yes (`mxExporter`, single-die C500/MXC500 `die_id="0"`) | Virtual-device busy & memory (`mx_sgpu_*`) | Device, node, cluster, container |
| MetaX native GPU | Yes (`metax-tech.com/gpu` capacity) | Whole-card count | Yes (`mxExporter`, single-die C500/MXC500 `die_id="0"`) | Not supported | Device, node, cluster |

## Provider Guides

- [NVIDIA GPUs](nvidia.md)
- [Huawei Ascend NPUs](ascend.md)
- [Hygon DCU / HCU](hygon.md)
- [Cambricon MLU](mlu.md)
- [MetaX GPU and sGPU](metax.md)

For Prometheus scrape configuration, vendor exporter verification queries, and
shared-monitoring scope settings, see the
[Helm installation guide](../installation/helm/index.md).
