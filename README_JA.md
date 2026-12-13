<picture>
  <source media="(prefers-color-scheme: dark)"
    srcset="brand/svg/hami-webui-horizontal-dark.svg">
  <img src="brand/svg/hami-webui-horizontal-light.svg"
    alt="HAMi WebUI" width="320">
</picture>

[English](README.md) | [简体中文](README_ZH.md) | 日本語

[HAMi](https://github.com/Project-HAMi/HAMi) が管理する異種アクセラレータ向けの、オープンソースかつシングルクラスタ対応の可観測性 UI

[![License](https://img.shields.io/github/license/Project-HAMi/HAMi-WebUI)](LICENSE)

HAMi-WebUI は、Kubernetes ノード上のアクセラレータのインベントリ、割り当て状態、および利用可能なベンダーテレメトリを可視化します。主な機能は次のとおりです。

- **クラスタ概要：** 検出されたアクセラレータの容量、割り当て、取得可能な使用率指標を確認します。
- **ノードインベントリ：** アクセラレータノード、デバイス、およびリソース状態を確認します。
- **アクセラレータ可視性：** デバイスごとの割り当てとベンダーテレメトリを確認します。
- **ワークロード可視性：** コントローラ単位の既定グルーピングとコンテナ詳細、デバイス/ノードのトポロジー遷移、スケジュール待ち診断、および利用可能なコンテナ監視データを確認します。

現在の連携対象は、NVIDIA GPU、HAMi のデバイス設定に記載された Huawei Ascend NPU、Hygon DCU/HCU、Cambricon MLU、および MetaX GPU/sGPU です（HAMi v2.11.1 で互換性を検証済み）。

## プロバイダ対応マトリクス

| プロバイダ / モード | インベントリ | 予約・割り当て | 物理テレメトリ | コンテナテレメトリ | 履歴トレンド |
| --- | --- | --- | --- | --- | --- |
| NVIDIA (`hami-core`) | 対応（ノード登録） | メモリ、コンピュート枠、スロット | 対応（DCGM、PodMapper 整カード系列対応） | 2 視点コンピュート（枠使用率 + ボード SM 活動）、メモリ（`vGPUmonitor`） | デバイス、ノード、クラスタ、コンテナ |
| NVIDIA (`mig`) | 対応（ノード登録 + `migProfiles`） | HAMi スケジュール予約レイアウト、メモリ | 対応（DCGM、MIG インスタンスメモリ集計対応） | インスタンス SM 活動、メモリ（実行時 `MIG-...` UUID） | デバイス/ノード/クラスタのメモリ・使用率、コンテナのインスタンス活動・メモリ |
| Huawei Ascend | 対応（`device-config` + ノード登録） | 整カード、テンプレート（`aiCore` 有理数演算）、HAMi-core、ENPU モードとクォータ（ENPU 実行時 `:9395/metrics` および `mem-swap` 詳細は今後のリリース予定） | 対応（`npu-exporter`） | WebUI 未対応 | デバイス、ノード、クラスタ |
| Hygon HCU / DCU | 対応（ノード登録、`resourcePrefix` および旧 `dcu` 対応） | メモリ、コンピュート、スロット | 対応（`hcu-exporter` / `dcu-exporter`） | HCU 仮想デバイス稼働率・メモリ（`vhcu_*`/`hcu_*`）、DCU 未対応 | デバイス、ノード、クラスタ、HCU コンテナ |
| Cambricon MLU（動的 SMLU） | 対応（純 K8s の対になった `smlu.vcore`/`vmemory` 容量。`cambricon.com/mlu` のみの整カードノードは対象外） | メモリ、コンピュート、スロット | 対応（`mlu-exporter`） | WebUI 未対応 | デバイス、ノード、クラスタ |
| MetaX sGPU | 対応（`metax-tech.com/node-gpu-devices`） | メモリ、コンピュート、スロット | 対応（`mxExporter`、単一 die C500/MXC500 `die_id="0"` のみ） | 仮想デバイス稼働率・メモリ（`mx_sgpu_*`） | デバイス、ノード、クラスタ、コンテナ |
| MetaX ネイティブ GPU | 対応（`metax-tech.com/gpu` 容量） | 整カード数 | 対応（`mxExporter`、単一 die C500/MXC500 `die_id="0"` のみ） | 非対応 | デバイス、ノード、クラスタ |

プロバイダ詳細：[NVIDIA](docs/providers/nvidia.md)、[Huawei Ascend](docs/providers/ascend.md)、[Hygon DCU/HCU](docs/providers/hygon.md)。

## スコープとセキュリティ境界

HAMi-WebUI は読み取り専用です。リソースのスケジューリング、ワークロードの作成や変更、ノードの変更、組み込み認証やユーザー RBAC、マルチクラスタ集約は行いません。クラスタごとに 1 インスタンスをデプロイし、信頼されたネットワーク内だけで利用する場合を除き、認証付き Ingress またはプロキシで保護してください。

単一クラスタの HAMi-WebUI を複数クラスタのデータが混在する共有 Prometheus または VictoriaMetrics に接続する場合は、Helm の `externalPrometheus.externalLabelMatchers`（および必要に応じて Secret 参照の `headers`）を設定してすべてのテレメトリおよびトレンド PromQL を対象クラスタに限定してください。唯一の例外は About 画面のスコープ診断であり、設定した範囲内で該当メトリクスが見つからない場合に限り、同一テナント資格情報でキャッシュ付きの未スコープ `count(up)` を 1 回確認します。上流ターゲットが存在すればラベルフィルタの確認を促し（`scope_mismatch`）、そうでなければスコープを確定できない旨（`indeterminate`）を表示します。HA レプリカの重複排除は監視クエリ層（Thanos、VictoriaMetrics、Mimir）の責務です。詳細は[インストールガイド](docs/installation/helm/index.md)を参照してください。

## はじめに

- [インストールガイド](docs/installation/helm/index.md)
- [URL プレフィックスとプラットフォームへの埋め込み](docs/installation/embedding.md)

## コントリビューション

HAMi-WebUI への貢献に興味がある方は：

- まず[コントリビューションガイド](CONTRIBUTING.md)をお読みください。
- [開発者ガイド](docs/contribute/developer-guide.md)に従ってローカル環境をセットアップしてください。
- [ブランドアセットと利用ガイド](brand/README.md)でロゴファイルと使用方法を確認してください。
- [Good first issue](https://github.com/Project-HAMi/HAMi-WebUI/issues?q=is%3Aopen+is%3Aissue+label%3A%22good+first+issue%22) を確認してみてください。

## コミュニティ

HAMi-WebUI は HAMi コミュニティの共通チャンネルを利用しています。最新のコミュニティミーティング、Discord、Slack、およびメーリングリストについては、[HAMi のコミュニティ案内](https://github.com/Project-HAMi/HAMi/blob/master/README_ja.md#コミュニティ) を参照してください。

## ライセンス

HAMi-WebUI は [Apache-2.0](LICENSE) ライセンスの下で配布されています。詳細については [LICENSE](LICENSE) をご覧ください。
