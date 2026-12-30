<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/hero-banner-dark-zh.png">
    <img src="docs/images/hero-banner-light-zh.png" alt="HAMi WebUI 2.0 — 面向 Kubernetes 异构算力卡的可观测界面" width="100%">
  </picture>
</p>

<p align="center">
  面向 <a href="https://github.com/Project-HAMi/HAMi">HAMi</a> 的 Kubernetes 异构算力可观测界面，直观看清切分占用与工作负载拓扑，快速定位调度问题。
</p>

<p align="center">
  <a href="https://github.com/Project-HAMi/HAMi-WebUI/releases/latest"><img src="https://img.shields.io/github/v/release/Project-HAMi/HAMi-WebUI?style=flat-square" alt="Latest Release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/Project-HAMi/HAMi-WebUI?style=flat-square" alt="License"></a>
  <a href="https://www.cncf.io/projects/hami/"><img src="https://img.shields.io/badge/CNCF-Incubating-0086FF?style=flat-square&logo=cncf&logoColor=white" alt="CNCF 孵化项目"></a>
</p>

<p align="center">
  <a href="README.md">English</a> | <strong>简体中文</strong> | <a href="README_JA.md">日本語</a>
</p>

## 快速开始

把本仓库链接发给你的 AI Agent，即可结合 Helm Chart 与安装文档完成部署与配置。

<details>
<summary><strong>手动安装（Helm）</strong></summary>

```bash
helm repo add hami-webui https://project-hami.github.io/HAMi-WebUI && helm repo update

helm install my-hami-webui hami-webui/hami-webui --version '2.x' --namespace kube-system \
  --set externalPrometheus.enabled=true \
  --set-string externalPrometheus.address="http://<prometheus-svc>.<namespace>.svc.cluster.local:9090" \
  --set-string serviceMonitor.additionalLabels.release="<prometheus-release>" \
  --set-string hamiServiceMonitor.additionalLabels.release="<prometheus-release>"

kubectl port-forward service/my-hami-webui 3000:http --namespace=kube-system
```

