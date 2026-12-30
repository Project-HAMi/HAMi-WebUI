<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/hero-banner-dark.png">
    <img src="docs/images/hero-banner-light.png" alt="HAMi WebUI 2.0 — Heterogeneous Accelerator Observability for Kubernetes" width="100%">
  </picture>
</p>

<p align="center">
  Heterogeneous accelerator observability UI for <a href="https://github.com/Project-HAMi/HAMi">HAMi</a> on Kubernetes.
</p>

<p align="center">
  <a href="https://github.com/Project-HAMi/HAMi-WebUI/releases/latest"><img src="https://img.shields.io/github/v/release/Project-HAMi/HAMi-WebUI?style=flat-square" alt="Latest Release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/Project-HAMi/HAMi-WebUI?style=flat-square" alt="License"></a>
  <a href="https://www.cncf.io/projects/hami/"><img src="https://img.shields.io/badge/CNCF-Incubating-0086FF?style=flat-square&logo=cncf&logoColor=white" alt="CNCF Incubating"></a>
</p>

<p align="center">
  <strong>English</strong> | <a href="README_ZH.md">简体中文</a> | <a href="README_JA.md">日本語</a>
</p>

## Quick Start

Give this repository URL to your AI coding agent to install and configure HAMi-WebUI from the Helm chart and docs.

<details>
<summary><strong>Manual installation (Helm)</strong></summary>

```bash
helm repo add hami-webui https://project-hami.github.io/HAMi-WebUI && helm repo update

helm install my-hami-webui hami-webui/hami-webui --version '2.x' --namespace kube-system \
  --set externalPrometheus.enabled=true \
  --set-string externalPrometheus.address="http://<prometheus-svc>.<namespace>.svc.cluster.local:9090" \
  --set-string serviceMonitor.additionalLabels.release="<prometheus-release>" \
  --set-string hamiServiceMonitor.additionalLabels.release="<prometheus-release>"

kubectl port-forward service/my-hami-webui 3000:http --namespace=kube-system
```

The bundled DCGM Exporter is disabled by default; see [Enable bundled DCGM exporter](docs/installation/helm/index.md#enable-bundled-dcgm-exporter-optional) for the full opt-in flags (including Prometheus Operator ServiceMonitor labels). For version pinning, raw scrape, or upgrades, see the [Installation Guide](docs/installation/helm/index.md) and [Chart 1.3 to 2.0 Upgrade](docs/installation/helm/index.md#upgrade-from-chart-13-to-20).

</details>

## Overview

Cluster capacity, allocation, vendor-reported utilization, and card health at a glance.

<img src="https://github.com/user-attachments/assets/e937a423-0abd-4861-bf60-4df06f48a38f" alt="Cluster Overview and GPU Usage Distribution" width="100%">

## Device Split & Occupancy

Unified occupancy across HAMi-core soft-slicing, NVIDIA MIG hardware slices, and Ascend vNPU / ENPU modes.

<img src="docs/images/02-split-occupancy-en.png" alt="Device Split and Occupancy across HAMi-core and MIG" width="100%">

## Workloads & Topology

Controller and AI framework grouping with interactive **Workload → Pods → Accelerators** drill-down.

<img src="docs/images/topology-spotlight-en.png" alt="Workloads 2.0 Three-Column Topology" width="100%">

<img src="https://github.com/user-attachments/assets/f6157659-7c16-49bf-af92-c8e23d5ce341" alt="Workloads 2.0 List and Three-Column Topology Walkthrough" width="100%">

## Scheduling Diagnostics

Stage-aware scheduler feedback for Pending Pods with background noise folding ([Guide](docs/operations/scheduling-diagnostics.md)).

<img src="https://github.com/user-attachments/assets/fdc92ddb-d274-411e-9bc5-c4157230af8a" alt="Scheduling Diagnostics Drawer Walkthrough" width="100%">

<table>
  <tr>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-01-fragmentation-en.png"><img src="docs/images/05-diag-01-fragmentation-en.png" alt="Multi-GPU fragmentation and noise folding" width="100%"></a><br><strong>Fragmentation &amp; noise folding</strong></td>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-02-gpulink-en.png"><img src="docs/images/05-diag-02-gpulink-en.png" alt="GPULinkNotFit interconnect constraints" width="100%"></a><br><strong><code>GPULinkNotFit</code> topology</strong></td>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-03-nodelock-en.png"><img src="docs/images/05-diag-03-nodelock-en.png" alt="Preselected node mutex lock contention" width="100%"></a><br><strong>Node mutex lock contention</strong></td>
  </tr>
  <tr>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-04-k8s-prefilter-en.png"><img src="docs/images/05-diag-04-k8s-prefilter-en.png" alt="Kubernetes pre-filter taints and CPU" width="100%"></a><br><strong>K8s pre-filter (taints / CPU)</strong></td>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-05-mig-alloc-en.png"><img src="docs/images/05-diag-05-mig-alloc-en.png" alt="Dynamic MIG partition failure" width="100%"></a><br><strong>Dynamic MIG allocation failure</strong></td>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-06-extender-en.png"><img src="docs/images/05-diag-06-extender-en.png" alt="HAMi Extender timeout fault" width="100%"></a><br><strong>HAMi Extender timeout</strong></td>
  </tr>
</table>

## About & Environment

Live dependency versions, 5 native providers + 9 ecosystem catalog entries, and one-click sanitized issue summaries.

<img src="docs/images/06-about-environment-en.png" alt="About and Environment Discovery Dialog" width="100%">

## Providers

Supported with **HAMi 2.10 / 2.11** (verified with `v2.10.0` and `v2.11.1`). See the full [Provider Support Matrix](docs/providers/README.md) for inventory, reservation, and trend boundaries.

| Provider | Sharing & Inventory | Physical Telemetry | Container Telemetry |
| --- | --- | --- | --- |
| **[NVIDIA](docs/providers/nvidia.md)** | HAMi-core, MIG | DCGM | vGPUmonitor, MIG |
| **[Huawei Ascend](docs/providers/ascend.md)** | Whole card, vNPU, HAMi-core, ENPU | npu-exporter | — |
| **[Hygon](docs/providers/hygon.md)** | HCU, DCU | hcu / dcu-exporter | HCU |
| **[Cambricon MLU](docs/providers/mlu.md)** | Dynamic SMLU (whole-card MLU not inventoried) | mlu-exporter | — |
| **[MetaX](docs/providers/metax.md)** | sGPU, native whole card (single-die C500) | mxExporter | sGPU |

About & Environment also includes a 9-vendor HAMi ecosystem catalog (AMD, Moore Threads, Iluvatar, Enflame, Kunlunxin, AWS Neuron, Biren, Vastai, Tecorigin) for component discovery when present in the cluster.

## Docs, Scope & Community

- **Scope:** Read-only single-cluster UI with no built-in authentication. Protect external access with an authenticated Ingress or proxy; for shared multi-cluster Prometheus, see [Shared Prometheus Filtering](docs/installation/helm/index.md#query-a-shared-multi-cluster-prometheus).
- **Guides:** [Installation & Upgrade](docs/installation/helm/index.md) / [URL Prefix & Embedding](docs/installation/embedding.md) / [Scheduling Diagnostics](docs/operations/scheduling-diagnostics.md)
- **Community:** [HAMi Community](https://github.com/Project-HAMi/HAMi#community) / [Contributing](CONTRIBUTING.md) / [Developer Guide](docs/contribute/developer-guide.md) / [Brand Assets](brand/README.md) / [Security](SECURITY.md)
- **License:** [Apache-2.0](LICENSE)
