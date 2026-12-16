# ブランチ自動一時停止・オンデマンド起床（Auto-Pause）

使われていない `ready` 状態のブランチを自動的に `paused`（データベースサーバー停止・ZFS データ保持）にしてメモリ・CPU を解放し、次の接続要求で自動的に起動（`resume`）して透過的に接続できるようにする機能です（全プラン利用可能）。

## 1. 設定と優先順位（継承ルール）

既定では無効（`auto_pause.idle_after` が空／`0s`）です。以下の優先順位で有効なアイドル時間が決まります（先に見つかった値が勝ちます）。

1. **ブランチ個別設定 (`Branch.IdlePause`)**: 作成・フォーク時（`--idle-pause` / `idle_pause`）または後から（`db-branch branch auto-pause` / `PATCH /v1/branches/{name}`）変更
2. **ベース既定設定 (`Base.IdlePause`)**: `db-branch base auto-pause` / `PATCH /v1/bases/{name}`（ベース単位で上書き）
3. **クラスタ既定設定 (`core` 設定 `auto_pause.idle_after`)**: `db-branch settings set core auto_pause.idle_after=30m` または管理コンソールの **Settings**

| 指定値 | 意味 |
|---|---|
| 正の期間（例: `30m`, `2h`） | 指定時間アイドルが続いたら自動停止する |
| `off`（または `0s`） | 自動停止を明示的に無効化する（親の設定を上書きして止めない） |
| `inherit`（CLI・API で受理、HTTP API / Web UI では `null` または空欄／未指定と同等） | 上位設定（ブランチ → ベース → クラスタ）を継承する |

監視間隔はクラスタ設定 `auto_pause.check_interval`（既定 `1m`）で制御します。

## 2. アイドル判定と除外条件

各ノードがローカルの `ready` ブランチを定期的に検査し、以下のすべてを満たす場合のみ自動停止します。

- **DB クライアント接続数が 0**:
  - MySQL / MariaDB: `information_schema.PROCESSLIST` からシステム／管理接続（`system user`, `event_scheduler`, `db-branch` 管理用ユーザー）を除いた接続が 0 件
  - PostgreSQL: `pg_stat_activity` から自プロセス・バックグラウンドワーカー・レプリケーション、`db-branch` 管理用セッションを除いたクライアント接続が 0 件
- **HTTPS トンネル（稼働中・接続待ち）が 0 件**
- **上記の無通信・無接続状態が実効 `idle_after` 以上継続**
- **除外対象**:
  - `--record` 有効ブランチ（履歴記録中は自動停止しない）
  - 実行中オペレーション（`fork`, `checkpoint`, `restore`, `merge`, `upgrade`, `reset` 等）があるブランチ

自動停止すると `status: "paused"`, `paused_reason: "idle"` となり、監査イベント `branch.auto_pause` が記録されます（手動停止では `paused_reason` は空で、再起動・手動再開・リセット時にクリアされます）。

## 3. 接続時の自動起動（Wake）

一時停止中のブランチを起こして接続するには、以下の方法を使用します。

- **`db-branch tunnel <branch> [--wake-timeout 120s]`**: ブランチが一時停止中の場合、標準エラーに `Starting branch <name>...` を表示しながら `wake=true` で起動を待ち、準備完了後にトンネル接続します。
- **`db-branch connect <branch> --wake` / `db-branch branch dsn <branch> --wake`**: 一時停止中のブランチを起こしてから接続先／DSN を取得します（`--wake-timeout` 既定 `120s`）。
- **HTTP API (`?wake=true` / `&wake_timeout=120s`)**:
  - `GET /v1/branches/{name}?wake=true`
  - `GET /v1/branches/{name}/dsn?wake=true`
  - `POST /v1/branches/{name}/tunnels?wake=true`
  - `POST /v1/branches/{name}/reset?wake=true`
  - `POST /v1/branches/{name}/query`（JSON 本文に `"wake": true`, `"wake_timeout": "120s"`）
  - 起動待機が `wake_timeout` を超えると `504 wake_timeout` を返します。アイドル停止からの自動復帰では監査イベント `branch.auto_resume` が記録されます。
- **MCP**: `get_branch`・`query` ツールに `"wake": true` を指定可能（待機上限は既定の `120s`）。

> **重要（直接 DB ポート接続に関する仕様）**:
> ブランチの直接 DB ポート（例: `40001`）や ProxySQL ポートへの生の TCP 接続では、DB サーバープロセス自体が停止しているため **自動起動（wake）は行われません**。
> 自動停止を有効にしたブランチへ接続する場合は、**`db-branch tunnel` を使うか、接続前に API / CLI / MCP の `--wake` または `resume` でブランチを起動** してください。

## 4. 状態確認・Web コンソール

- `Branch` オブジェクトに `idle_pause`, `paused_reason`（`"idle"`）, `last_connected_at` が含まれます。
- Web コンソールのブランチ一覧・詳細では、`paused_reason === "idle"` のブランチに **自動停止中（Auto-paused）** バッジを表示し、詳細画面で `idle_pause` の確認・編集および `last_connected_at` の確認ができます。
- `branch.auto_pause` / `branch.auto_resume` イベントが監査ログに記録されます。

## 5. クラスタアップグレード時の注意（Raft Protocol 41）

Raft プロトコルは `40` → `41`（`set_base_idle_pause`）に上がります。フォロワーから順に 1 台ずつ更新し、最後にリーダーを更新してください。混合プロトコル状態（一部ノードが Protocol 40 以下）の間は自動停止監視とベース単位の `idle_pause` 設定は実行されず、`PATCH /v1/bases/{name}` による `idle_pause` 変更は `503 cluster_upgrading` を返します（全ノードが Protocol 41 に揃うと有効になります）。`set_base_idle_pause` エントリまたは `idle_pause` / `paused_reason` / `last_connected_at` を持つブランチが Raft ログに記録された後は、**Protocol 41 未満の旧バージョンへダウングレードしないでください**。
