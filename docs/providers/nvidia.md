# NVIDIA GPU

HAMi-WebUI reads NVIDIA GPUs from the registration HAMi's device plugin writes
on each node, `hami.io/node-nvidia-register`, and their allocations from the
Pod annotations HAMi's scheduler writes.

## Split modes

A GPU is registered in one operating mode, and the accelerator pages show it.

| Registered mode | Shown as | How HAMi divides the GPU |
| --- | --- | --- |
| `hami-core` | HAMi-core mode | Workloads share the GPU with memory and compute quotas |
| `mig` | MIG | Workloads get MIG instances of fixed profiles and placements |
| `mps` | HAMi-core mode | The plugin registers the mode, but through HAMi v2.10 only `mig` changes how it allocates, so these GPUs run HAMi-core |
| none | HAMi-core mode | Registrations older than device modes |

## Allocations

Each allocated GPU is reported as HAMi-core, MIG or unknown. WebUI names a mode
only when HAMi's records agree on it:

- **MIG**: the scheduler reserved the instance in `hami.io/vgpu-mig-allocations`
  for that container slot and GPU, and the GPU is registered in MIG mode or its
  node's registration cannot be read. The reservation names the profile and its
  placement. Allocations recorded before HAMi v2.10 carry the template and slot
  in the device UUID (`GPU-…[1-2]`); they show as MIG without a profile.
- **HAMi-core**: the GPU is registered in HAMi-core mode and holds no MIG
  reservation, or its node's registration cannot be read and the Pod asked for
  HAMi-core or mps in `nvidia.com/vgpu-mode`.
- **Unknown**: anything else, such as a MIG GPU without its reservation, a
  reservation for another GPU, a GPU missing from its node's registration, an
  unreadable registration with nothing else naming the mode, or a reservation
  annotation that HAMi's own decoder would reject. Memory and compute still
  come from the allocation.

## Split layout

The accelerator and workload pages draw how a GPU is divided right now. A MIG
GPU is drawn in the placement space its plugin registered in `migProfiles`: a
dashed slice can still take an instance of some profile, a hatched one fits
none, and the summary lists how many instances of each profile would still fit
if only that profile were placed. When registered `migProfiles` or at least one
known placement is available but another allocation lacks a usable placement
(such as one recorded before HAMi v2.10 or one whose record is unusable), WebUI
keeps the known placements visible, notes the unplaced occupancy, and hides
remaining fit estimates rather than guessing. Only when neither `migProfiles`
nor any placement is available does the GPU fall back to drawing by memory. A
HAMi-core GPU shows its memory and compute quotas, since nothing is carved out.

The layout is built from the workload list, so it has that list's limits:

- at most 100 containers per device are drawn;
- allocations of init containers are not listed;
- HAMi v2.10.0 records the container slot of an allocation incorrectly when a
  Pod has init or sidecar containers that request no GPU
  ([HAMi#2723](https://github.com/Project-HAMi/HAMi/pull/2723), fixed after
  that release). WebUI remaps container slot indices when the Pod's allocation
  and MIG reservation annotations agree; otherwise such allocations can appear
  under another container.

## Physical and container telemetry

- **DCGM physical attribution:** WebUI reads physical GPU utilization, memory,
  temperature, power, and XID error codes from DCGM exporter. Standard
  Kubernetes PodMapper whole-GPU series (`pod`/`namespace`/`container` labels
  attached to a physical GPU reading) are accepted when no unlabelled physical
  copy exists and all copies agree on target, timestamp, and value; virtual-GPU
  rows (`vgpu`, `pod_uid`) and conflicting multi-target series are rejected.
  When physical readings are unavailable due to an exporter outage (`up = 0`),
  stale samples, ambiguity, or query errors, card detail displays the concrete
  reason instead of a silent `--`.
- **MIG compute slice allocation:** When a MIG GPU's registered `migProfiles`
  corroborate its full hardware compute slice denominator (for example 7 slices
  on A100/H100), WebUI computes exact slice fractions (`n/D`) for each verified
  reservation across cluster overview, nodes, cards, workloads, and historical
  trends without rounding intermediate percentages. MIG cards without verified
  profiles stay excluded from compute allocation ratios.
- **Dynamic MIG telemetry:** For dynamic MIG reservations, WebUI reads
  container memory (`hami_vgpu_memory_used_bytes`) from `vGPUmonitor` by each
  runtime `MIG-...` UUID recorded in `hami.io/vgpu-mig-allocations`, and derives
  MIG container utilization plus slice-weighted whole-card MIG compute
  utilization (`sum(sliceCount_i * gr_active_i) / totalSlices`) from external
  DCGM profiling (`DCGM_FI_PROF_GR_ENGINE_ACTIVE` or
  `DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO`) across DCGM `3.x` and `4.x`. Container
  utilization requires unique instance ownership and sample timestamps after the
  running container's start time; whole-card weighted utilization additionally
  verifies single-CI-per-GI coverage against the same-target `FB_USED` witness
  set and active bound Pods so partial drops never under-report. On MIG clusters
  that also want whole-card temperature and power sensors alongside MIG metrics,
  use an external `dcgm-exporter` `4.10.0+` (`dcgm-exporter.enabled=false`).
- **Container compute dual-view:** For HAMi-core containers with a confirmed
  positive compute quota, WebUI displays both **Quota Utilization**
  (`100 * activity / quota`, uncapped so elastic borrowing above the quota is
  visible against a 100% reference line) and **Board SM Activity** (raw
  container process SM activity on the physical card scale, averaged per card
  on multi-GPU allocations). Unlimited (`gpucores=0`) containers default to
  Board SM Activity without fabricating a quota denominator. Historical trends
  pair observations per timestamp against the container's allocated device set
  so partial or unregistered cards never produce inflated averages.
