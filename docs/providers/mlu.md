# Cambricon MLU

HAMi-WebUI discovers Cambricon MLU nodes running in **dynamic SMLU** mode from
Kubernetes node capacity and pairs those slots with physical telemetry from
`mlu-exporter`. Whole-card `cambricon.com/mlu`-only nodes are not inventoried.

## Node selection

Configure the selector that matches your MLU node labels:

```yaml
vendorNodeSelectors:
  MLU: mlu=on
```

Direct backend configuration uses the same key under `node_selectors`. Override
it when your cluster labels MLU nodes differently.

## Inventory and allocations

Dynamic SMLU nodes expose paired compute and memory capacity on `Node.status.capacity`
rather than a node registration annotation:

| Contract | Source | Notes |
| --- | --- | --- |
| Capacity keys | `cambricon.com/<prefix>.smlu.vcore` and `cambricon.com/<prefix>.smlu.vmemory` (or explicit keys in HAMi `device-config.yaml`) | Both keys must be positive integers; during fallback prefix scanning (when `device-config.yaml` does not supply Cambricon core and memory keys), multiple active prefixes on one node are rejected as ambiguous |
| Card count | `vcore / 100` | Must be an exact multiple of `100`. When `cambricon.com/real-mlu-counts` is present, it must match `vcore / 100` |
| Memory per card | `(vmemory × 256 MiB) / cards` | Populated when exact; each card exposes `100` slots and `100%` compute share in `smlu` mode |
| Device identity | `<node>-cambricon-mlu-<index>` | Synthetic slot ID derived from node name and card index (`0`-based) |
| Pod allocations | `hami.io/cambricon-mlu-devices-allocated` | Uses the configured count resource from `device-config.yaml` when loaded |

When HAMi's `device-config.yaml` ConfigMap (`hami.deviceConfig`) is loaded,
WebUI uses its configured Cambricon count, core, and memory resource names.
Nodes discovered only via fallback prefix scanning while `device-config.yaml`
is loaded are marked **Not configured**.

## Physical telemetry (`mlu-exporter`)

WebUI queries `mlu-exporter` metrics for board-level health, utilization,
memory, temperature, and power:

| Metric | Required labels | Value consumed by WebUI |
| --- | --- | --- |
| `mlu_health` | `node`, `mlu`, `vf=""` | Board health (`1` healthy, `0` unhealthy) |
| `mlu_utilization` | `node`, `mlu`, `vf=""`, `uuid` | Physical board utilization percent |
| `mlu_memory_used`, `mlu_memory_total` | `node`, `mlu`, `vf=""` | Physical memory in bytes |
| `mlu_temperature` | `node`, `mlu`, `vf=""` | Board temperature in degrees Celsius |
| `mlu_power_usage` | `node`, `mlu`, `vf=""`, `uuid` | Board power draw in watts |

Key telemetry boundaries:

- **Board-only filtering**: Samples must carry `node` matching the Kubernetes
  node name and `mlu` matching the slot index. Instance-level samples
  (non-empty `vf`, `mim_instance_id`, `mim_instance_name`, `smlu_instance_id`,
  or `type` containing `.smlu.`) are skipped for physical card metrics.
- **UUID confirmation for VF-capable metrics**: Because scrape relabeling can
  strip `vf` or `type`, WebUI requires `mlu_utilization` and `mlu_power_usage`
  to match a board `uuid` confirmed by at least one board-only metric
  (`mlu_health`, `mlu_memory_used`, `mlu_memory_total`, or `mlu_temperature`).
- **Hardware metadata enrichment**: Unambiguous `model`, `uuid`, `driver`, and
  `sn` labels from live board samples populate card metadata. A hardware `uuid`
  is rejected if another live slot on the same node claims the same UUID.

## Known boundaries

- **No whole-card inventory**: Nodes exposing only `cambricon.com/mlu` without
  paired SMLU capacity keys are not inventoried.
- **No container telemetry**: Per-container compute and memory telemetry is not
  yet integrated in WebUI.
- **Node-scoped trends**: Because synthetic slot IDs repeat if a node is
  recreated with the same name, device-level historical trends do not fall back
  to legacy `node_uid`-less series. Trend queries filter by node incarnation
  only when `node_uid` is provided; without `node_uid`, results can include
  series from recreated nodes that reused the same slot ID, so API callers
  should pass `node_uid`.
