# リソースの上限

1 つのブランチやアップロードがノード全体を巻き込まないための上限。すべて Settings（`core`）で変える。

| 設定 | 既定 | 働き |
|---|---|---|
| `branch.refquota_gb` | `0`（無制限） | 新しく作るブランチのデータセットに ZFS `refquota` を設定する。超えたブランチだけが書き込みエラーになる。チェックポイントの復元で作り直したデータも同じ上限になる（ZFS が拒否した場合、復元は止めずにログだけ残す）。既存のブランチには遡って付かない |
| `branch.max_per_user` | `0`（なし） | 所有者ごとの最大ブランチ数。超える作成は `429 quota_exceeded`。所有者のないブランチ（ログインなしの作成など）には効かない。`failed` のブランチも数える |
| `branch.max_ttl` | なし | TTL の上限。TTL なしで作ったブランチにはこの値が付く。これを超える作成・延長は `400 invalid_request` |
| `base.refresh_max_gb` | `0` | 定期 refresh のソースダンプの上限。超えたらダンプを止めて消す |
| `quota.branch_gb` | `0`（無制限） | ブランチ単位のディスク上限（GiB、クローン元以降の `written` + スナップショット + history）。上限に達すると新しいチェックポイント作成や fork を `409 quota_exceeded` で拒否する（稼働中の DB 書き込み自体は止めない） |
| `quota.user_gb` | `0`（無制限） | ユーザー単位の合計ディスク上限（GiB）。ベース領域は合算に含めない。上限に達するとブランチ新規作成・fork・チェックポイント作成を `409 quota_exceeded` で拒否する |
| `quota.team_gb` | `0`（無制限） | チーム単位の合計ディスク上限（GiB）。ベース領域は合算に含めない。上限に達するとブランチ新規作成・fork・チェックポイント作成を `409 quota_exceeded` で拒否する |
| `quota.user_limits` | 空 | `quota.user_gb` を個別上書きする指定（例: `user:alice@example.com=100` をカンマまたは改行区切り） |
| `quota.team_limits` | 空 | `quota.team_gb` を個別上書きする指定（例: `payments=200` をカンマまたは改行区切り） |
| `quota.warn_percent` | `80` | 警告を出し始める使用率（1〜100%）。超過時に `X-Db-Branch-Quota-Warning` ヘッダ、`quota.warning` 監査イベント、コンソールの警告バナーを出す |
| `quota.hard_limit` | `false` | **オプトイン**: `true` にすると新規作成・復元ブランチに `quota.branch_gb` 相当の ZFS `refquota` を適用する。**警告**: ZFS `refquota` に達すると MySQL / MariaDB / PostgreSQL への書き込みが I/O エラーで失敗し、稼働中インスタンスのクラッシュやデータ破損につながるおそれがあるため、既定は `false` である |
| `usage.collect_interval` | `60s` | 各ノードが ZFS 使用量を定期収集してメモリキャッシュへ反映する間隔。`GET /v1/usage` はキャッシュを返し、リクエスト時に `zfs` コマンドを同期実行しない |

## プールの空き容量

設定なしで常に効く。ZFS プールの空きが **1GiB または 10% の大きいほう** を下回ると、新しくデータを増やす操作（ブランチ作成、ベース作成・ロード、チェックポイント保存、refresh）を `507 no_space` で拒否する。プールの容量を読めないときも拒否する。

## メモリ

