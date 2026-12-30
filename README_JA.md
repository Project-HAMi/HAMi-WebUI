<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/hero-banner-dark.png">
    <img src="docs/images/hero-banner-light.png" alt="HAMi WebUI 2.0 — Kubernetes 異種アクセラレータ向け可観測性 UI" width="100%">
  </picture>
</p>

<p align="center">
  <a href="https://github.com/Project-HAMi/HAMi">HAMi</a> 向け Kubernetes 異種アクセラレータ可観測性 UI。デバイス分割とワークロードトポロジを可視化し、スケジューリング課題を素早く特定します。
</p>

<p align="center">
  <a href="https://github.com/Project-HAMi/HAMi-WebUI/releases/latest"><img src="https://img.shields.io/github/v/release/Project-HAMi/HAMi-WebUI?style=flat-square" alt="Latest Release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/Project-HAMi/HAMi-WebUI?style=flat-square" alt="License"></a>
  <a href="https://www.cncf.io/projects/hami/"><img src="https://img.shields.io/badge/CNCF-Incubating-0086FF?style=flat-square&logo=cncf&logoColor=white" alt="CNCF Incubating"></a>
</p>

<p align="center">
  <a href="README.md">English</a> | <a href="README_ZH.md">简体中文</a> | <strong>日本語</strong>
</p>

## クイックスタート

このリポジトリ URL を AI エージェントに渡せば、Helm Chart とドキュメントから導入と設定を進められます。

<details>
<summary><strong>手動インストール（Helm）</strong></summary>

```bash
helm repo add hami-webui https://project-hami.github.io/HAMi-WebUI && helm repo update

helm install my-hami-webui hami-webui/hami-webui --version '2.x' --namespace kube-system \
  --set externalPrometheus.enabled=true \
  --set-string externalPrometheus.address="http://<prometheus-svc>.<namespace>.svc.cluster.local:9090" \
  --set-string serviceMonitor.additionalLabels.release="<prometheus-release>" \
  --set-string hamiServiceMonitor.additionalLabels.release="<prometheus-release>"

kubectl port-forward service/my-hami-webui 3000:http --namespace=kube-system
```

