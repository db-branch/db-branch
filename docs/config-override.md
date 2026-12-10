# データベース設定の上書き（エンジン既定・Base 固有）

db-branch では、MySQL / MariaDB / PostgreSQL に対してクラスタ共通のエンジン既定設定と Base ごとの設定上書き（`config_override`）を指定できます。Base に設定した上書きは、その Base から作成・クローン・Fork・復元・アップグレードされる Branch に引き継がれます。

## 適用順序（レイヤー優先順位）

設定は以下の順に重ねられ、後から適用されるレイヤーが優先されます。

1. **`fixed`**: db-branch が必須で管理する固定項目（ポート、データディレクトリ、GTID、ソケット等）
2. **`profile`**: `branch.mysql_profile`（`light` / `standard`）および `branch.mysql_performance_schema`
3. **`engine`**: クラスタ共通のエンジン既定設定（Settings の `config.mysql` / `config.mariadb` / `config.postgres`）
4. **`base`**: Base ごとの上書き設定（`PUT /v1/bases/{name}/config`）
5. **`module`**: 拡張モジュール（`ext.ServerOptioner` 等、例: `history` モジュールの記録設定）が挿入する項目

`engine` または `base` の設定行が `module` の設定キーと衝突した場合は `module` が優先され、上書きされた行は無視されて警告が返却・ログ記録されます。

### PostgreSQL での適用方式

PostgreSQL ではベースまたはブランチのデータディレクトリ直下に `db-branch.override.conf` を書き出し、`postgresql.conf` の末尾に `include_if_exists = 'db-branch.override.conf'` を追記することで、既定設定より後に評価されて確実に優先されます。

## 禁止キーと事前検証

セキュリティやクラスタの安定性・リソース分離に影響する設定は禁止されており、保存時に拒否されます。

- **MySQL / MariaDB 主な禁止キー**: `datadir`、`basedir`、`port`、`bind_address`、`admin_*`、`extra_port`、`extra_max_connections`、`socket`、`pid_file`、`log_error`、`log_bin*`、`relay_log*`、`secure_file_priv`、`plugin*`、`keyring*`、`audit_log*`、`server_audit*`、`ssl_*`、`tls_*`、`debug*`、`core_file`、`innodb_buffer_pool_size`、`performance_schema` 等（`_file` / `_dir` / `_directory` / `_path` / `_basename` / `_index` / `_tmpdir` 末尾も一括拒否）
- **PostgreSQL 主な禁止キー**: `data_directory`、`hba_file`、`ident_file`、`port`、`listen_addresses`、`unix_socket_*`、`shared_buffers`、`shared_preload_libraries`、`extension_control_path`、`extension_destdir`、`primary_*`、`recovery_*`、`log_filename`、`*_command` 等（`_file` / `_dir` / `_directory` / `_path` / `_command` 末尾も一括拒否）
- **バイパス対策**: NUL/制御文字、`[section]`・`!include`・`include_if_exists`・`include_dir`、重複キー、ハイフン/アンダースコアや大文字小文字の違い、`loose-` / `skip-` / `disable-` / `enable-` プレフィックス、MySQL 5.7 / MariaDB でのオプション名省略形（禁止キー前方一致および `mysqld --help --verbose` 完全一致照合）、値に含まれる `/`・`..`（タイムゾーン等の許可キーを除く）や PostgreSQL の数値エスケープも拒否します。
- **起動時相当のドライラン検証**: 保存時に利用可能なバイナリを用いて検証を行います（MySQL 8.0+ は `mysqld --validate-config`、MySQL 5.x / MariaDB は `mysqld --user=db-branch --help --verbose`、PostgreSQL は `postgres -C work_mem`）。起動に失敗した場合もエラーメッセージから該当レイヤー（`engine` / `base`）と行番号を特定して返します。

## 反映タイミング

エンジン既定設定および Base 設定を保存しても、**すでに稼働中の Base / Branch の設定は即座には変わりません**（再起動なしで動的変更は行いません）。次の起動機会（Base の start / restart、Branch の create / fork / reset / resume / restore / recreate / upgrade）から新しい設定が反映されます。

## 設定例

### MySQL: `sql_mode` と接続数の変更

```ini
sql_mode = STRICT_TRANS_TABLES,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO
max_connections = 300
innodb_lock_wait_timeout = 10
```

CLI から適用する場合:

```bash
# クラスタ共通の MySQL 既定設定を設定
db-branch config engine set mysql --file mysql-defaults.cnf
db-branch config engine show mysql

# Base "prod" に固有設定を追加
db-branch base config set prod --file prod-override.cnf
db-branch base config show prod

# Branch に適用されている実効設定と由来レイヤーを確認
db-branch branch config show feature-x
```

### PostgreSQL: `work_mem` とタイムアウトの調整

```ini
work_mem = '32MB'
statement_timeout = '60s'
log_min_duration_statement = 500
```

```bash
db-branch base config set analytics --file pg-override.conf
```

設定を消去する場合は `--clear` を使用します。

```bash
db-branch config engine set mysql --clear
db-branch base config set prod --clear
```

## HTTP API / Web コンソール

- **エンジン既定設定**: Web コンソールの **Settings → General → Database config**（API は `GET /v1/settings`、`PUT /v1/settings/core` の `config.mysql` / `config.mariadb` / `config.postgres`）
- **Base ごとの設定**: Base 詳細画面の **Database config** パネル（API は `GET /v1/bases/{name}/config`、`PUT /v1/bases/{name}/config`、管理者権限が必要）
- **Branch 実効設定の確認**: Branch 詳細画面の **Configuration** セクション（API は `GET /v1/branches/{name}/config`、`branch.read` 権限を持つユーザーが閲覧可能）