- ノードのブランチ用メモリ予算は `min(搭載メモリ × 0.75, 搭載メモリ - ZFS ARC 上限)`。
- MySQL / MariaDB は既定で省メモリ構成（`branch.mysql_profile=light`、`branch.mysql_performance_schema=false`）を使う（`performance_schema=OFF`、`innodb_log_buffer_size=16M`、`key_buffer_size=1M`、`table_open_cache=400`、`table_definition_cache=400`、`thread_cache_size=8`、MariaDB は `aria_pagecache_buffer_size=8M`、systemd ユニット `MALLOC_ARENA_MAX=2`）。バッファプールは `branch.memory_mb`（既定 128 MiB）のまま変えない。これから起動・作成するブランチに反映される。
  - `sys` スキーマなどで `performance_schema` が必要なときは `db-branch settings set core branch.mysql_performance_schema=true`（または管理コンソールの Settings）で有効にする（`branch.mysql_profile` より優先され、1 本あたり約 150〜200 MiB 増える）。
  - ログバッファや各種キャッシュも含め従来のエンジン既定に戻すときは `db-branch settings set core branch.mysql_profile=standard branch.mysql_performance_schema=true` を設定する。
- 稼働中のブランチ 1 本あたりの見積もりは **`branch.memory_mb` + エンジン・構成ごとの固定分** で、ノード上に稼働中のブランチをエンジンごとに合算して予算と比べる。
  - 既定の固定分（`light` + `performance_schema=OFF`）:
    - **MySQL**: **160 MiB**（合計 **288 MiB**。MySQL 8.0 / 8.4 / 9.6 で負荷時 RSS 256〜269 MiB / 4 本同時 20 GB 負荷時平均 RSS 290 MiB の実測に基づく）
    - **MariaDB**: **96 MiB**（合計 **224 MiB**。MariaDB 10.11 / 11.4 で負荷時 RSS 205〜211 MiB の実測に基づく）
    - **PostgreSQL** (`branch.postgres_overhead_mb`): **64 MiB**（`shared_buffers=128MB` で負荷時 PSS 158〜168 MiB の実測＋`work_mem` 余裕。バックエンド間で共有メモリを二重計上する RSS ではなく PSS を基準とする）
    - **外部ランタイムモジュール**: マニフェストの `memory_overhead_mb` を使用し、未宣言のエンジンは **256 MiB** を使う。
  - `branch.mysql_performance_schema=true` や `branch.mysql_profile=standard` に切り替えると固定分も自動で追従する（`light` + `performance_schema=ON`: MySQL **320 MiB** / MariaDB **208 MiB**、`standard` + `performance_schema=OFF`: MySQL **192 MiB** / MariaDB **128 MiB**、`standard` + `performance_schema=ON`: 従来の **448 MiB**）。
  - `branch.mysql_overhead_mb` / `branch.mariadb_overhead_mb` / `branch.postgres_overhead_mb` を Settings（`core`）で明示した場合は、プロファイルより優先してその値を使う（空に戻すとプロファイルに応じた自動値に戻る）。
- 実測空きメモリ（`MemAvailable`）の安全策: ノードが `Metrics` を報告している場合、配置後も OS 用に最低 **256 MiB**（`新ブランチの見積もり + 256 MiB <= MemAvailable`）が残ることを確認し、ベースや外部プロセス・ワークロード急増で実メモリが不足しているときは予算内でも `503 no_capacity` で拒否する。
- `503 no_capacity` のメッセージには、エンジン別の本数・MiB・合計・必要量・予算（または `MemAvailable` 不足）の内訳を含める。
- 一時停止（`paused`）のブランチはノードのメモリ予算に数えない。
- 再開（resume）は、ノードのメモリ予算に空きがなければ `503 no_capacity` で拒否し、ブランチは一時停止のまま残る。他のブランチを一時停止または削除してから再開する。
- 単一ノードでも、ホストのメモリ（と ZFS ARC の上限・`MemAvailable`）から予算を計算する。
- ノードのメモリごとに置ける本数の目安は [performance.md](performance.md) の「ノードサイジングの目安」を参照。

## アップロードと refresh のダンプ

- 並行するアップロードは、受け付け済みの容量を互いに差し引いて空きを判断する（同時に送ると空きを超える、ということがない）。
- refresh の作業ディレクトリに残った本番ダンプ（未マスク）は、エージェントの起動時に削除する（refresh が実行中なら触らない）。ダンプ中はサイズとディスクの空き（1GiB 未満で停止）を監視する。