内置 DCGM Exporter 默认关闭，完整开启步骤（含 Prometheus Operator 的 ServiceMonitor 标签配置）见[启用内置 DCGM Exporter](docs/installation/helm/index.md#enable-bundled-dcgm-exporter-optional)。锁定精确版本、手工抓取或升级见[安装指南](docs/installation/helm/index.md)与 [Chart 1.3 升级到 2.0](docs/installation/helm/index.md#upgrade-from-chart-13-to-20)。

</details>

## 集群概览

容量、分配率、厂商利用率与异常卡一目了然。

<img src="https://github.com/user-attachments/assets/83862a11-d759-42a0-8d09-b290fdab27ef" alt="集群概览与 GPU 使用分布" width="100%">

## 设备切分与占用

统一呈现 HAMi-core 软切分、NVIDIA MIG 硬件实例与昇腾 vNPU / ENPU 占用。

<img src="docs/images/02-split-occupancy-zh.png" alt="HAMi-core 与 MIG 设备切分与占用" width="100%">

## 工作负载与三栏拓扑

按控制器与主流 AI 框架归组，下钻 **工作负载 → Pod → 算力卡** 三栏拓扑。

<img src="docs/images/topology-spotlight-zh.png" alt="工作负载 2.0 三栏拓扑" width="100%">

<img src="https://github.com/user-attachments/assets/e36d170f-16e7-44e2-9a8e-85f6099f3c92" alt="工作负载 2.0 列表与三栏拓扑交互演示" width="100%">

## 调度诊断

按调度阶段呈现 Pending Pod 的调度器反馈并折叠背景节点噪声（[详解](docs/operations/scheduling-diagnostics.md)）。

<img src="https://github.com/user-attachments/assets/1c3480c9-1c14-43a4-99f3-c66553cb2dce" alt="调度诊断抽屉交互演示" width="100%">

<table>
  <tr>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-01-fragmentation-zh.png"><img src="docs/images/05-diag-01-fragmentation-zh.png" alt="多卡碎片化与背景节点折叠" width="100%"></a><br><strong>多卡碎片化与噪声折叠</strong></td>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-02-gpulink-zh.png"><img src="docs/images/05-diag-02-gpulink-zh.png" alt="GPULinkNotFit 互联链路约束" width="100%"></a><br><strong><code>GPULinkNotFit</code> 互联约束</strong></td>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-03-nodelock-zh.png"><img src="docs/images/05-diag-03-nodelock-zh.png" alt="预选节点互斥锁争抢" width="100%"></a><br><strong>预选节点互斥锁争抢</strong></td>
  </tr>
  <tr>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-04-k8s-prefilter-zh.png"><img src="docs/images/05-diag-04-k8s-prefilter-zh.png" alt="K8s 前置拦截（污点与 CPU）" width="100%"></a><br><strong>K8s 前置拦截（污点/CPU）</strong></td>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-05-mig-alloc-zh.png"><img src="docs/images/05-diag-05-mig-alloc-zh.png" alt="动态 MIG 分区分配失败" width="100%"></a><br><strong>动态 MIG 分区分配失败</strong></td>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-06-extender-zh.png"><img src="docs/images/05-diag-06-extender-zh.png" alt="Extender 通信超时异常" width="100%"></a><br><strong>Extender 通信超时异常</strong></td>
  </tr>
</table>

## 关于与环境

依赖组件拓扑、5 家原生监控 + 9 家生态插件状态与一键脱敏报告摘要。

<img src="docs/images/06-about-environment-zh.png" alt="关于与环境发现弹窗" width="100%">

## 厂商支持

支持 **HAMi 2.10 / 2.11**（已基于 `v2.10.0` 与 `v2.11.1` 验证）。完整清单、分配口径与趋势支持边界见[完整厂商能力矩阵](docs/providers/README.md)。

| 厂商 | 切分与清单 | 物理遥测 | 容器遥测 |
| --- | --- | --- | --- |
| **[NVIDIA](docs/providers/nvidia.md)** | HAMi-core、MIG | DCGM | vGPUmonitor、MIG |
| **[华为昇腾 Ascend](docs/providers/ascend.md)** | 整卡、vNPU、HAMi-core、ENPU | npu-exporter | — |
| **[海光 Hygon](docs/providers/hygon.md)** | HCU、DCU | hcu / dcu-exporter | HCU |
| **[寒武纪 MLU](docs/providers/mlu.md)** | 动态 SMLU（整卡 MLU 暂不纳入清单） | mlu-exporter | — |
| **[沐曦 MetaX](docs/providers/metax.md)** | sGPU、原生整卡（单 die C500） | mxExporter | sGPU |

“关于与环境”同时内置 AMD、摩尔线程、天数智芯、燧原、昆仑芯、AWS Neuron、壁仞、瀚博、太初元碁 9 家生态目录，供集群实际存在对应组件时做组件发现。

## 文档、边界与社区

- **只读单集群边界**：不调度或修改资源，不含内置鉴权；外部访问请配鉴权网关，共享多集群 Prometheus 见[共享过滤配置](docs/installation/helm/index.md#query-a-shared-multi-cluster-prometheus)。
- **核心文档**：[安装与 1.3 升级指南](docs/installation/helm/index.md) / [URL 前缀与 iframe 嵌入](docs/installation/embedding.md) / [调度诊断](docs/operations/scheduling-diagnostics.md)
- **社区与贡献**：[HAMi 社区](https://github.com/Project-HAMi/HAMi/blob/master/README_cn.md#社区) / [贡献指南](CONTRIBUTING.md) / [开发指南](docs/contribute/developer-guide.md) / [品牌资产](brand/README.md) / [安全上报](SECURITY.md)
- **许可证**：[Apache-2.0](LICENSE)