同梱 DCGM Exporter はデフォルト無効です。ServiceMonitor ラベル設定を含む有効化手順は[同梱 DCGM Exporter の有効化](docs/installation/helm/index.md#enable-bundled-dcgm-exporter-optional)を参照してください。バージョン固定やアップグレードは[インストールガイド](docs/installation/helm/index.md)と [Chart 1.3 からのアップグレード](docs/installation/helm/index.md#upgrade-from-chart-13-to-20)を参照してください。

</details>

## クラスタ概要

容量、割り当て率、ベンダー実測使用率、カード健全性をひと目で確認できます。

<img src="https://github.com/user-attachments/assets/e937a423-0abd-4861-bf60-4df06f48a38f" alt="クラスタ概要と GPU 使用分布" width="100%">

## デバイス分割と占有状況

HAMi-core ソフト分割、NVIDIA MIG スライス、Ascend vNPU / ENPU を統一表示します。

<img src="docs/images/02-split-occupancy-en.png" alt="HAMi-core と MIG のデバイス分割と占有状況" width="100%">

## ワークロードと 3 列トポロジ

コントローラと AI フレームワーク別に集約し、**ワークロード → Pod → アクセラレータ**へドリルダウンできます。

<img src="docs/images/topology-spotlight-en.png" alt="Workloads 2.0 3 列トポロジ" width="100%">

<img src="https://github.com/user-attachments/assets/f6157659-7c16-49bf-af92-c8e23d5ce341" alt="Workloads 2.0 リストと 3 列トポロジの操作デモ" width="100%">

## スケジューリング診断

Pending Pod に対するスケジューラのフィードバックをステージ別に整理し、背景ノイズを折りたたみます（[詳細](docs/operations/scheduling-diagnostics.md)）。

<img src="https://github.com/user-attachments/assets/fdc92ddb-d274-411e-9bc5-c4157230af8a" alt="スケジューリング診断ドロワーの操作デモ" width="100%">

<table>
  <tr>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-01-fragmentation-en.png"><img src="docs/images/05-diag-01-fragmentation-en.png" alt="マルチ GPU 断片化とノイズ折りたたみ" width="100%"></a><br><strong>断片化とノイズ折りたたみ</strong></td>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-02-gpulink-en.png"><img src="docs/images/05-diag-02-gpulink-en.png" alt="GPULinkNotFit 相互接続制約" width="100%"></a><br><strong><code>GPULinkNotFit</code> 接続制約</strong></td>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-03-nodelock-en.png"><img src="docs/images/05-diag-03-nodelock-en.png" alt="ノード排他ロック競合" width="100%"></a><br><strong>ノード排他ロック競合</strong></td>
  </tr>
  <tr>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-04-k8s-prefilter-en.png"><img src="docs/images/05-diag-04-k8s-prefilter-en.png" alt="K8s 事前フィルタ（Taint / CPU）" width="100%"></a><br><strong>K8s 事前フィルタ（Taint / CPU）</strong></td>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-05-mig-alloc-en.png"><img src="docs/images/05-diag-05-mig-alloc-en.png" alt="動的 MIG パーティション失敗" width="100%"></a><br><strong>動的 MIG 割り当て失敗</strong></td>
    <td width="33.3%" align="center" valign="top"><a href="docs/images/05-diag-06-extender-en.png"><img src="docs/images/05-diag-06-extender-en.png" alt="HAMi Extender タイムアウト" width="100%"></a><br><strong>HAMi Extender タイムアウト</strong></td>
  </tr>
</table>

## 環境情報

依存バージョン、ネイティブ 5 社 + エコシステム 9 社の検出状況、ワンクリック匿名化レポートサマリーを提供します。

<img src="docs/images/06-about-environment-en.png" alt="環境情報と検出ダイアログ" width="100%">

## 対応プロバイダ

**HAMi 2.10 / 2.11** 対応（`v2.10.0`、`v2.11.1` で検証済み）。インベントリ、予約、トレンドの詳細は[プロバイダ対応マトリクス](docs/providers/README.md)を参照してください。

| プロバイダ | 分割とインベントリ | 物理テレメトリ | コンテナテレメトリ |
| --- | --- | --- | --- |
| **[NVIDIA](docs/providers/nvidia.md)** | HAMi-core, MIG | DCGM | vGPUmonitor, MIG |
| **[Huawei Ascend](docs/providers/ascend.md)** | Whole card, vNPU, HAMi-core, ENPU | npu-exporter | — |
| **[Hygon](docs/providers/hygon.md)** | HCU, DCU | hcu / dcu-exporter | HCU |
| **[Cambricon MLU](docs/providers/mlu.md)** | Dynamic SMLU (whole-card MLU 未対応) | mlu-exporter | — |
| **[MetaX](docs/providers/metax.md)** | sGPU, ネイティブ全カード (単一 die C500) | mxExporter | sGPU |

環境情報には AMD、Moore Threads、Iluvatar、Enflame、Kunlunxin、AWS Neuron、Biren、Vastai、Tecorigin の 9 社カタログも含まれ、クラスタ内で稼働しているコンポーネントの検出に利用されます。

## ドキュメント、スコープ、コミュニティ

- **スコープ:** 認証非内蔵の読み取り専用シングルクラスタ UI です。外部公開時は認証付き Ingress 等で保護し、共有 Prometheus は[絞り込み設定](docs/installation/helm/index.md#query-a-shared-multi-cluster-prometheus)を参照してください。
- **ガイド:** [インストールとアップグレード](docs/installation/helm/index.md) / [URL プレフィックスと埋め込み](docs/installation/embedding.md) / [スケジューリング診断](docs/operations/scheduling-diagnostics.md)
- **コミュニティ:** [HAMi コミュニティ](https://github.com/Project-HAMi/HAMi#community) / [コントリビュート](CONTRIBUTING.md) / [開発ガイド](docs/contribute/developer-guide.md) / [ブランド素材](brand/README.md) / [セキュリティ](SECURITY.md)
- **ライセンス:** [Apache-2.0](LICENSE)
