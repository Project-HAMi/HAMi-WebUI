# MetaX GPU and sGPU

HAMi-WebUI supports both MetaX **sGPU** shared devices and **native whole-card**
GPUs, pairing Kubernetes registration and capacity data with physical and sGPU
container telemetry from `mxExporter`.

## Node selection

Configure the selector that matches your MetaX node labels:

```yaml
vendorNodeSelectors:
  Metax: metax-tech.com/gpu.installed=true
```

Direct backend configuration uses the same key under `node_selectors`. Override
it when your cluster uses different labels.

## Inventory and allocations

WebUI supports two MetaX inventory paths on matching nodes:

| Contract | MetaX sGPU (`mode: sgpu`) | Native whole-card (`mode: whole`) |
| --- | --- | --- |
| Node discovery | `metax-tech.com/node-gpu-devices` JSON annotation (`uuid`, `model`, `totalDevCount`, `totalCompute`, `totalVRam`, `numa`, `healthy`) | `Node.status.capacity["metax-tech.com/gpu"]` (or configured count key in `device-config.yaml`) |
| Device identity | Registered hardware `uuid` | Synthetic slot ID `<node>-metax-<index>` (`1` slot, `100%` compute share) |
| Model metadata | Registered `model`; placeholder values `"sgpu"` and `"native"` are left unset so verified `mxExporter` telemetry can populate `modelName` | Populated from verified `mxExporter` `modelName` |
| Memory capacity | `totalVRam` (MiB) from node annotation | Unknown until verified telemetry arrives; HAMi's `65536 MiB` scheduler placeholder is not used |
| Pod allocations | `hami.io/metax-sgpu-devices-allocated` (`metax-tech.com/sgpu`, `metax-tech.com/vcore`, `metax-tech.com/vmemory`) | `hami.io/metax-gpu-devices-allocated` (`metax-tech.com/gpu`); placeholder `65536 MiB` allocation memory is isolated as unknown |

## Physical telemetry (`mxExporter`)

WebUI queries `mxExporter` for physical card state, utilization, and VRAM:

| Metric | Required labels | Value consumed by WebUI |
| --- | --- | --- |
| `mx_gpu_state` | `Hostname`, `uuid`, `deviceId`, `modelName`, `die_id="0"` | Card health (`1` online, `0` offline) and slot-to-UUID binding |
| `mx_gpu_usage` | `Hostname`, `uuid`, `deviceId`, `modelName`, `die_id="0"` | Physical utilization percent |
| `mx_memory_used`, `mx_memory_total` | `Hostname`, `uuid`, `deviceId`, `modelName`, `die_id="0"`, `type="vram"` | Physical VRAM in KiB, converted to bytes/MiB |

Key physical telemetry boundaries:

- **Node label matching**: `Hostname` must match the Kubernetes node name (and
  if `exported_Hostname` is present, it must agree).
- **Single-die C500 / MXC500 scope**: Physical utilization and VRAM promotion
  require a single-die `C500` or `MXC500` card (`die_id="0"`). If any metric
  family in the same scrape reports another die (`die_id != "0"`) for the same
  card UUID, WebUI marks physical telemetry ambiguous rather than promoting one
  die as whole-card usage.
- **Non-C500 native boards**: For native whole-card nodes with non-C500 models,
  WebUI still surfaces verified `modelName`, `uuid`, `driver_version`, and
  single-die health (`die_id="0"`), while leaving utilization and VRAM
  unavailable.
- **Offline cards (`mx_gpu_state == 0`)**: Health and hardware metadata are
  preserved, while utilization and VRAM remain unavailable.

## Container telemetry (sGPU only)

For `Metax-SGPU` allocations, WebUI queries container-scoped `mxExporter`
metrics joined with `mx_gpu_state` on `(Hostname, deviceId)`:

| Metric | Required labels | Value consumed by WebUI |
| --- | --- | --- |
| `mx_sgpu_usage` | `Hostname`, `deviceId`, `exported_namespace`, `exported_pod`, `exported_container` | Virtual-device busy percent (capped at `100%`), exported directly with `basis="virtual_device_busy"` |
| `mx_sgpu_used_memory` | Same workload identity | Used memory in KiB, converted to bytes/MiB |

WebUI matches `exported_namespace`, `exported_pod`, and `exported_container`,
which are the label names Prometheus attaches when scraping workload labels
without `honor_labels: true`. WebUI bounds container samples to the Pod's
`PodScheduled` transition time: samples at or after that Unix second are
accepted, while earlier samples are ignored.

Container-level telemetry is not supported for native whole-card `Metax-GPU`
allocations.

## Historical trends

- **sGPU cards**: Identified by hardware UUID and tracked across cluster, node,
  device, and container trends.
- **Native whole-card slots**: Because synthetic slot IDs (`<node>-metax-<index>`)
  repeat across node recreations, device trends do not fall back to legacy
  `node_uid`-less series. Trend queries filter by node incarnation only when
  `node_uid` is provided; without `node_uid`, results can include series from
  recreated nodes that reused the same slot ID, so API callers should pass
  `node_uid`.
