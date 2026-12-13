<picture>
  <source media="(prefers-color-scheme: dark)"
    srcset="brand/svg/hami-webui-horizontal-dark.svg">
  <img src="brand/svg/hami-webui-horizontal-light.svg"
    alt="HAMi WebUI" width="320">
</picture>

[English](README.md) | 简体中文 | [日本語](README_JA.md)

面向 [HAMi](https://github.com/Project-HAMi/HAMi) 管理的异构加速器的开源单集群可观测界面

[![License](https://img.shields.io/github/license/Project-HAMi/HAMi-WebUI)](LICENSE)

HAMi-WebUI 用于查看 Kubernetes 节点上的加速器清单、分配状态，以及各厂商当前可提供的监控数据。主要包括：

- **集群概览：** 查看已识别加速器的容量、分配情况和可获取的使用率指标。
- **节点清单：** 查看加速器节点、设备及其资源状态。
- **加速器可见性：** 查看每个设备的分配情况和厂商监控数据。
- **工作负载可见性：** 默认按控制器归组并保留容器明细，支持设备/节点拓扑反查、待调度诊断，以及对应容器可提供的监控数据。

当前适配 NVIDIA GPU、HAMi 设备配置中的华为昇腾 NPU、海光 DCU/HCU、寒武纪 MLU，以及沐曦 GPU/sGPU（已完成 HAMi v2.11.1 兼容性验证）。

## 厂商能力支持矩阵

| 厂商 / 模式 | 设备清单 | 预约与分配视图 | 物理卡遥测 | 容器级遥测 | 历史趋势 |
| --- | --- | --- | --- | --- | --- |
| NVIDIA（`hami-core`） | 支持（节点注册） | 显存、算力配额、槽位 | 支持（DCGM，兼容 PodMapper 整卡序列） | 双视角算力（配额利用率 + 整卡 SM 活动）、显存（`vGPUmonitor`） | 设备、节点、集群、容器 |
| NVIDIA（`mig`） | 支持（节点注册 + `migProfiles`） | HAMi 调度预约格位布局、显存 | 支持（DCGM，支持 MIG 实例显存汇总） | 实例 SM 活动、显存（按运行时 `MIG-...` UUID 查询） | 设备/节点/集群显存与利用率、容器实例活动与显存 |
| 华为昇腾 Ascend | 支持（`device-config` + 节点注册） | 整卡、模板（`aiCore` 精确有理数）、HAMi-core、ENPU 模式与配额（ENPU 运行时 `:9395/metrics` 与 `mem-swap` 详情计划后续迭代） | 支持（`npu-exporter`） | WebUI 暂未接入 | 设备、节点、集群 |
| 海光 HCU / DCU | 支持（节点注册，兼容 `resourcePrefix` 与旧 `dcu`） | 显存、算力、槽位 | 支持（`hcu-exporter` / `dcu-exporter`） | HCU 虚拟设备忙碌率与显存（`vhcu_*`/`hcu_*`）；DCU 暂未接入 | 设备、节点、集群；HCU 容器 |
| 寒武纪 MLU（动态 SMLU） | 支持（纯 K8s 成对 `smlu.vcore`/`vmemory` 容量；仅注册 `cambricon.com/mlu` 整卡节点暂不纳入） | 显存、算力、槽位 | 支持（`mlu-exporter`） | WebUI 暂未接入 | 设备、节点、集群 |
| 沐曦 sGPU | 支持（`metax-tech.com/node-gpu-devices`） | 显存、算力、槽位 | 支持（`mxExporter`，限单 die C500/MXC500 `die_id="0"`） | 虚拟设备忙碌率与显存（`mx_sgpu_*`） | 设备、节点、集群、容器 |
| 沐曦原生整卡 GPU | 支持（`metax-tech.com/gpu` 容量） | 整卡数量 | 支持（`mxExporter`，限单 die C500/MXC500 `die_id="0"`） | 不支持 | 设备、节点、集群 |

厂商详细说明：[NVIDIA](docs/providers/nvidia.md)、[华为昇腾](docs/providers/ascend.md)、[海光 DCU/HCU](docs/providers/hygon.md)。

## 范围与安全边界

HAMi-WebUI 是只读界面，不负责调度资源、创建或修改工作负载、变更节点，也不内置登录、用户 RBAC 或多集群聚合。每个集群应独立部署一个实例；除非仅在可信网络内访问，否则请在前方配置带身份认证的 Ingress 或代理。

当单集群 HAMi-WebUI 对接企业共享/中心化 Prometheus 或 VictoriaMetrics（包含多个集群数据）时，请在 Helm 中配置 `externalPrometheus.externalLabelMatchers`（以及可选的 Secret 托管 `headers`），使全部遥测与趋势 PromQL 自动限定到当前集群。唯一例外是 About 页面作用域自检：当前范围内未找到相关指标时，About 可能使用相同租户凭据发起一次带缓存的全局 `count(up)` 探测；若存在上游抓取目标则提示核对过滤条件（`scope_mismatch`），否则显示暂时无法确认（`indeterminate`）。HA 多副本去重由监控查询层（Thanos、VictoriaMetrics、Mimir）负责。详见[安装指南](docs/installation/helm/index.md)。

## 开始使用

- [安装指南](docs/installation/helm/index.md)
- [URL 前缀与平台嵌入](docs/installation/embedding.md)

## 参与贡献

如果你对 HAMi-WebUI 项目感兴趣：

- 首先阅读[贡献指南](CONTRIBUTING.md)。
- 按照我们的[开发者指南](docs/contribute/developer-guide.md)设置本地开发环境。
- 在[品牌资产与使用指南](brand/README.md)中获取标识文件和使用说明。
- 查看[适合首次贡献的问题](https://github.com/Project-HAMi/HAMi-WebUI/issues?q=is%3Aopen+is%3Aissue+label%3A%22good+first+issue%22)。

## 参与社区

HAMi-WebUI 使用 HAMi 社区的统一沟通渠道。最新的社区会议、Discord、Slack 和邮件列表入口请查看 [HAMi 社区说明](https://github.com/Project-HAMi/HAMi/blob/master/README_cn.md#社区)。

## 许可证

HAMi-WebUI 根据 [Apache-2.0](LICENSE) 许可证分发。如需了解详细情况，请参阅 [LICENSE](LICENSE)。
