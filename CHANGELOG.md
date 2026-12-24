# Changelog

All notable changes to this project are documented here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project follows [Semantic Versioning](https://semver.org/) from 1.0.

## [Unreleased]

### Fixed

- **MySQL/MariaDB upgrade config pre-check & PostgreSQL `pg_upgrade` HBA write**: unified `CheckUpgrade` config validation with `ValidateConfig` (`validateExactOptions` exact option matching, MariaDB `secure_file_priv` temp-directory rewrite, and temp directory instead of `my.cnf.check` inside the instance directory), and switched `pg_upgrade`'s `pg_hba.conf` remote rule update to lock + `O_NOFOLLOW` + atomic replacement.
- **Base SQL/description internal error status & team policy reservation**: returned `500 internal` instead of `422`/`400` on internal store/startup failures in `POST /v1/bases/{name}/sql` and `PATCH /v1/bases/{name}`, and resolved `owner_team` before reserving branch policy slots during branch create/fork so concurrent requests enforce per-team limits.
- **Auto-pause wake path activity tracking & CLI `--wake-timeout` validation**: stopped updating branch access/activity timestamps when `GET /v1/branches/{name}/dsn`, `POST /v1/branches/{name}/reset`, or `POST /v1/branches/{name}/query` fails or forwards to another node (and consistently forwarded remote `/query` requests), and made `db-branch connect`, `tunnel`, and `branch dsn` reject `--wake-timeout` above `5m` upfront.

## [0.8.2] - 2026-12-24

Bug fix release (No Raft Protocol change, staying at `41`, so clusters on `0.8.0` or later can upgrade directly).

### Fixed

- **Concurrent APT repository publish race (`scripts/publish-apt.py`, `.github/workflows/release.yml`)**: read live `Packages` indexes directly from R2 origin immediately before signing and uploading, merge new packages with deduplication, and verify origin consistency after upload with jittered retries so simultaneous core and module releases no longer overwrite each other.
- **Pre-initialization safety & audit logging**: prevented branch expiration checks from panicking and runtime removal from deleting installed runtimes before `db-branch init` completes, and logged audit sink write errors during periodic disk usage collection.
- **HTTP validation error status**: mapped invalid quota and invalid database name errors to `400 invalid_request` in the HTTP API error handler instead of `500 internal`.

## [0.8.1] - 2026-12-17

Dependency maintenance release (No Raft Protocol change, staying at `41`, so clusters on `0.8.0` can upgrade directly).

### Changed

- **Go and Web console dependency updates (#207, #199)**: updated `go-sql-driver/mysql` (`v1.11.0`), `modelcontextprotocol/go-sdk` (`v1.9.1`), `golang.org/x/crypto` (`v0.61.0`), `google.golang.org/grpc` (`v1.86.0`), and Web console frontend packages (`vite`, `vitest`, `@vitejs/plugin-react`, IBM Plex fonts) with no API, CLI, or configuration changes.
- **Direct upgrade from `0.8.0`**: No Raft Protocol change (stays at `41`); clusters on `0.8.0` can upgrade directly one node at a time (followers first, leader last), and `db-branch-modules` `0.1.14`+ remains compatible.

## [0.8.0] - 2026-12-16

Per-branch, per-user, and per-team disk quotas with usage reporting, and automatic idle branch auto-pause with wake-on-connect (Raft Protocol 41).

### Upgrade notes (read before upgrading)

- **Raft Protocol `40` → `41`** (`set_base_idle_pause` / per-base & per-branch `idle_pause` and `paused_reason` / `last_connected_at`): upgrade nodes one at a time, **followers first and the leader last**. While the cluster mixes nodes on `40` and `41`, existing Protocol `<= 40` commands keep working while automatic idle-pause scanning is withheld and `idle_pause` writes (`PATCH /v1/bases/{name}`, `PATCH /v1/branches/{name}`, or branch create/fork with `idle_pause`) are refused with `503 cluster_upgrading` until every node runs Protocol `41`. **Do not downgrade below Protocol `41`** (to `0.7.x`) once `set_base_idle_pause` entries or branches carrying `idle_pause` / `paused_reason` / `last_connected_at` are committed to the Raft log.
- **Auto-pause is disabled by default**: `auto_pause.idle_after` defaults to empty (`""`) and `auto_pause.check_interval` defaults to `1m`, so existing branches keep running until you set `auto_pause.idle_after` or configure `idle_pause` on a Base or Branch.
- **Disk quotas are disabled by default**: `quota.branch_gb`, `quota.user_gb`, and `quota.team_gb` default to `0` (unlimited), `quota.warn_percent` defaults to `80`, and `usage.collect_interval` defaults to `60s`.
- **`quota.hard_limit` is opt-in (`false` by default) and dangerous on live databases**: enabling `quota.hard_limit=true` sets ZFS `refquota` (from `quota.branch_gb`) on newly created and restored branches. Once a dataset reaches ZFS `refquota`, database writes fail with I/O errors, which can crash a running MySQL, MariaDB, or PostgreSQL instance or corrupt data. Leave `quota.hard_limit=false` unless you specifically require hard filesystem enforcement.
- **Modules (`db-branch-auth`)**: pair with `db-branch-modules` `v0.1.14` (or later) so non-admin roles (`developer`, `maintainer`) are authorized for `usage.read` (`GET /v1/usage`).

### Added

- **Per-branch, per-user, and per-team disk quotas & usage reporting (#204)** (see [docs/resource-limits.md](docs/resource-limits.md)):
  - **Periodic ZFS usage collection**: each node periodically collects per-branch consumption (`usedbydataset` + `usedbysnapshots` + `history/<branch>`) and separate base dataset usage (never charged against user or team quotas) on `usage.collect_interval` (default `60s`), sharing snapshots across cluster nodes via heartbeat without invoking `zfs` synchronously during API reads.
  - **Configurable quotas & opt-in hard limit**: added `core` settings `quota.branch_gb`, `quota.user_gb`, `quota.team_gb` (`0` = unlimited), `quota.user_limits`, `quota.team_limits`, `quota.warn_percent` (default `80`), `quota.hard_limit` (default `false`; opt-in ZFS `refquota`), and `usage.collect_interval`. Reaching `quota.warn_percent` emits `X-Db-Branch-Quota-Warning` headers and `quota.warning` audit events; reaching `100%` refuses branch creation, fork, and checkpoint creation with `409 quota_exceeded` and `quota.exceeded` audit events (without interrupting running DB writes unless `quota.hard_limit=true`).
  - **API, CLI & Web Console**: added `GET /v1/usage` (`usage.read` action, owner/team-scoped for non-admins, added to `scope:branches` tokens, OpenAPI, and Lean 4 Authz model; supports `by`, `sort`, `order`, `stale_days`, `user`, `team`), `db-branch usage [--by all|branch|user|team|base] [--sort size|accessed|created|name] [--asc] [--stale-days] [--user] [--team] [--json]`, and the Web Console `/usage` report page with cleanup candidates and quota warning banner.
- **Automatic idle branch auto-pause & wake-on-connect (#205)** (all plans; see [docs/auto-pause.md](docs/auto-pause.md)):
  - **Cluster, Base & Branch policy (`branch` → `base` → `auto_pause.idle_after`)**: disabled by default (`auto_pause.idle_after=""`, check interval `auto_pause.check_interval="1m"`), configurable cluster-wide, per Base (`PATCH /v1/bases/{name}`, `db-branch base auto-pause`), and per Branch at create/fork or later (`--idle-pause <duration|off|inherit>`, `PATCH /v1/branches/{name}`, `db-branch branch auto-pause`).
  - **Idle detection & safety guards**: each node inspects local `ready` branches using active DB client connection counts (`information_schema.PROCESSLIST` on MySQL/MariaDB and `pg_stat_activity` on PostgreSQL, excluding db-branch management, replication, and background workers) and active/pending HTTPS tunnels; `--record` branches and branches with active operations (`fork`, `checkpoint`, `restore`, `merge`, `upgrade`, `reset`, etc.) are never auto-paused.
  - **Wake-on-connect**: `db-branch tunnel` (displays `Starting branch <name>...` on stderr and waits up to `--wake-timeout 120s`), `db-branch connect --wake`, `db-branch branch dsn --wake`, API `wake=true` / `wake_timeout` (default `120s`, max `5m`; `GET /v1/branches/{name}`, `GET /v1/branches/{name}/dsn`, `POST /v1/branches/{name}/tunnels`, `POST /v1/branches/{name}/reset`, `POST /v1/branches/{name}/query`, returning `504 wake_timeout` on timeout), and MCP `get_branch` / `query` (`wake: true`; plus `idle_pause` on `create_branch` / `fork_branch`). Direct TCP connections to raw branch DB ports or ProxySQL ports do not wake paused branches; connect via `db-branch tunnel` or wake/resume first.
  - **Observability & Web Console**: added `idle_pause`, `paused_reason` (`"idle"`), and `last_connected_at` on `Branch`, audit events `branch.auto_pause` / `branch.auto_resume`, and **Auto-paused** (`自動停止中`) badges plus `idle_pause` / `last_connected_at` views and editors in the Web Console.

## [0.7.0] - 2026-12-15

Zero Trust HTTPS tunnels (Raft Protocol 40), standalone client CLI with OAuth 2.1 login, and point-in-time / GTID branch forking.

### Upgrade notes (read before upgrading)

- **Raft Protocol `39` → `40`** (`revoke_principal_tunnels`): upgrade nodes one at a time, **followers first and the leader last**. While the cluster mixes Protocol `39` and `40` nodes, existing tunnels keep running and local revocations plus existing Protocol `<= 38` cluster commands (such as `revoke_session` on `logout`, `put_user`/`delete_user` on user disable/delete, and `delete_token`/`delete_oauth_grant`) still apply, whereas Protocol `40` `revoke_principal_tunnels` broadcasts (`auth` module `X-Db-Branch-Revoke-*` signals, user password resets, user demotion, and cross-node principal tunnel revocations) cannot commit until all nodes are upgraded (tunnels also cannot be opened on `0.6.x` nodes until upgraded). **Do not downgrade to `0.6.x` (below Protocol `40`)** once `revoke_principal_tunnels` entries are committed to the Raft log.
- **PostgreSQL `pg_hba.conf` managed block**: starting or provisioning a PostgreSQL branch prepends `# BEGIN db-branch tunnel` / `# END db-branch tunnel` at the top of `pg_hba.conf` (before `local all all trust`) so JIT tunnel users (`+db_branch_tunnel_users`) are rejected over local UNIX sockets and restricted to `scram-sha-256` on loopback or configured bind addresses.
- **Module requirements (`db-branch-tunnel`, `db-branch-history`, `db-branch-auth`, `db-branch-audit`)**:
  - HTTPS tunnels require the `tunnel` module (`db-branch-tunnel`), available across all plans (including Free without a license key within the existing 5-user limit, Team, and Business); without an enabled `tunnel` module (or with an expired/unlicensed paid configuration), tunnel APIs return `409 feature_not_supported`.
  - Point-in-time branch forking (`--at` / `--gtid`) requires the matching `db-branch-history` module (`"fork_at"` on `/v1/ext/history/status`, `POST /v1/ext/history/branches/{name}/fork-plan`, and `source_branch` replay in `AfterRestore`); older `history` releases return `503` / `409 feature_not_supported` until upgraded.
  - Pair with matching `db-branch-modules` builds for `db-branch-auth` (`tunnel.read`/`tunnel.revoke` RBAC policies and `X-Db-Branch-Revoke-*` revocation trigger headers on password reset, user disable/demote, and SSO backchannel logout) and `db-branch-audit` (`Entry.Meta` storage/CSV/UI support for structured tunnel events).
- **GitHub Release client CLI artifacts enabled by default (`.github/workflows/release.yml`)**: `client-build-{linux,darwin,windows}` and `client-release` now run when `vars.ENABLE_CLIENT_RELEASE != 'false'` (previously gated off on `v0.*` tags unless `ENABLE_CLIENT_RELEASE=true`), attaching `linux`/`darwin`/`windows` `amd64`/`arm64` archives and `SHA256SUMS` to GitHub Releases while skipping optional macOS/Windows code signing, notarization, and Homebrew/Scoop pushes with warnings when those secrets are unset.

### Added

- **Zero Trust HTTPS Tunnel & standalone client CLI (#201, #202)**:
  - **Client CLI & OAuth 2.1 (`db-branch`)**: standalone `db-branch` client binary (`linux`/`darwin`/`windows`, `amd64`/`arm64`), `db-branch login --oauth [--no-browser]` (OAuth 2.1 PKCE `S256` with `/v1` resource scope, automatic token refresh, and `db-branch logout` server revocation), and `db-branch tunnel <branch> [--local-port] [--exec]` (`127.0.0.1` loopback listener over HTTPS WebSocket + `yamux`, `HTTP_PROXY`/`HTTPS_PROXY` support, `--exec` env injection and auto-close on exit), with `:7070` mTLS transparent Upgrade relay across cluster nodes (see [docs/client-cli.md](docs/client-cli.md) and [docs/tunnel-reverse-proxy.md](docs/tunnel-reverse-proxy.md)).
  - **JIT ephemeral DB credentials (`_t_<12hex>` + >=24-byte random password)**: provisioned per tunnel session with host restrictions (`127.0.0.1` / loopback) and `partial_revokes` + `sql_log_bin=0` on MySQL/MariaDB, and `db_branch_tunnel_users` group + idempotent top `pg_hba.conf` `local ... reject` + `VALID UNTIL` + TCP `scram-sha-256` on PostgreSQL; active DB connections (`KILL` / `pg_terminate_backend`) and JIT users are terminated and dropped on close/expiry/revocation, across fork/reset/restore, and by startup + periodic GC sweeps.
  - **RBAC, API & formal verification**: added `POST /v1/branches/{name}/tunnels` (`branch.tunnel`), `GET /v1/branches/{name}/tunnels/{id}/connect` (single-use SHA-256-hashed ticket, HTTP/1.1 WebSocket Upgrade, rejects cookies and non-empty `Origin`), `GET /v1/tunnels` (`tunnel.read`, owner-scoped for non-admins with scatter-gather across cluster nodes, never exposing tickets/passwords), and `DELETE /v1/tunnels/{id}` (`tunnel.revoke`, owner or admin), added `branch.tunnel`, `tunnel.read`, and `tunnel.revoke` to the `scope:branches` whitelist, and updated `api/openapi.yaml` and Lean 4 formal verification (`DbBranchAuthz` + `decision_matrix.json`).
  - **Immediate cluster-wide revocation (Raft Protocol `40`)**: revokes matching active tunnels and drops JIT users synchronously on logout, user disable/delete/demote/password-reset (including `auth` module `X-Db-Branch-Revoke-*` signals), personal/API/OAuth token revocation, branch pause/delete/reset/restore/merge/upgrade/expiry, and `tunnel` module disablement/unlicensed/removal.
  - **Audit metadata & fail-closed (`pkg/ext`)**: added `Event.Meta` (`json:"meta,omitempty"`) to `ext.Event` and recorded `tunnel.open`, `tunnel.connect`, `tunnel.close`, `tunnel.revoke`, and `tunnel.denied` events with `tunnel_id`, `jit_user`, `node`, `client_ip`, `reason`, `bytes_tx`, and `bytes_rx`, honoring `audit.fail_closed`.
  - **PostgreSQL `SSLRequest` local TLS termination**: `tunnelws` and `db-branch tunnel` terminate PostgreSQL `SSLRequest` locally using an ephemeral ECDSA certificate so `psql sslmode=require` / `prefer` work seamlessly over loopback.
  - **Web Console, `direct_db_access`, seat admission & `trusted_proxies`**: added Branch **Tunnel** tab & Admin `/admin/tunnels` management page, `direct_db_access: false` UI hiding when DB `bind = "127.0.0.1"`, `console.trusted_proxies` right-to-left `X-Forwarded-For` stripping (`Server.ClientIP`), seat-limit check on tunnel creation (excluding `token:`/`anonymous`/`local` from seat counts), and `"tunnel"` in `DefaultListedModulesSetting`.

- **Fork a branch from a past point in time or GTID (#200)**: create an independent child branch from any recorded timestamp (`--at` / `at`) or GTID (`--gtid` / `gtid` with `--before`/`before` or `--after`, and optional `--line`/`line`) of a recorded MySQL 8.0+ branch without stopping or altering the parent branch, its data, or its history store (see [docs/branch-fork.md](docs/branch-fork.md)):
  - **REST API & OpenAPI**: extended `POST /v1/branches/{name}/fork` with `at`, `gtid`, `before`, `line`, and `dry_run` (returning HTTP `200` with the replay plan when `dry_run: true`, or HTTP `202` `branch.fork` otherwise; incomplete child branches and ZFS datasets are automatically cleaned up if replay fails; child defaults to `record: false` unless `record: true` or `history.record_all`).
  - **CLI & MCP**: added `--at`, `--gtid`, `--before`, `--after`, `--line`, `--record`, and `--dry-run` to `db-branch branch fork`, and `at`, `gtid`, `before`, `line`, and `record` to the `fork_branch` MCP tool.
  - **Web Console**: added **Open as new branch…** actions in the Transactions tab (both on individual transaction rows with before/after selection and beside **Restore to time**) with live dry-run preview before creating the branch.

## [0.6.0] - 2026-12-10

Cluster-wide engine default and per-base database configuration overrides (Raft Protocol 39), and PostgreSQL `CHECKPOINT` before live snapshots.

### Upgrade notes (read before upgrading)

- **Raft Protocol `38` → `39`** (`set_base_config` / `Base.ConfigOverride`): upgrade nodes one at a time, **followers first and the leader last**. **While the cluster mixes nodes on `38` and `39`**, engine-level config overrides (`config.mysql`, `config.mariadb`, `config.postgres` via `PUT /v1/settings/core`) continue working once nodes understand them, whereas per-base config override writes (`PUT /v1/bases/{name}/config`) return `503 cluster_upgrading` until every node is on Protocol `39` (and become usable as soon as all nodes are updated). **Do not downgrade to `0.5.x` (below Protocol `39`)** once nodes are upgraded and `set_base_config` entries have been written to the Raft log.

### Added

- **Cluster-wide engine default config overrides & per-base config overrides** (#195): configure custom server parameters globally per engine (`config.mysql`, `config.mariadb`, `config.postgres` in core settings) and per Base (`PUT /v1/bases/{name}/config`) via the API, CLI (`db-branch config engine ...`, `db-branch base config ...`, `db-branch branch config show`), and Web console, inherited automatically by all branches cloned, forked, restored, or upgraded from that Base. Precedence follows `fixed < profile < engine < base < module` (module options win with non-fatal warnings); PostgreSQL overrides are written to `db-branch.override.conf` and included at the end of `postgresql.conf`. Forbidden keys are rejected on save: db-branch-managed keys (such as `port`, `datadir` / `data_directory`, `innodb_buffer_pool_size` / `shared_buffers`, `performance_schema`), file or directory paths, options that load plugins/extensions or execute arbitrary code or commands, and option abbreviations—paired with binary dry-run validation (`mysqld --validate-config` / `--help --verbose`, `postgres -C`) and start-failure layer/line attribution (see [docs/config-override.md](docs/config-override.md)).

### Changed

- **PostgreSQL `CHECKPOINT` before live snapshots** (#194): `branch checkpoint`, live `branch fork`, and live `branch merge --dry-run` now issue a best-effort `CHECKPOINT;` on running PostgreSQL branches (30s timeout; failures or timeouts log a warning and proceed with the snapshot so checkpoint saving never breaks), cutting post-write restore WAL replay time (~8.2s → ~2.7s in cluster benchmarks, at up to ~+1s extra save time after writes and ~+0.02s when idle). MySQL and MariaDB are unchanged.

## [0.5.2] - 2026-12-10

Per-engine placement memory budgets with `MemAvailable` guard, lightweight MySQL/MariaDB branch defaults, performance benchmarks and node sizing guide, and developer refactoring/linting updates.

### Upgrade notes (read before upgrading)

- **No Raft Protocol change** (stays at `38`): upgrade nodes one at a time, followers first and the leader last, as usual.
- **MySQL / MariaDB `performance_schema` is now `OFF` by default** under the new default `branch.mysql_profile=light` and `branch.mysql_performance_schema=false` settings (saving ~230–280 MiB per MySQL branch without affecting throughput). Already-running branches keep their existing configuration until their next start (restart, resume, reset, restore, fork, or upgrade). If you rely on `performance_schema` or the `sys` schema, enable `branch.mysql_performance_schema=true` via `db-branch settings set core` or the Web console's Settings page; to restore all engine-default buffer and cache settings as well, set **both** `branch.mysql_profile=standard` and `branch.mysql_performance_schema=true`.
- **Per-engine placement memory estimates replace the flat `256 MiB` server overhead**: with `branch.memory_mb=128`, placement now estimates `288 MiB` for MySQL (`160 MiB` overhead) and `224 MiB` for MariaDB (`96 MiB` overhead) under `light` + `performance_schema=false` (or `576 MiB` with `448 MiB` overhead under `standard` + `performance_schema=true`), `192 MiB` for PostgreSQL (`64 MiB` overhead), and `branch.memory_mb` + manifest `memory_overhead_mb` (default `256 MiB`) for external runtime modules—fitting ~20 MySQL branches or ~31 PostgreSQL branches on a 12 GB node under default settings (up from ~15 previously). To override or restore explicit overhead values per engine, set `branch.mysql_overhead_mb`, `branch.mariadb_overhead_mb`, or `branch.postgres_overhead_mb` (clearing a key to empty returns to automatic profile-based values).

### Added

- **Performance benchmarks and node sizing guide (`docs/performance.md`)** (#187): added measured benchmarks for branch operations, ZFS ARC cache sharing, and node sizing tables across memory tiers and database engines.

### Changed

- **Per-engine branch memory estimation and `MemAvailable` guard for placement** (#190): replaced the flat `256 MiB` server overhead (`384 MiB` total at `branch.memory_mb=128`) with `branch.memory_mb` plus a per-engine overhead (`448 MiB` / `576 MiB` total for MySQL and MariaDB under engine defaults, lowered to `160 MiB` / `288 MiB` and `96 MiB` / `224 MiB` by #192; `64 MiB` / `192 MiB` total for PostgreSQL; manifest `memory_overhead_mb` or `256 MiB` fallback for external runtime modules). Added `branch.mysql_overhead_mb`, `branch.mariadb_overhead_mb`, and `branch.postgres_overhead_mb` settings, a `MemAvailable` safety check reserving `256 MiB` for the OS when node metrics are reported, and per-engine count/MiB breakdown in `503 no_capacity` errors. Combined with #192, a 12 GB node fits ~20 MySQL branches or ~31 PostgreSQL branches under default settings (vs. ~15 previously).
- **Lightweight MySQL / MariaDB branch memory profile (`branch.mysql_profile`, default `light`) and `performance_schema` toggle (`branch.mysql_performance_schema`, default `false`)** (#192): sets `performance_schema=OFF`, `innodb_log_buffer_size=16M`, `key_buffer_size=1M`, `table_open_cache=400`, `table_definition_cache=400`, `thread_cache_size=8` (plus `aria_pagecache_buffer_size=8M` on MariaDB and `innodb_buffer_pool_chunk_size=<branch.memory_mb>M` on MySQL 5.7+ when `< 128M`), and `Environment=MALLOC_ARENA_MAX=2` on `db-branch-mysqld@.service`, while keeping `innodb_buffer_pool_size` controlled by `branch.memory_mb`. Placement overhead estimates follow the active profile and `performance_schema` toggle automatically unless `branch.mysql_overhead_mb` / `branch.mariadb_overhead_mb` is explicitly set.
- **README logo banner** (#183, #186): replaced the text heading with a light-tiled logo banner (`docs/assets/logo-banner.svg`) readable in both light and dark themes.
- **Developer & CI tooling** (#189, #191, #184): refactored high-complexity functions (`gocognit <= 20`), enforced `gocognit` checks on new and modified code via `make lint` and CI (`golangci-lint` v2), and skipped heavy CI jobs on documentation-only changes.

## [0.5.1] - 2026-12-06

### Added

- **License expiration visibility in the Web console:** `Modules → License` now displays the license expiration date and remaining days (or `No expiry` for Free), highlights keys expiring within 30 days, explains the grace period end date and Free fallback when expired (databases never stop) with a one-line renewal hint, and shows an admin-only top banner when attention is needed.

## [0.5.0] - 2026-12-06

Browser OAuth 2.1 authentication (Authorization Code + PKCE + Dynamic Client Registration) for MCP clients at `/v1/mcp`.

### Upgrade notes (read before upgrading)

- **Raft Protocol `37` → `38`** (`register_oauth_client`, `issue_oauth_code`, `consume_oauth_code`, `create_oauth_grant`, `rotate_oauth_grant`, `revoke_oauth_grant`, `revoke_oauth_owner`, `sweep_oauth`): upgrade nodes one at a time, **followers first and the leader last**, as usual. **While the nodes are mixed (some on `37`, some on `38`)**, existing API tokens and sessions continue working, while new OAuth client registrations, code issuance/exchange, refresh rotations, and revocations answer `503 cluster_upgrading` / `temporarily_unavailable` until every node is on Protocol `38`.
- **No downgrade below Protocol `38` once upgraded:** once the cluster records Protocol `38` operations in the Raft log, do not downgrade a node to an older release. Older nodes cannot apply or replay the new OAuth log commands or snapshots.
- **Reverse-proxy deployments (optional):** set `console.public_url` (setting key `console.public_url` or config `console.public_url`) if clients reach `/v1/mcp` through an external load balancer or hostname not listed on the cluster nodes. Without `console.public_url`, the OAuth issuer and resource URL are derived from the validated request `Host` restricted to cluster node names, node addresses, and loopback hosts.

### Added

- **OAuth 2.1 server for `/v1/mcp`** with RFC 9728 protected resource metadata (`/.well-known/oauth-protected-resource`, `/.well-known/oauth-protected-resource/v1/mcp`), RFC 8414 authorization server metadata (`/.well-known/oauth-authorization-server`), RFC 7591 Dynamic Client Registration (`POST /oauth/register`), PKCE `S256` authorization (`GET /oauth/authorize`, `/oauth/consent`, `GET`/`POST /v1/oauth/consent`), token exchange and rotating refresh tokens (`POST /oauth/token`), and RFC 7009 revocation (`POST /oauth/revoke`).
- **Console consent UI (`/oauth/consent`)** reusing console password sign-in and configured `auth` module SSO (so seat limits, `allowed_domains`, and `sso_only` are enforced automatically).
- **Short refresh-token reuse grace window (30s):** concurrent refreshes using the immediately preceding refresh token within 30 seconds of rotation receive `invalid_grant` without invalidating the active session; reuse outside that window revokes the grant family and writes `oauth.token.reuse` / `oauth.token.revoke` audit events.
- **Unified MCP access list in `Account → MCP access`:** authorized OAuth grants (`OAuth: <client>`) are listed and revocable alongside personal `dbb_...` API tokens, and user removal/disablement revokes their OAuth grants too.

## [0.4.12] - 2026-12-06

Fixes found by checking the Community, Free, Team and Business editions end to end (seat limits, licence changes, the console's Modules page).

### Upgrade notes (read before upgrading)

- **No Raft Protocol change** (stays at `37`): upgrade nodes one at a time, followers first and the leader last, as usual.
- **Update the modules to `0.1.10` after the core.** Re-enabling a user (`disabled: false`), clearing a name or `must_change: false` through the `auth` module needs both the core `0.4.12` and modules built against it; with older modules the core behaves as before.

### Fixed

- **A module could not set a user field back to false or empty** (`PATCH /v1/ext/auth/users/{email}` with `{"disabled": false}` answered `200` but the user stayed disabled). The plugin RPC now sends explicit flags for these fields.
- **Licence and settings changes reach the modules at once**, instead of up to 5 seconds later, and a module whose configuration failed is configured again on the next change: putting back the same Business key after a Free or Team key turns `audit` on again (it stayed off).
- **The console's Modules page no longer shows `audit` as usable on Free or Team**, the Free text says `audit` needs Business, and a key with its own `max_users` shows that number ("Team · up to 2 people").
- **A wrong password gives `invalid credentials`** without an internal message, and asking for `record: true` without the `history` module no longer says "invalid name".
- **The seat-limit error names the plans that add people** (Team: 20, Business: no limit).

## [0.4.11] - 2026-12-05

The Branch page of the console is easier to read: SQL, Checkpoints and Transactions are tabs, and the Branch's own Reset and Delete moved away from the checkpoint list.

### Upgrade notes (read before upgrading)

- **No Raft Protocol change** (stays at `37`): upgrade nodes one at a time, followers first and the leader last, as usual.
- **The modules stay at `0.1.9`.** Only the web console changed.

### Changed

- **SQL, Checkpoints and Transactions are tabs on the Branch page** (the user page's Branch card and the admin Branch page), in that order, SQL first. Only the tabs that apply are shown (Transactions only for a recorded Branch with the `history` module), the chosen tab is remembered per Branch, and switching tabs keeps typed SQL and an open restore.
- **The Branch's Reset and Delete moved to the row of Branch actions at the top** (next to Copy URL, Fork, Pause and Extend), so they are no longer next to a checkpoint's Delete.
- **"Restore to a time" moved from Checkpoints to the Transactions tab**, with a heading, a short explanation and the recorded range. A Branch with nothing recorded yet shows an empty state instead of the field.
- **Each transaction row has one "Restore here…" button**, which asks whether to go to just before or just after it and shows the same dry-run preview.
- The history line chooser shows only the lines in the graph and uses the graph's names ("line N"), and is hidden when there is one line. The text under the graph says what to select, and the selected checkpoint is highlighted in the list instead of being shown twice.
- After saving or restoring, Checkpoints and Transactions reload at once instead of on the next 15-second refresh.

## [0.4.10] - 2026-12-05

Fixes found by the Keycloak SSO check: a saved licence key that is not valid no longer stops sign-in, and four smaller SSO and API fixes.

### Upgrade notes (read before upgrading)

- **No Raft Protocol change** (stays at `37`): upgrade nodes one at a time, followers first and the leader last, as usual.
- **The modules need `0.1.9`**: update the core first on every node, then the modules (`auth`, `audit`, `history`, `fsx`). The modules `0.1.9` depend on this core (`db-branch (>= 0.4.10)`).
- **Mixed versions**: an older module with this core still stops on an invalid key (the console reports Free, and the built-in `admin` still signs in); a `0.1.9` module needs this core, because it uses `ext.ErrSSORequired` and several cookies in one `Set-Cookie`. Update both to get the fixes.

### Fixed

- **A saved licence key that is not valid no longer stops sign-in; it is treated as Free.** A key whose signature does not verify (for example one issued under another root), a broken key, or a key expired past its grace period used to leave the `auth` module unable to sign anyone in, which was worse than having no key (Free, 5 people). Such a key now gives Free and nothing more: 5 people (a sixth new person gets `403 seat_limit`; the built-in `admin` always signs in), no audit log. `GET /v1/license` answers `configured: true` with a Free report whose `invalid` says why, and the console shows "The saved key is not valid, so db-branch runs as Free" on the License card and in a banner. A key in its grace period keeps working as before. The seat count of a key expired past its grace period is Free's too. Needs the modules released with this version (`auth`, `audit`, `history`, `fsx`: `licensing.Checker` returns Free for such a key).
- **Password sign-in refused by `sso_only` says so.** The console showed "Wrong user name or password" for an internal message; the API now answers `401 sso_required` ("Password sign-in is turned off. Sign in with SSO.", translated in the console). New `ext.ErrSSORequired` (carried across the module boundary).
- **`?node=` naming a node that is not in the cluster answers `404 node_not_found`** instead of `500 internal error`.
- **Signing out of the console ends the SSO session too.** A person who signed in with SSO is sent on to `/v1/ext/auth/sso/logout` after the console's own sign-out (RP-initiated logout; the module passes `id_token_hint`, so the provider does not ask to confirm). A password sign-in signs out as before. A module may now set several of its own cookies in one response (one per line in `Set-Cookie`).

## [0.4.9] - 2026-12-05

Fixes the licence's count of people: a person who is deleted or disabled gave no seat back.

### Upgrade notes (read before upgrading)

- **No Raft Protocol change** (stays at `37`): upgrade nodes one at a time, followers first and the leader last, as usual. Nothing else changes while the cluster mixes `0.4.8` and `0.4.9` nodes.
- **The modules stay at `0.1.8`**: no module needs to be updated.
- People who were deleted before this fix stay in the ledger until their 30 days are over; no action is needed.

### Fixed

- **A person who is deleted or disabled no longer counts against the licence.** The seat ledger kept everyone who had signed in during the last 30 days, so a deleted test user went on using a seat (a cluster with three accounts showed `used 6 / limit 5`, `over`). Deleting a console user, disabling one, and deleting an `auth` module user now remove the person from the ledger at once; a person who signs in again is counted again. No Raft change (the ledger scope is rewritten with `put_settings`; Protocol stays `37`). A sign-in recorded at the very moment of a release can be lost, and that person is then counted again at their next sign-in. People who were deleted before this fix leave the count when their 30 days are over.

## [0.4.8] - 2026-12-05

Licenses are priced by people instead of nodes: Free (no key) 5 people, Team 20, Business no limit; the 30-day trial is replaced by Free; the audit log is Business only.

### Upgrade notes (read before upgrading)

- **Raft Protocol `36` → `37`** (`touch_seat`): upgrade nodes one at a time, **followers first and the leader last**, as usual. **While the nodes are mixed (some on `36`, some on `37`) the people limit does not take effect**: the ledger of people who signed in is not written until every node is on Protocol `37` (it fails open, so nobody is refused or locked out), and a command that needs `37` answers `503 cluster_upgrading` meanwhile. Nothing else changes while the cluster mixes versions. **Once the cluster is on `37`, do not go back to an older version**: an older node cannot read the ledger commands in the log (it skips them as unknown) and does not know the people limit. See `docs/license-seats.md`.
- **The ledger starts empty after the update.** A person is counted from their first sign-in after the update. On a cluster without a key that has more than five accounts, the first five to sign in take the seats and the sixth person's first sign-in is refused (with the reason); the built-in `admin` and anyone already counted always get in. Enter a Team or Business key, or wait for people to drop out of the 30-day window.
- **A cluster in its 30-day trial keeps every paid feature**: it runs as Free after the update. The audit log is the exception: it is Business only, so an installed `audit` module stops recording new events on Free or Team (sign-in and everything else keep working; past records stay readable, verifiable and exportable). Modules built before Free keep running because the agent still passes `_trial`; update them with the core.

### Changed

- **Licenses are now priced by people, not by nodes** (2026-12-05). Every plan includes `auth`, `history` and `fsx` and any number of nodes; **`audit` (the audit log) is Business only**: on Free or Team an installed `audit` module stops recording new events (the reason is logged and shown on the module), while sign-in and everything else keep working, past records stay readable, verifiable and exportable, and `audit.fail_closed` only takes effect with a valid Business licence and a running audit module (it never refuses a change on Free, Team or an expired key); the plans differ in how many people use the paid modules: **Free (no key) 5, Team 20, Business no limit**. A person is someone who signed in to the console during the last 30 days; the built-in `admin`, API tokens (CI and other machine principals) and database connections to branches are not counted. A core without a paid module is unlimited and counts nobody, as before.
- **Without a key the paid modules work for up to five people, with no end**: **the 30-day trial is removed** and replaced by Free (`license.Free()`; `GET /v1/license` reports `"free": true`, `trial` is gone). The trial start (`domain.TrialStore`, the `_license` settings scope, `Service.StartTrial`), `license.Trial` and `license.TrialDays` are deleted; `start_trial` entries already in a cluster's Raft log are skipped. A cluster that was in its trial keeps every paid feature after the update: it simply runs as Free. The console no longer shows trial days. The agent still passes today's date as `_trial` so that modules built before Free keep running until they are updated.
- **When the limit is reached, signing in is never stopped for people already counted, or for the built-in `admin`.** Only a new person is refused, with `403 seat_limit` and the reason: creating a user (`POST /v1/users`, the auth module, first SSO sign-in) and the first sign-in of a person who is not counted yet. If the ledger cannot be read, nobody is refused. The console shows a banner and "People n / m" in Modules → License.
- `GET /v1/license` returns `seats` (`used`, `limit`, `window_days`, `over`; `limit` 0 is no limit). Licenses gain `max_users` (0: the plan's default); old keys keep working without being reissued.
- **The number of nodes is no longer limited**: `max_nodes` in a key is read and ignored, `State` never returns `over_nodes`, and `license.PlanNodes` is deprecated (always 0). Existing keys are not reissued. Every plan has every feature (`planFeatures` stays, equal for all plans); a `lite` key counts as Team (20 people). `FeatureMasking` and `FeatureDiff` remain opt-in and discontinued.

## [0.4.7] - 2026-12-05

Security and reliability release hardening base SQL execution and dump loading, isolating module execution privileges by manifest, binding runtime signing keys to their engines, preventing admin lockouts and agent module-sync restart loops, and discontinuing the `anon`, `greenmask`, `greenmask-mysql`, `masking`, and `diff` modules.

### Upgrade notes (read before upgrading)

- **No Raft Protocol change** (stays at `36`): upgrade nodes one at a time, followers first and the leader last (`Settings → Updates` in the console, `db-branch update apply 0.4.7`, or `apt update && apt upgrade` on each node). Once every node is on `0.4.6` or later (Protocol `36`), do not downgrade below `0.4.6`.
- **Service user requirement**: the agent expects the unprivileged `db-branch` system user to exist on each node (created automatically by the package). If it cannot be resolved or resolves to `root`, loading a dump or running SQL on a base fails instead of falling back to `root`.
- **Module privilege manifests and runtime key binding**: modules without a `<binary>.module.json` manifest continue to start as `root` for backward compatibility (logging a warning on every start) until their package ships one. Existing external runtime modules installed from `.deb` have no `.source.json` and load as before; any downloaded runtime module whose `.source.json` is unreadable or names a different key than `manifest.json` no longer loads until reinstalled (`db-branch module remove` then `install`).
- **Discontinued modules (`anon`, `greenmask`, `greenmask-mysql`, `masking`, `diff`)**: existing installations continue running and `db-branch module remove <name>` still works, while new installs (`db-branch module install` / `POST /v1/modules`) fail with `410 module_discontinued` and newly added cluster nodes do not install them. Run `db-branch module remove <name>` before growing the cluster if they are no longer needed. (`fsx` remains offered.)

### Removed

- **The `anon`, `greenmask`, `greenmask-mysql`, `masking` and `diff` modules are no longer offered** (2026-12-04). The project now ships `audit`, `auth`, `history`, `fsx`, `proxysql` and external runtime modules (ClickHouse, MongoDB). Their packages (`db-branch-anon`, `db-branch-greenmask`, `db-branch-greenmask-mysql`, `db-branch-masking`, `db-branch-diff`) are left out of the APT index starting with `0.4.7` (`scripts/apt-discontinued-packages`: `apt-restore-pool.sh` does not bring their published versions back and `apt-repo.sh` never indexes them). A machine that has one installed keeps it and keeps working; `apt update` does not fail. A node added to the cluster later does not get a discontinued module (it is no longer in the index; the agent no longer tries to install it), and a package installed by hand is not adopted into the cluster record, so `db-branch module remove` it before growing the cluster if you do not need it. A licence key that names one of these modules is saved without enabling it (`Verify` lists it as unavailable). To mask data, load a masked dump (`db-branch base create --dump`); see `docs/masking.md`.
- The extension points in `pkg/ext` (`Masker`, `MaskPolicy`, `Storage`, ...) and the `license.FeatureMasking` / `license.FeatureDiff` constants stay as part of the 1.0 public contract; no module bundled with the project uses `Masker` or `MaskPolicy` any more, and the plan descriptions no longer mention masking or diff.

### Deprecated

- **New installs of a discontinued module are refused**: `db-branch module install <name>` and `POST /v1/modules` answer `410 module_discontinued` with the reason and record nothing. `db-branch module list` shows `(discontinued)` and the console shows a "Discontinued" badge on an installed one (with no Enable button); a discontinued module never appears in `available`, even when `modules.listed` is `*`. `db-branch module remove <name>` works as before.

### Fixed

- **An invalid or expired license, or an auth module that stops answering, no longer locks the administrator out**: the built-in `admin` signs in with its password, and reaches License, Modules and Users, whatever the state of the auth module (invalid or expired license, `Configure` failing, process gone or hung, SSO only). Only a module that fails to *answer* is skipped, and only for the built-in `admin`: a module's refusal (SSO only, a domain list, a disabled account) still holds, and module users, SSO users and tokens are never let in by it. The sign-in is audited as `auth.login` on `auth/builtin-fallback`, a warning is logged, and the console shows a banner with a link to the License card. Calls to a module on the sign-in and authorization path now stop after 10 seconds, so a hung module no longer hangs the console. `user.*` actions work for the built-in admin on a node that lacks a module, and replacing the license (`license.write`) is not refused when the audit log cannot record it. See `docs/license-lockout.md`.
- **A restarting agent no longer installs or removes module packages from a stale record (restart loop)**: a node that had just started read the cluster's module record from its last snapshot, which can be older than what the cluster decided (for example a module removed since). It installed or removed packages to match, the package script restarted the agent, and the next start did the same: every node restarted every few seconds and no leader was elected. Module sync and adoption now wait until the node has caught up with the cluster's log (the leader once its log is applied; a follower once it hears the leader and has applied what the leader committed).

### Security

- **Modules no longer all run as root**: a module now declares the privilege it needs, and the agent starts it as that account. A package ships `<binary>.module.json` next to the module binary: `{"privilege": "root"}` keeps root; `"service"` runs the module as the database service user `db-branch` (for a module that works on a branch's data, such as a masker or a diff); `"isolated"` runs it as an account of its own, `db-branch-mod-<name>`, created the first time it is needed (for one that needs only the agent's RPC and the network). Modules outside root start with no supplementary groups (not `db-branch-admin`), `PATH` only, and working directory `/`; the module's directory under `/var/lib/db-branch/modules` is re-owned to the account it runs as. A module that needs more privilege than its manifest gives it (`ext.Module.Privilege`) is stopped with the reason; an invalid manifest, or an account that cannot be had, stops that module from starting instead of running it as root. A module without a manifest still runs as root, with a warning in the log on every start, until its package ships one. This limits what a bug in a module that handles administrator-written input (a masker, a diff) can reach. The bundled `db-branch-proxysql` module declares `root`. See `docs/modules.md`.
- **A runtime module's signing key is bound to its engine**: the key an administrator approved at install (`.source.json`) must be the key that signed `manifest.json`. A key trusted for another engine can no longer vouch for it, and removing the signature of a module installed with a key no longer lets it load when unsigned runtimes are allowed. A module installed from a `.deb` has no `.source.json` and loads as before; one whose `.source.json` is unreadable, or names another key than the signature, no longer loads (remove it with `db-branch module remove` and install it again).
- **Base SQL execution and dump loading run as the database service user**: Fixed a path where SQL executed on a base or loaded from a dump (which requires administrator API privileges) allowed database client commands to run as `root` on the node. Loading a dump (`base create --dump`, source dumps) and running SQL on a base (`POST /v1/bases/{name}/sql`, `base create-sample`) now run the `psql` / `mysql` / `mariadb` client as the unprivileged `db-branch` service user (with supplementary groups dropped), and fail instead of falling back to `root` if that user cannot be resolved.

## [0.4.6] - 2026-12-03

Adds MariaDB LTS runtime, branching, and ProxySQL routing support, PostgreSQL runtime add-on extensions, cluster-wide synchronization and capability-driven console support for external runtime modules, security hardening for PostgreSQL/MariaDB/external runtime modules, and runtime socket/DSN fixes for external engines.

### Upgrade notes (read before upgrading)

- **Raft Protocol `33` → `36`** (`34`: PostgreSQL extensions, `35`: cluster-synced external runtime modules, `36`: MariaDB): upgrade nodes one at a time, followers first and the leader last (`Settings → Updates` in the console, `db-branch update apply 0.4.6`, or `apt update && apt upgrade` on each node). Existing MySQL and PostgreSQL bases, branches, database connections, and leader failovers continue working while the cluster mixes `0.4.5` and `0.4.6`.
- **Behavior until every node is on `0.4.6` (Protocol `36`)**:
  - **PostgreSQL extensions (`PG-EXT`, Protocol `34`)**: `add_runtime_extension`, `remove_runtime_extension`, `put_runtime_extension_artifacts`, and `delete_runtime_extension_artifacts` require Protocol `34` across the cluster. While mixed-protocol nodes (`<= 33`, e.g. `0.4.5`) remain, `POST /v1/runtimes/{engine}/{version}/extensions` and `DELETE /v1/runtimes/{engine}/{version}/extensions/{name}` on a `0.4.6` node are refused cleanly with `503 cluster_upgrading` (`db-branch runtime extension install|remove` fails cleanly) without forwarding to an older leader or modifying nodes (calling a `0.4.5` node directly returns `404`).
  - **Cluster-synced external runtime modules (`RT-MODCLUSTER`, Protocol `35`)**: while any node in the cluster runs Protocol `34` or earlier (`0.4.5` / pre-`RT-MODCLUSTER`), cluster-wide installs, upgrades, and removals of external runtime modules (`POST /v1/modules/runtime`, `DELETE /v1/modules/rt-<engine>`) are refused cleanly with `503 cluster_upgrading` without partial writes, and `db-branch module install github.com/...` refuses before fetching assets (exit code `4`, naming the older node's protocol).
  - **MariaDB (`mariadb@<version>`, Protocol `36`)**: `0.4.5` nodes reject `"mariadb"` when decoding `RuntimeRef` in Raft commands and snapshots, so Raft commands and artifacts carrying MariaDB (`add_runtime`, `remove_runtime`, `put_runtime_artifacts`, `delete_runtime_artifacts`, `insert_base`, `put_base`, `insert_branch`, `put_branch`) require Protocol `36`. While any `0.4.5` node remains in the cluster, installing MariaDB runtimes (`POST /v1/runtimes` / `db-branch runtime install mariadb@...`) or creating MariaDB bases or sample bases (`POST /v1/bases`, `POST /v1/bases/sample`) on a `0.4.6` node is refused cleanly with `503 cluster_upgrading` without writing `"mariadb"` entries to Raft or disrupting `0.4.5` nodes (calling a `0.4.5` node directly returns `400 invalid_input` / unknown engine).
- **No downgrade**: once every node speaks Protocol `36`, do not downgrade any node below `0.4.6`.

### Security

- **PostgreSQL branch command execution fix (incomplete fix for GHSA-6qgp-qcm9-h33j)**: Fixed a path in PostgreSQL branches (`v0.2.7`–`v0.4.5`) where a branch owner could execute commands on the node. Fixed in `v0.4.6`.
- **PostGIS is no longer marked `trusted`**: branch logins can no longer run the PostGIS extension scripts with elevated rights. Runtimes that already carry the old `trusted = true` line in `postgis*.control` are corrected when an instance starts. A PostGIS that was already created on a base keeps working in its branches.
- **Stricter authorization for cluster-wide runtime module registration**: `POST /v1/modules/runtime` is now accepted only on a node's local socket (root or `db-branch-admin`). Remote API tokens, console sessions and requests forwarded between nodes are refused with `403 socket_only`. Run `sudo db-branch module install github:<owner>/<repo>` on a cluster node; the remote `--server` form now explains this.
- **MariaDB branch logins are granted data privileges per database instead of `ON *.*`**: MariaDB has no `partial_revokes`, so a branch login could still reach the `mysql` system schema. Branch logins now get their privileges on each existing user database and on a set of name patterns that match every ASCII database name except `mysql`, so the login can still create and use new databases. Starting an existing branch takes back any earlier global grant. MySQL branches are unchanged. A database a login creates with a name that starts with a non-ASCII character is not usable until the login is re-created (restart the branch); the databases that exist at that point are granted individually.

### Changed

- **PostGIS must be created by an admin on the base**: `CREATE EXTENSION postgis` (and `postgis_topology`, `postgis_raster`) by a branch login now fails with `permission denied`. Run it on the base (`base sql`, as the superuser) before the snapshot; branches inherit it. `pgvector` and `hypopg` stay trusted.
- Added official X account (`@db_branch1`) links to `README.md` and `SUPPORT.md` (`SOCIAL-X`), and documented in `docs/modules.md` that any future ProxySQL query-text inspection showing full statements with literal values will require a separate permission (such as `ext.proxysql.read_sql`) rather than `ext.proxysql.read`.

### Added

- **ProxySQL routing for MariaDB branches**: `connect --proxy` / `?via=proxy`, `route user add`, `/*db_branch='name'*/` comment routing and the console's ProxySQL screen now work for MariaDB 10.11 / 11.4 / 11.8 / 12.3 as they do for MySQL. MariaDB shares ProxySQL's `mysql_*` tables and port 6033 (hostgroups derive from the branch name, so MySQL and MariaDB branches in one ProxySQL never mix). Branch logins on MariaDB are created with `mysql_native_password` explicitly; `route user add` refuses, with the reason, a MariaDB account that uses another plugin (`ed25519`, `unix_socket`, `gssapi`) because ProxySQL logs in to backends by `mysql_native_password` only (checked on the node that holds the default branch). No Raft protocol change; during a rolling upgrade, nodes not yet on this version leave MariaDB branches out of their ProxySQL config, so upgrade all nodes before relying on it.
- **Cluster-wide external runtime modules (`RT-MODCLUSTER`)**: Removed the Experimental single-node limitation for external runtime modules (such as ClickHouse and MongoDB):
  - **Cluster-synced install, upgrade, and removal**: `db-branch module install github.com/...` and `POST /v1/modules/runtime` verify Ed25519 signatures and per-architecture SHA-256 digests across cluster node architectures and commit the `ModuleSpec` (`source: "github"`) to Raft (Protocol `35`). Nodes fetch verified archives from the leader's cache (`/internal/v1/module-artifacts/{name}/{version}`), re-verify signatures and digests locally, restart automatically when runtime modules change, and report loaded versions via `Node.RuntimeModules` heartbeats. Removal while any base or branch uses the engine is refused (`409 in_use`).
  - **Placement, ZFS replication, and failover**: Base/branch placement (`Placement.Engine`), replica node selection (`SetReplicaNodes`), `base replicate` (with `EngineSpec.ZFSProps`), and lost-branch recreation (`PlaceRecreate`) restrict external engines to healthy nodes that have the corresponding runtime module loaded (`holders[].state = "skipped"` otherwise, excluded from `dbbranch_base_replicas_missing`).
  - **Capability-driven Web console & DSN formatting**: Engine pickers, branch/base creation, connection panels (without hardcoding `mysql` / ProxySQL), checkpoint merging, SQL runner, in-place upgrades, and scheduled refresh (`source_dump`) adapt dynamically from `/v1/capabilities` `engines`, showing explicit unsupported notices with reasons where an engine lacks a capability; `EngineSpec.FormatDSN` is wired to the external runtime module's gRPC `FormatDSN` (with warning-logged fallback to the default DSN format).
  - **Graceful Raft decoding for unloaded engines**: `RuntimeRef.UnmarshalText` uses syntax-safe stored parsing (`ParseStored`) so follower or upgrading nodes can apply Raft snapshots and commands even before an external runtime module finishes loading.
- **PostgreSQL runtime add-on extensions (`PG-EXT`)**: Install, list, inspect, and remove popular PostgreSQL extensions (`pgvector`, `postgis`, `pg_cron`, `pg_partman`, `pgaudit`, `hypopg`, `pg_repack`, `timescaledb` Apache-2.0 `+dfsg` build on PG 17/18) at runtime via CLI (`db-branch runtime extension available|list|install|remove`), HTTP API (`/v1/runtimes/{engine}/{version}/extensions...`), and Web Console (`Cluster` Engines panel):
  - **PGDG package & dependency resolution**: Resolves extension `.deb` archives (`InRelease` OpenPGP-verified + SHA-256), PostGIS runtime dependencies (`libgeos-c1t64`, `libgeos*`, `libproj25`, `proj-data`), and `Depends: postgresql-<major>` compatibility filtering across `apt.postgresql.org` and `apt-archive.postgresql.org`.
  - **Pre-install symbol & ELF checks**: Verifies undefined non-weak symbols against the target runtime's `bin/postgres` (`CompatMissingSymbol` / `missing_symbol`) and shared-library dependencies (`elfcheck`), creates missing `update-alternatives` control links for PostGIS, and marks vetted extensions (`pgvector`, `hypopg`) `trusted = true` so branch non-superuser logins can run `CREATE EXTENSION`.
  - **Runtime config & safety guards**: Automatically manages `shared_preload_libraries` (`pg_stat_statements`, `pg_cron`, `pgaudit`, `timescaledb`) and `PROJ_DATA`/`PROJ_LIB`, reports running instances requiring a restart (`restart_required`), blocks removal across the cluster when any base or branch uses an extension (`409 in_use`), and verifies installed extensions before minor and major PostgreSQL upgrades.
- **MariaDB runtime / engine (`mariadb@<version>`)**: added `mariadb` as a first-class database engine (Protocol `36` in clusters) reusing the shared MySQL-family systemd/server manager while handling MariaDB-specific binaries (`mariadbd`, `mariadb`, `mariadb-admin`, `mariadb-check`, `mariadb-dump`, `mariadb-upgrade`, `mariadb-install-db`), `secure_file_priv` read-only directory handling, `--binary-mode --sandbox`, and data directory engine-mismatch protection:
  - **Active LTS series & cryptographic verification**: supports non-EOL MariaDB LTS series (`10.11`, `11.4`, `11.8`, `12.3`) on `x86_64` (`amd64`, rejecting `arm64` with `unsupported_arch`), bundling one verified entry per series in `runtimes.json` for air-gap installs (`10.11.20`, `11.4.14`, `11.8.10`, `12.3.4`) and resolving arbitrary GA patch versions via `downloads.mariadb.org/rest-api/mariadb` + `archive.mariadb.org` detached `.asc` verification against the pinned MariaDB Signing Key (`177F4010FE56CA3336300305F1656F24C74CD1D8`).
  - **Bases, branches, sample data, upgrades, CLI, and Console**: supports empty/dump/external-dump/sample bases (`max_recursive_iterations`), branch create/reset/refresh/connect/SQL runner/in-series and cross-LTS upgrades (`mariadb-upgrade`), and explicit rejection for binary-log history recording and branch merge.

### Fixed

- **External runtime module socket directory permissions**: kept `/run/db-branch-rt` and `/run/db-branch-rt/<engine>` parent directories `0755` while keeping per-instance `<id>` directories `0750` (shipping `/usr/lib/tmpfiles.d/db-branch.conf` and repairing existing `0750` directories in `postinst`) so unprivileged per-engine OS users can traverse to their own runtime socket directories.
- **Mixed-cluster safety for MariaDB and PostgreSQL extensions**: gated MariaDB Raft commands (`add_runtime`, `remove_runtime`, `put_runtime_artifacts`, `delete_runtime_artifacts`, `insert_base`, `put_base`, `insert_branch`, `put_branch`) behind Protocol `36` and guarded MariaDB and PostgreSQL extension HTTP endpoints before leader/node forwarding so mixed `0.4.5`/`0.4.6` clusters fail cleanly with `503 cluster_upgrading` instead of emitting undecodable Raft entries or `404`/`400` responses.

## [0.4.5] - 2026-12-02

Adds arbitrary minor-version runtime resolution from verified upstream catalogs, pre-install ELF compatibility checks, cluster-wide ProxySQL monitoring, point-in-time history restore in the CLI and console, GA audit/auth enhancements, and release checksum/build-from-source documentation.

### Upgrade notes (read before upgrading)

- **Raft Protocol `32` → `33`**: upgrade nodes one at a time, followers first and the leader last (`Settings → Updates` in the console, `db-branch update apply 0.4.5`, or `apt update && apt upgrade` on each node). Existing branches, database connections, leader failovers, and installs of built-in runtimes (`runtimes.json`) continue working while the cluster mixes `0.4.4` and `0.4.5`.
- **Behavior until every node is on `0.4.5` (Protocol `33`)**: resolving and installing arbitrary upstream minor versions (`RT-ANYVER`, `put_runtime_artifacts` / `delete_runtime_artifacts`) requires Protocol `33` across the entire cluster. While any node remains on `0.4.4` (cluster Protocol `32`), `put_runtime_artifacts` is not written to the Raft log, `db-branch runtime install` for non-built-in versions fails cleanly (`runtime_unavailable`, rolling back any partial state on `0.4.5` nodes), and `0.4.4` nodes do not report `system.arch` in heartbeats (`db-branch runtime available` compatibility checks cover `0.4.5` nodes only until all nodes are updated). Once every node is on `0.4.5` and the cluster moves to Protocol `33`, do not downgrade a node to `0.4.4` or earlier.

### Added

- **Arbitrary minor version runtime installation (`RT-ANYVER`, Issue #23 A)**: `db-branch runtime install` / `POST /v1/runtimes` and `db-branch runtime available [mysql|postgres] [series]` / `GET /v1/runtimes/available` now resolve any published minor version within the supported major series (MySQL `5.6`, `5.7`, `8.0`, `8.4`, `9.x`; PostgreSQL `17`, `18`, `19`) directly from official upstream repositories while keeping the embedded catalog (`runtimes.json`) offline/air-gap capable:
  - **Cryptographic upstream verification**: PostgreSQL (`apt.postgresql.org` + `apt-archive.postgresql.org`) verifies `InRelease` signatures against the pinned PGDG OpenPGP key (`B97B0AFCAA1A47F044F244A07FCC7D46ACCC4CF8`) and SHA-256 digests in `Packages(.gz/.bz2)` before selecting `postgresql-<major>`, `postgresql-client-<major>`, and `libpq5` `.deb` packages; MySQL (`dev.mysql.com` + `downloads.mysql.com/archives`) verifies `.asc` detached signatures against the pinned Oracle MySQL Release Engineering keys (`BCA43417C3B485DD128EC6D4B7B3B788A8D3785C`, `859BE8D7C586F538430B19C2467B942D3A79BD29`, `A4A9406876FCBD3C456770C88C718D3B5072E1F5`) and tarball SHA-256 digests, selecting host glibc-compatible generic builds (`-minimal` preferred on amd64, `aarch64` on arm64 `8.0.31+`).
  - **Cluster leader resolution & Raft sharing (Protocol 33)**: The Raft leader resolves upstream artifacts across all cluster node platforms (`arch/distro`, with node system `arch` now reported in heartbeats) via `put_runtime_artifacts` / `delete_runtime_artifacts` and `/internal/v1/artifacts/{engine}/{version}/meta`, ensuring every follower downloads identical verified bytes and cleanly rolling back artifacts on failure.
  - **Concrete reasons, 4-part upgrades, and Web Console picker**: Surfacing `signature_invalid`, `upstream_unreachable`, `download_failed` (`502`), and `runtime_unavailable` (`422`) with concrete per-platform incompatibility reasons across CLI, API, and Web Console (`Cluster` Add Engine drawer with search box, engine/series filters, built-in badges, incompatible reasons, and upstream warnings; concise `NotInstalled` upgrade list; 4-part MySQL version comparison support such as `8.4.13.1` in `domain`, `upgrade.ts`, `sample.ts`, and demo backend).
- **Pre-install ELF compatibility check (`RT-ELF`)**: `db-branch runtime install` (`POST /v1/runtimes`) now inspects unpacked runtime ELF binaries and bundled shared libraries via `debug/elf` before marking an install complete, comparing required `GLIBC_*` / `GLIBCXX_*` / `CXXABI_*` versions against host `libc.so.6` / `libstdc++.so.6` `verdef` and verifying `DT_NEEDED` shared libraries against bundled `$ORIGIN` paths, compatibility links, `/etc/ld.so.cache`, and `ld.so` search paths. Incompatible builds fail cleanly without leaving partial files behind, returning structured reasons (`runtime_incompatible` and `RuntimeInstallResult` on the operation) with concrete missing libraries/versions, hints (such as OpenSSL 1.1 on Ubuntu 24.04+), and next-step guidance across CLI, API, and the Web Console (`Cluster` Engines panel, EN/JA). In clusters, all reachable nodes are checked and any failing node's name and reason are reported while rolling back the cluster runtime entry and newly unpacked files.
- **Cluster-wide ProxySQL view (console → ProxySQL)**: the `db-branch-proxysql` module serves a read-only page that shows every node's proxy at once: nodes up, queries per second, client connections, slow queries, servers not online, per-branch pool use, errors, queries and comment-rule hits, and the costliest statements across the cluster (refreshed every 5 s). Backed by `GET /v1/ext/proxysql/stats` and `GET /v1/ext/proxysql/cluster?nodes=`, authorized as `ext.proxysql.read`. No Raft or protocol change.
- **History CLI (`db-branch branch history`, `branch restore --gtid|--time --dry-run`)**: added `db-branch branch history <branch>` (`--line`, `--limit`, `--before`, `--inherited`) to list recorded transactions and extended `db-branch branch restore <branch>` with `--gtid`, `--time`, `--line`, and `--dry-run` for point-in-time restore and preview.
- **Console history time-restore, paging, and preview**: added history pagination beyond 200 transactions (`Load older`), a date/time restore form (`Restore to time`), and pre-restore dry-run previews (base checkpoint and replay count) in the Checkpoints panel (`checkpoints.tsx`).
- **Audit read self-auditing and Prometheus observability (`GA-AUDIT`)**:
  - Audited `GET /v1/ext/audit/events`, `/v1/ext/audit/events.csv`, and `/v1/ext/audit/verify` as `ext.audit.read` (`ext/audit/events`, `ext/audit/events.csv`, `ext/audit/verify`), including `attempt` recording under `audit.fail_closed`, while keeping `/ui/` and `/status` unaudited.
  - Added `ext.AuditFailClosedKey` (`_audit_fail_closed`) passed to modules via `Configurable.Configure`, and enforced `503 audit_unavailable` in `httpapi` when `audit.fail_closed=true` and `audit` is pending or reporting a load/start problem without an active `AuditSink`.
  - Exposed `audit` module `/status` metrics in `GET /v1/metrics`: `dbbranch_audit_dropped_total`, `dbbranch_audit_forward_failures_total{target="syslog|webhook"}`, `dbbranch_audit_verify_ok`, `dbbranch_audit_verify_entries`, and `dbbranch_audit_verify_timestamp_seconds`.
- **Module data & user change stamps (`GA-AUTH`)**: added `domain.UserStamper` / `domain.ModuleDataStamper`, change stamps in `raftstore` / `filestore` (`UsersStamp` / `ModuleDataStamp`), and `Stamp` RPC in `pkg/ext/plugin` so modules can cache snapshots in memory while reflecting multi-node changes immediately.
- **Build-from-source instructions and signed Release checksums**: added source build and APT signing key fingerprint verification (`packaging/apt-signing-key.fpr`) instructions to `README.md` (linked from `docs/distribution.md`), and attached `.deb` packages plus `SHA256SUMS` (and optional `SHA256SUMS.asc` signature via `scripts/sign-sha256sums.sh`) to GitHub Releases in `.github/workflows/release.yml`.

### Fixed

- **ProxySQL deleted-branch backends and statement labels**: after routing is received, ProxySQL backends and top statements for hostgroups whose branch no longer exists are labeled as deleted (`Deleted (hostgroup N)` / `削除済み`) instead of raw hostgroup numbers, and retained `OFFLINE_HARD` backends from deleted branches are excluded from the `Backends not online` outage count.
- **SSO failure auditing & renamed SSO user token revocation (`GA-AUTH`)**: recorded `/v1/ext/auth/sso/callback` failures (`status >= 400` or `sso_error` redirect, local or node-forwarded, GET or POST) to `AuditSink` (`auth.login` / `outcome=failed`), and revoked `X-Db-Branch-Revoke-Owner` personal tokens when deleting renamed SSO users (`DELETE /v1/ext/auth/users/{email}`).
- **Guard `dry_run` history restore requests by module capability**: CLI (`branch restore --dry-run`) and Console previews now inspect `GET /v1/ext/history/status` for `"restore_dry_run"` before sending `dry_run: true`, preventing older `history` modules (`<= 0.1.5`) from ignoring `dry_run` and executing a live restore.

## [0.4.4] - 2026-11-29

Fixes console updates that failed on single-node clusters, and keeps older modules from stalling the agent.

### Upgrade notes (read before upgrading)

- **No Raft Protocol change** (stays at `32`). Upgrade with Settings → Updates in the console, `db-branch update apply 0.4.4`, or `apt update && apt upgrade` on each node.
- **Single-node clusters**: an update from the console to `0.4.3` could end with "node did not report db-branch-proxysql 0.4.3 within 15m0s" although the packages were installed. Apply `0.4.4` the same way; it completes and the module records catch up. Branches and bases keep running during an update; only the node's API and console are unavailable for a few seconds.

### Fixed

- **The agent no longer stays stopped after several module packages are upgraded at once.** Each module package restarts the agent from its maintainer scripts (the `0.1.4` modules also in `postrm upgrade`), which could exceed systemd's default start limit (5 starts in 10 s). `db-branch.service` now sets `StartLimitIntervalSec=0`; a crash loop is still slowed by `RestartSec=5s`.

- **Prevent old modules (`0.1.4`) from stalling updates and isolate module startup/configure failures (`UPD-MODHANG`)**:
  - Fixed single-node `wireUpdates` omitting the node's running `Modules` and `ModuleProblems`, which caused single-node `update apply` rollouts upgrading modules (such as `db-branch-proxysql`) to fail with `"node did not report <pkg> <ver> within 15m0s"` and `/v1/updates` to show `nodes[0].modules = {}`.
  - Added `Info.HostStreams` capability negotiation in `pkg/ext/plugin` while keeping `Handshake.ProtocolVersion = 1` so older modules (such as `0.1.4`) are not offered newer broker streams like `UsersID`, eliminating `[ERR] plugin: plugin acceptAndServe error: timeout waiting for accept` logs and idle stream waits.
  - Added timeouts (`StartTimeout`, `ControlTimeout`, `moduleCallTimeout`, and context-aware `Remote.call`), parallelized module `Load`/`Start`/`Configure` with non-stacking in-flight guards and background `Start` retries, reported only working modules alongside `Load`/`Start` failures in `ModuleProblems`, and surfaced `ModuleProblems` in update rollout timeout errors.
  - Added dpkg `interest-noawait` triggers (`/usr/lib/db-branch/modules` and `db-branch-restart`) to `db-branch` and trigger awareness to `db-branch-proxysql` so upgrading core and modules in one transaction restarts `db-branch.service` once at the end instead of interrupting agent startup mid-load.

### Changed

- **Clarify cluster update wording (`UPD-WORDING`)**: verified on the live cluster that rolling updates (`db-branch update apply`) and package upgrades restart only `db-branch.service` while `db-branch-mysqld@*`, `db-branch-postgres@*`, `db-branch-rt@*`, and `proxysql.service` keep running without dropping direct or ProxySQL connections; updated the Settings → Updates confirmation and hint text (`en`/`ja`), CLI `update apply` output, `docs/updates.md`, and `api/openapi.yaml` to state that database servers keep running and only the updating node's API and console are briefly unavailable.

## [0.4.3] - 2026-11-29

The console's module list shows only the generally available modules (`audit`, `auth`, `history`, `proxysql`); others are marked beta.

### Upgrade notes (read before upgrading)

- **No Raft Protocol change** (stays at `32`). Upgrade with Settings → Updates in the console, `db-branch update apply 0.4.3`, or `apt update && apt upgrade` on each node.
- Modules you already use stay visible and keep working even when they are not in the list; they are only marked beta. To list every module again, run `db-branch settings set core modules.listed='*'`.

### Changed

- **Filter console & API module availability list and mark beta modules (`UX-MODLIST`)**: `GET /v1/modules` `available` and the Web Console Modules page now list only `audit,auth,history,proxysql` by default, configurable via the core `modules.listed` cluster setting (comma-separated module names or `*` for all; empty restores the default) without changing Raft protocol (`put_settings`). Already recorded/installed modules remain visible in `items`, license verification continues to inspect all APT packages, and `db-branch module install <name>` / `POST /v1/modules` continue to accept any valid module name. Modules outside the default four are marked with `beta: true` / `beta_available` in `GET /v1/modules`, a `Beta` / `ベータ` badge in the Web Console, and `(beta)` in `db-branch module list`.

## [0.4.2] - 2026-11-29

A one-click sample Base and guided tours for a fresh install, and console updates from `0.x` to `1.x` so that 1.0 can be applied from the console.

### Upgrade notes (read before upgrading)

- **No Raft Protocol change** (stays at `32`). Upgrade from `0.4.1` with Settings → Updates in the console, `db-branch update apply 0.4.2`, or `apt update && apt upgrade` on each node.
- **To apply 1.0 from the console later, upgrade to `0.4.2` first.** `0.4.1` and earlier treat `1.x` as a manual major update.
- While the cluster mixes `0.4.1` and `0.4.2`, a language change saved through a `0.4.1` node can clear the new "tour seen" flags of that user; the tour is then shown once more. Nothing else is affected.

### Added

- **Account menu tour launcher & expanded Portal user tour (`UX-TOUR`)**: moved the tour trigger into the account menu (**Take the tour** / **ツアーを開始**) on both the admin console and user Portal (removing the separate header/sidebar **Tour** button), allowed admins to launch the user Portal tour manually from the menu without auto-opening it, and upgraded the user Portal tour to dynamically guide users through creating a Branch, copying connection info, extending TTL, saving Checkpoints, and Reset/Delete (with dedicated guidance when no Base is available or `branch.create` is not permitted).
- **One-click sample Base & first-time admin guide tour (`UX-SAMPLE`)**: added embedded `shop` sample dataset (`mysql` / `postgres`), `POST /v1/bases/sample` (defaulting to MySQL 8.0 / PostgreSQL 18 series with optional `runtime` override so branches can immediately test `branch upgrade` to MySQL 8.4 / PostgreSQL 19), `db-branch base create-sample` (with `--runtime`), Web Console one-click sample creation (showing the target version and upgrade tip), and an interactive action-driven admin guide tour persisted per user in preferences (`admin_tour_seen` / `tour_seen`).
- **Console & CLI `0.x → 1.x` updates (`major0`)**: clusters on `0.x` can now apply `1.x` releases from Settings → Updates, `db-branch update`, and `POST /v1/updates`, upgrading `0.x` modules to `1.x` alongside the core (while keeping `1.x → 2.x` and `0.x → 2.x` manual) and displaying a confirmation warning to read the release upgrade notes.

## [0.4.1] - 2026-11-28

PostgreSQL 19 support and PostgreSQL major version upgrades for branches, plus authentication hardening and dependency cleanups.

### Upgrade notes (read before upgrading)

- **Raft Protocol `30` → `32`**: upgrade nodes one at a time, followers first and the leader last (Settings → Updates in the console, `db-branch update apply 0.4.1`, or `apt update && apt upgrade` on each node). Until every node runs `0.4.1`, PostgreSQL major upgrades of branches and the new password hash format are not used. Do not downgrade a node after the cluster has moved to protocol `32`: passwords re-hashed on login can no longer be verified by `0.4.0`.
- **Console password hashes move to Argon2id in PHC format**: existing hashes keep working and are re-hashed the next time each user logs in. No action is needed.
- **`POST /v1/auth/login` requires `Content-Type: application/json`** and answers `415 unsupported_media_type` otherwise. The console, CLI and MCP already send JSON; update scripts that post a form.
- **Cross-origin browser requests are refused**: cookie-authenticated requests that a browser marks as cross-site now answer `403 csrf_failed` (in addition to the existing `X-CSRF-Token` check). Requests with `Authorization: Bearer` are not affected. If you embed the console behind another origin, serve it from the same origin.

### Added

- **PostgreSQL 19**: `postgres@19.0` runtime for Ubuntu 24.04 / 26.04 on amd64 / arm64. PostgreSQL 18 and 17 move to `postgres@18.7` and `postgres@17.12`.
- **PostgreSQL major version upgrades of a branch**: `branch upgrade` now supports PostgreSQL major version upgrades (including jumping majors such as `17 -> 19` and `18 -> 19`) via `pg_upgrade --swap` (PostgreSQL 18+, `--link` on older versions), preserving encoding, locale, and data checksum settings (`pg_controldata`), checking target extensions (including `anon`), logical replication slots/subscriptions, object-count/database-size warnings, and `pg_upgrade --check` compatibility, scaling operation timeouts from object counts, reporting `pg_upgrade` progress stages, rolling back automatically via ZFS checkpoints on failure, and running `vacuumdb --analyze-in-stages --missing-stats-only` in the background while keeping the branch `ready` (`stats_updating`, `stats_warning`, Raft Protocol `31`).
- `ext.AtomicStore` (`Get` / `PutIfAbsent` / `Take`) for modules that need atomic, leader-forwarded state (used by the SSO module).

### Security

- Console passwords use Argon2id in PHC format (`m=19456,t=2,p=1`), with transparent re-hashing of legacy hashes on login (Raft Protocol `32`).
- `net/http.CrossOriginProtection` is added on cookie-authenticated routes as defense in depth next to `X-CSRF-Token`.
- `POST /v1/auth/login` only accepts JSON (prevents login CSRF).
- Key, serial and certificate generation errors in the cluster PKI are no longer ignored.

### Fixed

- PGDG catalog generation compares versions with Debian rules (pre-releases such as `18~rc1` sort before `18.0`).
- Client connection files (DataGrip, MySQL Workbench, Navicat, DBeaver) are built with an XML encoder and use standard RFC 4122 UUIDv5 values, so control characters in names no longer break the files.
- The SQL runner handles MySQL conditional comments (`/*! ... */`) and `--` comments correctly.
- HTTP clients for artifacts and the license service have timeouts.
- `publish-apt.py` uploads `Release` / `Release.gpg` after the package indexes.
- The console's live updates reconnect with exponential backoff instead of retrying in a tight loop.

### Changed

- Dependencies replace hand-written code: `golang.org/x/term` (password prompts), `github.com/danieljoos/wincred` (Windows credential store), `golang.org/x/mod/semver` (catalog version comparison), `github.com/cenkalti/backoff/v5` (retries), `github.com/google/uuid`. All are pure Go (no cgo) under MIT or BSD licenses.
- Authentication state reads are cached and invalidated immediately when the store changes.

## [0.4.0] - 2026-11-26

1.0 (GA) readiness release introducing multi-user OSS console accounts, DB client connection file export in the Web Console, 100% Japanese Web Console localization, console TLS 1.3 hardening, API/CLI/MCP 1.0 contract unification, and token/cluster security improvements.

### Upgrade notes (read before upgrading)

- **Raft Protocol `26` → `30`**: upgrade nodes one at a time, followers first and the leader last (`apt update && apt upgrade`), then run `db-branch module install proxysql` (and any other installed module) once every node is on `0.4.0` so the cluster record matches. Until every node is upgraded, operations that need the new protocol answer `503 cluster_upgrading`: adding or changing console users, logging out (the local session ends; log out again after the upgrade), service token base/team restrictions, and the new join-token rules. Do not downgrade a node after the cluster has moved to protocol `30`.
- **Console requires TLS 1.3**: clients and reverse proxies that only speak TLS 1.2 can no longer connect to the console port (`:7080`). Existing self-signed certificates valid for more than 825 days are regenerated on start: trust the new certificate again (it is served at `/tls.pem`). To use your own certificate, set `[console] tls_cert` and `tls_key`.
- **API action names (1.0 contract)**: `branch.pause` and `branch.resume` are now separate actions, and checkpoint and snapshot deletes are `branch.checkpoint.delete` and `base.snapshot.delete`. The old names are still accepted as aliases for now; update custom authorizers, token policies and scripts to the new names. List endpoints always return `next_cursor` (`null` on the last page), and an unsupported engine feature answers `409 feature_not_supported`.
- **`branches`-scope API tokens are narrower**: they can call branch endpoints and `metrics.read` only. Cluster, license, module, update and extension read endpoints now answer `403`; use an admin token for those. Personal tokens carry their owner's role, so a token can no longer do more than its owner.
- **`base mask` is hidden** from the CLI, public API, Web Console and MCP in this release. Snapshots you already published keep working.
- **Join tokens** are single-use and expire after 24 hours by default (`cluster.join_token_ttl`); create a new one with `db-branch cluster token` for each node you add.
- **Legacy branches without an owner ID** (created before owner IDs were recorded and not migrated automatically) can be managed by an admin only.
- **MCP**: the branch argument is now `branch`; `name` still works but is deprecated.

### Added

- **Unlimited Multi-User OSS Console Accounts**: Core (without the paid `auth` module) now supports creating and managing unlimited console users (`db-branch user add/list/enable/disable/remove/reset-password`, `/v1/users` API, and the Web Console **Users** page).
  - All OSS users have admin-equivalent privileges (roles, teams, SSO, and base access restrictions remain in paid modules), with personal API tokens, `must_change_password` support, protection against removing the last active user, and seamless account migration when enabling/disabling the paid `auth` module (Raft Protocol `30`).
- **DB Client Connection File Export**: Added the **Client file** tab in the Web Console connection panel to generate connection files/URLs for DBeaver (`.dbp`), Chat2DB (`.json`), DataGrip (`dataSources.xml` + JDBC URL), Navicat (`.ncx`), pgAdmin 4 (`servers.json`), MySQL Workbench (`connections.xml`), and TablePlus URLs, supporting both direct and ProxySQL endpoints.
- **Console TLS Configuration & Hot Reload**: Added `[console] tls_cert` and `tls_key` options in `config.toml` with zero-restart certificate reload on TLS handshakes and `/tls.pem`, enforced TLS 1.3 minimum, and capped self-signed certificate validity to 825 days (auto-regenerating existing certificates exceeding 825 days on startup).
- **Lean 4 Formal Authorization Verification**: Integrated Lean 4 formal authorization model and theorems under `formal/lean/`, Go differential and route/alias coverage tests, and CI `lean` verification job.
- **Storage & Branch UI Enhancements**: Improved Storage tree alignment and displayed branch age and storage usage in the Web Console.

### Security

- **API Token Scope & Lifecycle**:
  - Replaced the `branches` token scope denylist with an explicit allowlist, rejecting admin/extension read endpoints (`ext.<module>.read`, `license.read`, `cluster.read`, `module.read`, `update.read`, etc.) with `403` while keeping `metrics.read` allowed.
  - Propagated non-admin owner roles onto personal tokens (`OwnerRoles`, Raft Protocol `28`) to prevent privilege escalation.
  - Revoked personal tokens immediately when users are deleted, and added periodic GC for expired tokens.
  - Enforced base and team restrictions on service tokens (Raft Protocol `29`).
- **Node API & Join Token Hardening**: Blocked `socket_only` routes (`POST /v1/auth/reset`, `POST /v1/backups/restore`, `POST /v1/cluster/token`) on `/internal/v1/api/` mTLS forwarding, and made cluster join tokens single-use with configurable TTL (`cluster.join_token_ttl`, default `24h`, Raft Protocol `27`).
- **Authorization & Mixed-Cluster Hardening**:
  - Removed display-name fallback ownership matching for unmigrated legacy branches (admin-only).
  - Returned `503 cluster_upgrading` with pending revocation flushing on `POST /v1/auth/logout` when cluster protocol is below `24`.
  - Added real-time principal resolution (`PrincipalResolver`), branch extend policy (`BranchExtendPolicy`), branch sharing (`BranchSharer`), `BranchTTLCap`, creation race protection, and `base.upload?base` authorization alignment.

### Changed

- **1.0 API / CLI / OpenAPI / MCP Contract Unification**:
  - Updated `api/openapi.yaml` to `1.0.0`, unified `next_cursor: null` across all list endpoints (`/v1/backups`, `/v1/auth/methods`, `/v1/public/bases`, `/v1/modules`, etc.), separated `branch.pause` / `branch.resume` and dotted checkpoint/snapshot delete action names (`branch.checkpoint.delete`, `base.snapshot.delete`) while preserving legacy action aliases for compatibility.
  - Mapped `ErrUnsupportedEngine` to `409 feature_not_supported`, unified MCP branch arguments on `branch` (keeping `name` as a deprecated alias), and fixed `branch create --runtime -o json` double JSON output and `base` name validation.
  - Fixed `base mask` cluster forwarding and port reservation bugs, and temporarily hid `base mask` from the 1.0 CLI, public API, Web Console, and MCP surfaces (preserving internal interfaces).
- **Documentation Sync**: Updated `SECURITY.md` (`db-branch-admin` group), `README.md`, `SUPPORT.md`, `CHANGELOG.md`, and `docs/` for 1.0 GA consistency (clarifying Ubuntu 24.04 / 26.04 LTS support), and added automated documentation verification tests in `scripts/docs_test.go`.

### Fixed

- **Web Console Localization & GA Fixes**:
  - Completed 100% Japanese localization across the Web Console (error-code-based translation with unknown-error fallback, tour, dialogs, `ja-JP` date/time formatting, and mobile 390px layout fixes including the `Client file` tab).
  - Subscribed to `setting.updated` / `module.updated` SSE events, handled `401` session expiration cleanly, fixed `Extend` buttons adding to remaining TTL instead of shortening it, restored `Branches` navigation and action-based button gating for Maintainer roles, aligned plan feature labels with `pkg/ext/license`, fixed `must_change_password` reloads on Portal/Admin, fixed RFC 3986 scheme URL password masking, unified `license` spelling, and displayed detailed Japanese `403` messages.
- **MySQL Admin SQL Binlog Isolation**: Executed MySQL administrative SQL (`CreateUser`, `fixup`, etc.) with `sql_log_bin = 0` so administrative statements do not pollute `history` module binlogs.
- **Debian Maintainer Scripts**: Branched `postinst`, `prerm`, `postrm`, and `db-branch-proxysql` scripts by `$1` lifecycle action so `upgrade` does not stop `db-branch.service` in `prerm`, missing `config.toml` does not fail upgrades, and `purge` removes package-generated configuration while preserving `/var/lib/db-branch` and ZFS datasets.

## [0.3.1] - 2026-11-24

Patch release following `v0.3.0` with faster `branch merge`, SQL query / Web SQL runner fixes, module sync hardening, and CI/packaging reliability improvements.

### Performance

- **Faster Branch Line Merge (`F-03`)**: `sqlmerge` now skips row-by-row comparison for tables whose digest is unchanged, speeding up `branch merge`.

### Fixed

- **SQL Query & Web SQL Runner (`W-11`)**:
  - Fixed a `sqlquery` panic on empty or comment-only inputs and improved `CRLF`, line comment, nested block comment, and `RETURNING` detection.
  - Added optional `database` targeting for PostgreSQL and MySQL across `POST /v1/branches/{name}/query`, MCP `query`, and the Web SQL runner, with database name validation to prevent DSN parameter injection.
  - Fixed Web SQL runner statement splitting for PostgreSQL JSONB `#` operators, dollar-quoted strings, trailing backslashes, and nested comments, and added **Stop** / unmount cancellation.
- **Module Sync & Rolling Upgrade (`F-04`)**:
  - Prevented downgrading installed packages that are already ahead of the cluster record during module sync and rolling updates.
  - Serialized `apt-get` / `apt-cache` operations via a context-aware semaphore to avoid lock contention.
  - Added bounded exponential backoff (1m to 30m) on module sync failures, along with SSE/notification events and `dbbranch_module_problem` metrics.
- **Restore & Merge Guidance (`F-05`)**: Clarified `branch restore` checkpoint behavior in documentation/UI and aligned `branch merge` error messages when no changes exist past the common ancestor.
- **CI & Packaging (`W-24`)**: Hardened `scripts/apt-restore-pool.sh` against transient HTTP errors and path traversal, pinned GitHub Actions to commit SHAs, enabled `go test -race ./...` in CI, and fixed test race conditions.

### Changed

- **Compatibility & Raft Protocol (`26`)**: No Raft protocol or state format changes since `0.3.0`.
- **Upgrade**: Upgrade cluster nodes one by one (leader last) via `apt-get update && apt-get install db-branch` (or `apt upgrade`). See [docs/distribution.md](docs/distribution.md) and [docs/updates.md](docs/updates.md).

## [0.3.0] - 2026-11-23

This release includes **Branch Fork**, **Branch Line Merge**, **External Runtime Modules (Experimental)**, and a comprehensive set of **security, reliability, and API/CLI hardening fixes** for GA readiness.

### Added

- **Branch Fork (`F-01`)**: Create an independent child branch from a running or paused branch's live state or from any existing checkpoint (`db-branch branch fork`, `POST /v1/branches/{name}/fork`, MCP `fork_branch`, and the Fork action in the web console). Supports `--checkpoint`, `--clean`, `--init-sql` / `--init-file`, `--ttl`, `--node`, `--owner`, `--access`, and `--record`. Uses Raft Protocol `25`. See `docs/branch-fork.md`.
- **Branch Line Merge (`F-02`)**: Logically 3-way merge changes from a past history line (or checkpoint) into the live line of the same branch (`db-branch branch merge`, `POST /v1/branches/{name}/merge`, MCP `merge_line`, and the Merge action in the web console), with `--dry-run`, `--checkpoint`, and conflict reporting at the table/row/key level without modifying the live line on failure. Uses Raft Protocol `26`. See `docs/branch-merge.md`.
- **Runtime Modules Standard (Experimental, single-node)**: Pluggable database engine contract (`RuntimeRegistry`, `RuntimeProvider`, `RuntimeCaps`) and gRPC protocol (`pkg/ext/proto/runtime/v1`) for external database engines, with Ed25519 signature verification, optional `allow_unsigned_runtimes` dev setting, dedicated unprivileged OS users (`db-branch-rt-<engine>`), systemd isolation (`db-branch-rt@.service`), conformance suite (`db-branch-conformance`), and CLI management (`db-branch module install|remove|list|trust`). Supports `branch upgrade` and source dump/load on external engines. Uses Raft Protocol `21`. Cluster usage is restricted/warned as single-node experimental in 1.0.
- `db-branch module forget <name>` (`POST /v1/modules/{name}/forget`, console **Forget** button): deletes the cluster record of a removed module so it is no longer listed (Raft Protocol `22`).
- **Cluster node removal (`W-17`)**: `db-branch cluster remove <node>` and `db-branch cluster leave` (`DELETE /v1/cluster/nodes/{name}`), refusing removal by default if bases or branches remain on the node unless `--force` is given.
- **License verification (`W-21`)**: Embedded production license root public key with offline `Verify` support and improved console TLS error handling.
- **Demo & documentation**: Refreshed browser demo (`demo.db-branch.com`) with path tracking, Team/Business interest contact links, GitHub Sponsors links, and updated `docs/roadmap.md`.

### Security

- **Cluster-wide & persistent logout (`R-01` / SEC-12)**: Console logout now revokes the session on every node and survives restarts via Raft (`revoke_session`, Raft Protocol `24`) and `revoked-sessions.json` on single nodes.
- **DB EnvironmentFile & systemd hardening (`R-04` / SEC-01, SEC-15)**: Database server environment files are now `root:db-branch` (`0640`) and DB systemd units are hardened (`NoNewPrivileges`, `ProtectSystem`, etc.).
- **Proxy & header hardening (`W-01` / SEC-02)**: Prevent `X-Db-Branch-Forwarded` spoofing and hop-by-hop header abuse across node forwarding.
- **Write-only secret settings (`W-02`)**: Secret settings (license key, open-branch password, webhook secrets) are write-only; `GET /v1/settings` and `setting.updated` return an empty `value` with `secret_set: true`. Use `clear` (`--clear <key>`) to remove a secret.
- **Operation & SSE ownership scoping (`W-03`)**: Non-admin users only see their own operations and SSE events.
- **Immutable branch owner IDs & visibility (`W-04`)**: `Branch.Owner` now stores the immutable principal ID (`OwnerName` holds the display name), with atomic cluster migration (`migrate_branch_owner`, Raft Protocol `23`). `branch.read` is scoped to own branches, `open` branches, and `SharesBranches` policies; `GET /v1/public/bases` 403 issue fixed.
- **Dump path & ExtPublic CSRF (`W-05`)**: Disallow local file paths for dumps over HTTPS and enforce CSRF and `must_change_password` checks on `ExtPublic` routes.
- **Audit logging & MCP guards (`W-06`)**: Filled missing audit log entries and added request guards and size limits on `POST /v1/mcp`.
- **Auth & DoS hardening (`W-07`)**: Fixed polling DoS on nonexistent tokens, global login lockout bypasses, and Argon2 lock contention.
- **Plugin isolation (`W-08`)**: Strengthened path, ownership, and environment variable isolation when loading extension modules.
- **Notification SSRF protection (`W-09`)**: Require HTTPS for webhook/Slack notifications, block redirects, always block loopback/link-local addresses, and block RFC1918/ULA by default (opt-in via `config.toml`).
- **Input limits & error hiding (`W-10`)**: Added input size limits, fixed TOCTOU on anonymous branch limits, and prevented internal error details from leaking in `500` responses.
- **SQL execution & credential safety (`W-12`)**: Prevented password leakage in `ExecAs`, handled `partial_revokes` suffixes, and fixed SQL escaping in `CreateUser`.
- **ProxySQL routing isolation (`W-19`)**: Fixed misrouted entries and username collisions; restricted `/*db_branch=...*/` comment routing to shared `RouteUser` connections only.

### Changed

- **Compatibility & Raft Protocol (`18` -> `26`)**:
  - Protocol `19`/`20` reservations were removed (`W-17`).
  - Protocol `21`: `ProtocolRuntimeModules` (external runtime module `Kind`/`Source` in `put_module`).
  - Protocol `22`: `ProtocolModuleForget` (`delete_module`).
  - Protocol `23`: `ProtocolBranchOwnerID` (`migrate_branch_owner`).
  - Protocol `24`: `ProtocolSessionRevocation` (`revoke_session`).
  - Protocol `25`: `ProtocolBranchFork` (`insert_branch`/`put_branch` with `ParentBranch`/`BranchForking`).
  - Protocol `26`: `ProtocolBranchMerge` (`insert_branch`/`put_branch` with `BranchMerging`).
  - In mixed-version clusters during a rolling upgrade, new commands wait until all nodes speak the required protocol; older behaviors (such as single-node-only logout) remain in effect until every node is at `0.3.0`.
- **Upgrade**: Upgrade cluster nodes one by one (leader last) via `apt-get update && apt-get install db-branch` (or `db-branch update`). No manual database or ZFS migration is required.
- **Extension compatibility**: `pkg/ext` (interfaces) and `pkg/ext/proto/runtime/v1` are the supported 1.0 extension contracts; `pkg/ext/plugin` (`net/rpc`) is internal/deprecated.
- **`base mask`**: Temporarily hidden from CLI/API/Web Console/MCP for 1.0 while keeping `pkg/ext` interfaces intact.

### Fixed

- **DB lifecycle & recovery (`W-13`, `W-14`)**: Fixed DB server start/stop/recovery edge cases and state consistency across agent restarts.
- **Resource exhaustion (`W-15`)**: Excluded paused branches from Placement memory budgets (checked on resume), enforced optional `refquota`, added pool free-space guard (10% or 1 GiB minimum), serialized concurrent uploads, and cleaned up `srcdump` temporaries.
- **Cluster stability (`W-16`)**: Fixed backup directory, Raft store, and base replication bugs.
- **Cluster updates (`W-18`)**: Added module version checks, post-cancellation cleanup, and `dpkg` lock contention prevention during rolling updates.
- **Runtime module upgrades (`W-20`)**: Preserved trusted keys when old directory removal fails during runtime module upgrade, and added single-node warnings in clusters.
- The console's Modules page no longer marks free modules (for example ProxySQL) as **Paid** when the licence covers every module.
- Text settings in the console keep trailing spaces and newlines (`W-02`).

### Removed

- Removed the `db-branch-anon`, `db-branch-greenmask`, and `db-branch-greenmask-mysql` masker modules from this repository; they are now maintained in separate repositories. The `Masker` extension point (`pkg/ext`) remains in the core repository.

## [0.2.7] - 2026-11-18

This is the security fix first tagged v0.2.6. That release run stopped at a test-coverage check before anything was published, and the tag cannot be moved, so the release is 0.2.7. There is no 0.2.6 package.

### Security

- **Anyone who could reach the console or API port could run commands as root on a node.** A branch made from a public snapshot needs no login, and the SQL it takes (`init_sql`) ran through `psql` or `mysql` as the agent (root): a client command in it (`\!` in `psql`, `system` in `mysql`) ran on the node. On PostgreSQL, the branch login was a superuser as well, so `COPY ... TO PROGRAM` ran commands as the `db-branch` OS user, which could use the agent's socket and reset the admin password. Fixed:
  - `init_sql` runs as the branch login, never as the admin. On PostgreSQL the server reads the SQL (no `psql`: only plain SQL and `\connect` are accepted); on MySQL the client runs with `--binary-mode`, which switches its commands off.
  - A call without a login may not send `init_sql` (`403`).
  - The PostgreSQL branch login is no longer a superuser: it is a member of a `db_branch_owner` role that owns the objects in the databases, so it can still create, alter and drop them. The MySQL branch login has no `FILE`, `SUPER`, `SHUTDOWN`, `RELOAD`, `PROCESS`, `CREATE USER`, replication or `GRANT OPTION` privilege, and `my.cnf` sets `secure_file_priv=NULL` and `local_infile=OFF`.
  - Branches that exist already are put right when the agent starts and whenever a branch server starts (so after a reset, a restore or a resume too).
  - The agent's socket and `/etc/db-branch/config.toml` belong to a new group, `db-branch-admin`, not to `db-branch`, the group the database servers run in. The package adds people who were in `db-branch` to `db-branch-admin`; without that group the socket is root's alone. The database server units cannot see `/run/db-branch` and `/etc/db-branch`.
  - What changes for you: `init_sql` can no longer use `CREATE USER`, `GRANT`, `COPY ... PROGRAM`, `CREATE EXTENSION` of an extension that is not trusted, or psql commands other than `\connect`; a branch login is no longer allowed to do what a superuser can. Run such work as the admin on a base, before the snapshot.

## [0.2.5] - 2026-11-15

### Fixed

- `db-branch runtime install mysql@8.0.46` (and `mysql@8.4.13`, `mysql@9.6.0`) works on arm64 (Apple Silicon VMs, Graviton): the catalog had no arm64 entry, so the install failed with `runtime not found` and the Multipass evaluation VM stopped before writing /etc/motd. Oracle ships no `-minimal` build for aarch64, so arm64 uses the full `glibc2.28-aarch64` tarball (800 MB to 1 GB to download).
- Installing a MySQL runtime drops the debug server and plugins of the full upstream tarballs (`bin/*-debug`, `lib/plugin/debug`), which db-branch never runs: about 500 MB less per version on arm64 (8.4.13: 1.5 GB to 1.1 GB).
- Evaluation VM: when a setup step fails, `/etc/motd` says so and points at `/var/log/cloud-init-output.log` (it used to stay empty). The README adds `--timeout 900` to `multipass launch` (arm64 downloads about 800 MB) and a one-line form for Windows.

## [0.2.4] - 2026-11-15

### Added

- `db-branch init --evaluation`: the first admin password is `admin` and the console asks for a new one (12 characters or more) at the first sign-in; until then only the session, logout and password calls work (403 `password_change_required` otherwise; `must_change_password` in the session). For a throwaway evaluation VM.
- Web console: an **SQL** section on the page of a branch (admin console and user page) runs statements separated by `;` one after another on the branch as its own user (it stops at the first that fails) and shows, for each, the rows as a table (up to 500) or the rows affected, with the time. It uses `POST /v1/branches/{name}/query` and shows for a `ready` branch the person may query.
- **Pause / Resume of a branch**: `branch pause <name>` (`POST /v1/branches/{name}/pause`) stops the branch's database server cleanly and keeps its data, so no memory is held; `branch resume <name>` starts it again on the same port with the same credentials. A paused branch has the status `paused` (`pausing` and `resuming` while it changes), refuses connections, and cannot be reset, checkpointed or upgraded until resumed; it can be deleted, and its expiry keeps running. The console has Pause / Resume next to Extend. Cluster protocol 18: a pause is refused with `cluster_upgrading` until every node runs this version.
- Web console (admin): a **Storage** page (`/admin/storage`) shows how much of a node's pool is used as a tree: each base with its data and snapshots, and under each snapshot the branches cloned from it, every line with its size and its share of the pool (branches whose snapshot is gone sit under their base, branches without a base in a "No base" group). The API gets `GET /v1/nodes/{name}/storage`, a flat list of the datasets and snapshots under db-branch's root with their space use.

## [0.2.3] - 2026-11-14

### Added

- Web console (admin): the Branches and Bases lists have a search box and filters (Branches: status, engine, base, owner; Bases: status, engine, node), kept in the address (`?q=…&status=…`).
- Web console (admin): every base has a page of its own at `/admin/bases/<name>`; the detail drawer of the Bases list became that page, and the cards of the list open it. The node page of the cluster shows the OS and ZFS once (the distribution key is the tooltip; the ZFS kernel module is named only when it is another release), and the account button in the sidebar no longer overflows.
- MySQL 5.7 and 5.6 for migration testing: `db-branch runtime install mysql@5.7.44` (and `mysql@5.6.51`) installs the official generic tarballs (amd64 only; Oracle ships no arm64 build of 5.x). Branches of them can be created, saved as checkpoints and upgraded 5.6 to 5.7 to 8.0 (a series is never skipped), with pre-checks for old password hashes and for partitions outside InnoDB, and `mysql_upgrade` run after an upgrade to 5.7. The history module does not record 5.x branches (it says so when asked to); masking has not been checked on 5.x.
- Web console: every branch has a page of its own at `/admin/branches/<name>`, with its facts, its actions (recreate, copy proxy URL, extend, reset, delete), the connection details, the Checkpoints graph, the recorded transactions as a searchable table (history module) and the upgrade. The Branches list is now a light table (status, name, base) whose names open the page; its action menu and the Connect and Checkpoints dialogs moved to the page.
- Web console, user side (the portal): a branch row in "Your branches" is a summary that opens the branch's own page at `/branch/<name>` instead of expanding in place; the details it showed, the Checkpoints graph, and (history module, recorded branches) the transactions table are on that page. A new branch opens its page once it is ready.

### Fixed

- Web console: the transaction dots (and groups) of a line that continues another one's lane started at the left edge of the graph, apart from the lane, instead of where the lane has got to.
- Web console: the Upgrade box of a branch floats under its button instead of pushing the other facts around when it opens.
- Web console: the Upgrade panel and the transactions views use short labels instead of explanatory sentences ("Upgraded to mysql@8.0.46 · before-upgrade-…", "Check passed", "Rolled back", "Not installed"); the confirmation shows only the two runtimes.
- Web console: the Upgrade panel of a branch now follows the server's upgrade rules (5.6 to 5.7 to 8.0; it still said upgrades start from 8.0, so a 5.7 branch had no target), and it lists the runtimes the branch could move to that are not installed on the node yet, each with its `db-branch runtime install` command.
- Web console: a lane that forked off another now starts right next to the node it forked from and its checkpoints follow one slot apart, instead of being placed where they fall in time against all the other lanes, which pushed new lines far to the right.
- Web console: the branch drawn for a restore from the middle of a line now leaves its lane at a steep, nearly right angle and then runs straight (dashed) along the new lane, instead of a long curve.
- Web console: recorded transactions made less than a second apart (for example the rows of one save) are drawn as one group in the Checkpoints graph, with a count, instead of several dots on top of each other. Selecting the group lists its transactions in time order as a table, and each row can be chosen to restore to (a single Restore to #N button below the table). A DDL statement or a checkpoint ends a group. When a stretch between two nodes is too short for all its dots, the closest neighbours are merged into groups (a DDL statement never is) instead of overlapping or being left out; the Busy-stretches sampling is gone.
- Web console: a branch that records its transactions now shows the Checkpoints graph as soon as it has a recorded transaction, also right after a reset when it has no checkpoint yet. The graph used to appear only with a checkpoint or a second line.

### Changed

- No plan includes the diff module any more (it was in Lite, Team and Business). Like masking governance it is an opt-in: only a licence whose `Modules` names `diff` enables it (a plain key or a trial does not). Licences that used diff through their plan stop being accepted by it.


## [0.2.2] - 2026-11-14

### Added

- Web console: an Expand button on the Checkpoints graph opens the whole Checkpoints panel (graph, selected node and its actions, save, list, confirmations, messages) in a modal. It shares its state with the panel on the page, locks page scroll, traps focus, closes with Esc, Close or a click outside, and is full screen on a phone.

### Changed

- Console: restoring the last recorded transaction of a line (history module) continues that line instead of drawing a new one, like the restore of a tip checkpoint. The history module now remembers which transaction a restore went to and returns it as `from_tx` in the events response of that line (only while the line's log holds it); the console takes it as the restored point and extends the lane when nothing on the lane is later. Without `from_tx` the line forks as before. Display only; the core API did not change.
- **A restore no longer saves the current state automatically.** Restoring a checkpoint (`POST /v1/branches/{name}/checkpoints/{checkpoint}/restore`, `branch restore`, MCP `restore_checkpoint`, and a module's restore through the core) replaces the branch's current state and takes no `before-restore-<time>` checkpoint any more; the work after the last checkpoint is gone unless the person saved a checkpoint first. Every checkpoint taken so far stays and can be restored as often as before, `before-upgrade-<time>` is unchanged, and `before-restore-*` checkpoints made by older versions stay (listed, restorable, deletable) and are still not counted toward `branch.max_checkpoints`. The product only nudges: the console's restore confirmation (checkpoint and recorded transaction, also inside the Expand modal) says the state is replaced and not saved and has a **Save a checkpoint first** button; `db-branch branch restore` prints one note on standard error before it starts (no question, exit status unchanged); the MCP instructions and the `restore_checkpoint` description tell the agent to call `create_checkpoint` first. The operation no longer has the phase `checkpointing`. No API field and no Raft command changed. A failed restore before the swap still leaves the branch as it was, running.
- Web console: restoring the tip of a line of history no longer adds a new lane to the graph. The restored state continues on the same lane, with no fork and no new "line N" label. Restoring a point in the middle of a line still forks a new lane. Display only: the API and the server are unchanged.

## [0.2.1] - 2026-11-13

### Changed

- No functional change from 0.2.0. This is the first release built and published from the recreated repository, which checks the release pipeline (signing, publishing to the APT repository, and the check that the published version can be downloaded).

## [0.2.0] - 2026-11-13 - first public release (Beta)

### Added

- Database branches on ZFS clones for MySQL (8.0, 8.4, 9.x) and PostgreSQL (17, 18), with several engine versions side by side (`db-branch runtime install|list|available|remove`). Each branch runs its own database server.
- Bases (loaded from a SQL dump, optionally gzip-compressed), snapshots, branch create, reset, recreate, extend and delete, TTL-based expiry, init SQL, and `branch dsn`.
- Scheduled base refresh from a source database (`base refresh`).
- Anonymous (no sign-in) branches from published snapshots, with cluster-wide and per-base limits and a per-client-address rate limit.
- Raft cluster of nodes (`cluster init|join|token|status`) with mutual-TLS between nodes, base replication to chosen nodes, cluster-wide runtime installation, and backup and restore of cluster state.
- REST API with an OpenAPI 3.1 definition, `db-branch` CLI, web console, and an MCP server for LLM agents with personal and service API tokens (`branches` or `full` scope).
- ProxySQL module: routing to branches by user name or by `/*db_branch='name'*/` query comment, and shared route users.
- Data masking modules (`greenmask`, `greenmask-mysql`, `anon`) and `base mask`, which records the masker, rules and source snapshot on the result.
- Extension points for modules (`pkg/ext`, `pkg/ext/plugin`): authentication, authorization, audit sink, router, settings, pages, API handlers and a cluster-shared store. Cluster-wide module install (`module install|remove|list`) and settings (`settings list|set`).
- Licence keys for paid modules, with monthly and yearly subscriptions and automatic renewal that can be turned off for air-gapped clusters.
- Prometheus metrics, health endpoints, and Slack and webhook notifications.
- Minor-version updates of the whole cluster from the console or `db-branch update`.
- Debian packages for `db-branch`, `db-branch-proxysql`, `db-branch-greenmask`, `db-branch-greenmask-mysql` and `db-branch-anon`, published in a signed apt repository at <https://apt.db-branch.com>.
- Support for Ubuntu 24.04 LTS and 26.04 LTS.
- Static browser-only demo console at <https://demo.db-branch.com/>.
- `api/openapi.yaml` is now a complete OpenAPI 3.1 description of the core REST API, good enough to render with Redoc as the public API reference (version 0.2.0, was a 28-path draft that no longer matched the agent). It lists all 87 routes the agent serves with request and response schemas derived from the handlers, examples, the error codes in use, the authentication of each call (session cookie, API token, local socket, anonymous), the `x-dbb-action` and the token scopes that may call it, and tag groups (`x-tagGroups`). It covers checkpoints, branch upgrade, recording, base masking and refresh, anonymous limits, settings, tokens, modules, licence, backups, updates, metrics, MCP and the account endpoints; module APIs under `/v1/ext/` are documented by each module. A test (`internal/interface/httpapi/openapi_test.go`) fails when a route has no operation in the file or the file lists a route the server does not serve. `/v1/mcp` is now registered for POST only (the stateless MCP handler answered other methods with 405 anyway).
- The licence renewal request carries an anonymous cluster id: `POST <renew_url>` now sends `{"key": "...", "cluster": "<id>"}`, where `<id>` is 32 lowercase hex characters drawn at random (crypto/rand) the first time the leader renews, and identical on every node and across restarts, leader changes, node joins and upgrades. It is not derived from any host, address, secret or key, and it is not shown in the API or the console. The licence service uses it only to notice a key used by more than one cluster and to tell its owner; it never blocks a renewal (a service that ignores the field works as before; the field is left out while no id exists yet). No setting is added: `license.auto_renew` off still means no connection at all. New Raft command `init_cluster_id` (set-if-empty, so two leaders racing end with one id), **protocol 17**: an existing cluster gets its id lazily once every node runs 17, and until then renewals are sent without it; older nodes skip the new `cluster_id` state field. A single node (`state.json`) keeps its id when it becomes a cluster. `licensing.RenewClient.Renew` takes the id as a fourth argument. See `docs/license-renewal.md`.
- Per-branch database upgrades (core, Apache-2.0). `db-branch branch upgrade <name> --runtime <engine@version>` moves one branch to a newer runtime of its engine, mainly MySQL 8.0 to 8.4, to test a migration and go back if needed; the base and the other branches are untouched. Optional pre-check (also on its own with `--check-only`, which changes nothing) listing findings as `{level, code, message}`: accounts using `mysql_native_password` (8.4 keeps the plugin loaded for the branch so they still work; 9.x converts the branch's own account and flags the others as an error), the generated my.cnf checked by the target `mysqld --validate-config` with removed options (`default_authentication_plugin`, `expire_logs_days`, `master_info_repository`, ...) dropped or rewritten, and a free-space estimate. Errors block the upgrade unless `--force`. Then the server is stopped cleanly, the automatic checkpoint `before-upgrade-<time>` is saved (kept like `before-restore-*`, not counted toward `branch.max_checkpoints`), the server starts on the new binaries (MySQL upgrades its data dictionary itself), and the warnings and errors it logged are returned in the operation's `result`. A failure (will not start, upgrade error, timeout) restores the checkpoint and starts the old runtime again with the error log excerpt kept in the result; `--no-rollback` keeps the failed state. Allowed: the same engine, upgrades only, MySQL 8.0 to 8.4, 8.4 to 9.x and patch upgrades (skipping a long-term-support series such as 8.0 to 9.x is refused), PostgreSQL minor upgrades within one major (major upgrades: not supported yet). The target must be installed on the branch's node (the error says how to install it). `branch create --runtime` creates a branch and upgrades it at once. New API `POST /v1/branches/{name}/upgrade` (`runtime`, `check_only`, `no_rollback`, `force`; operation kind `branch.upgrade`, action `branch.upgrade` for the owner and admins), a `runtime` field on branch creation, an operation `result` field, `base_runtime` on the branch JSON, `runtime` on checkpoints, branch status `upgrading`, MCP tools `check_upgrade` and `upgrade_branch`, and an Upgrade button with a confirm dialog and a result view in the console. A branch's runtime is now its own: it survives restarts and failover, checkpoints record the runtime they were taken with and restoring one switches back to it, and reset (and recreating a lost branch) returns to the base's runtime. Cluster protocol 16: the feature waits until every node runs it. ProxySQL keeps advertising its configured server version. See `docs/upgrade.md`.
- Each node's OS, kernel and ZFS version in the cluster view: `GET /v1/cluster` returns a `system` object per node (`distro`, `os`, `kernel`, `zfs`; `unknown` for nodes of older versions), `db-branch cluster status` has an OS column, and the console's Cluster page shows OS, kernel and ZFS per node. The facts travel in the existing node heartbeat (no new Raft command, no protocol change) and are cached.
- Mixed-OS safety for PostgreSQL. A PostgreSQL data directory depends on the system's collation libraries (glibc locale data, ICU), so a base snapshot now records the distribution of the node it was made on, and branches (including recreates after a node loss) are placed only on nodes of that distribution. Choosing a node of another distribution with `--node`, or listing one in a PostgreSQL base's `replica_nodes`, is refused with `409`; such nodes no longer receive copies of PostgreSQL bases. MySQL is not affected (it ships its own collations). Nodes that do not report a distribution are never excluded. See `docs/mixed-os.md`.
- Branch checkpoints. Save a running branch's state (a ZFS snapshot; instant, the server keeps running) and put the branch back to it later, from the console (a Checkpoints section in each branch card and in the admin Branches page), the CLI (`branch checkpoint`, `checkpoints`, `restore`, `checkpoint delete`), the API (`/v1/branches/{name}/checkpoints`) and MCP (`create_checkpoint`, `list_checkpoints`, `restore_checkpoint`). Restoring loses nothing: the current state is saved as a `before-restore-<time>` checkpoint, every other checkpoint stays restorable any number of times, and an interrupted restore is finished when the agent restarts. Reset keeps the checkpoints, deleting a branch removes them, and the new `branch.max_checkpoints` setting (default 20, counting only the checkpoints you take) limits them. The automatic `before-restore` checkpoints are not counted and never block a restore: the newest five are kept and a restore that adds a sixth deletes the oldest. Saving a checkpoint warns (in the API answer, the console and the CLI) when the branch's data and history use more than half of the pool's free space. New actions `branch.checkpoint.read`, `branch.checkpoint`, `branch.restore` and `branch.checkpoint_delete` are for the owner and admins only. Needs the node's own ZFS (not module storage): the branch JSON says so with `checkpoints: true|false` (a cluster node reports it with its heartbeat), the console shows checkpoint controls only where it is true, and the endpoints answer `409 checkpoints_unavailable` elsewhere. See `docs/checkpoints.md`.
- Extension points for the paid `history` module (additive; existing modules are unaffected): `ext.ServerOptioner` adds lines to a branch server's configuration, `ext.RestoreFinisher` lets a module work on restored data while the server is in maintenance mode (no network), and `ext.Host.Branches` (`ext.BranchHost`) gives a module this node's branches: checkpoints and lines, restore (also of the creation state) with a note, the server's admin socket, read-only mounts of any line or checkpoint, and operations of its own. `/v1/ext/<module>/branches/<name>/...` is answered by the node holding the branch. New `license.FeatureHistory`. See `docs/modules.md`.
- Masking governance (the `masking` module) is no longer part of the Business plan or the trial: no plan includes it at launch, and it will return as an opt-in beta. `License.Has(FeatureMasking)` is true only for a licence whose `modules` field names `masking` explicitly (`*` does not count); the constant and the module code stay. The console's Business label no longer lists masking. The free maskers (`greenmask`, `greenmask-mysql`, `anon`) are unaffected.
- New licence plan `lite` (history and diff only, up to 3 nodes) below Team; Team and Business include history and diff (`planFeatures` and `planNodes` in `pkg/ext/license`). The console's licence card shows it as "Lite · history, diff".
- Extension points for the paid `diff` module (additive; existing modules are unaffected): `ext.Host.API` (`ext.ModuleAPI`) lets a module call its own API through the agent, as a principal it names and the way a client would (authorized as `ext.<module>.read`/`.write`, writes audited, and forwarded to the node holding the branch for `/branches/<name>/...` or `?node=`), which is how a module on one node asks the same module on another node for work on a branch there. `ext.BranchState` also carries `base` and `snapshot`. New `license.FeatureDiff` (`diff`, in the Team and Business plans). See `docs/modules.md`.
- `POST /v1/branches` takes `record` (CLI `branch create --record`, MCP `create_branch`), `GET /v1/capabilities` says whether recording is available (`record`), and the branch carries `record`. `GET /v1/branches/{name}/checkpoints` also returns the structure of the lines (`lines`, `live`, `head`), which the console draws as a history graph. A branch record gains the `record` field: in a cluster with older nodes still running, an older node that rewrites the record drops it, so upgrade every node before relying on it.
- Public-release documentation: README, SECURITY, SUPPORT, CODE_OF_CONDUCT, issue and pull request templates, Dependabot configuration, and an English index of `docs/`.

### Changed

- The diff module is labelled beta: the console's licence card reads "Lite · history, diff (beta)" (and Team likewise). It stays in the Lite, Team and Business plans.
- Whether a branch records its changes (history module) is now decided once, when the branch is created, and can never change, so the change log has no gaps. A branch records if it is created with `record: true` or if the module setting `history.record_all` is on at that moment; later changes of `record_all` affect only branches created after them (before, it also applied to existing branches at their next start). No API, CLI or console path turns recording on or off for an existing branch (stores keep the stored value when a branch record is rewritten). A recorded branch does not start while the history module is missing, disabled or unlicensed, on create, recreate, reset, checkpoint restore and every restart: it is `failed` with the reason in `status_reason`, and becomes `ready` at the next start once the module is back. The branch views show it read-only (`record` in the API, `Recording: on (since creation)` in `branch show` and the console, where the Record checkbox is only in the create form). Extension point: `ext.ServerBranch.Creating` and `ext.ServerOptions.Record` let a module answer, once at creation, that a new branch is to be recorded (additive). No Raft protocol change.

### Fixed

- Branches of a freshly loaded base no longer run with the statistics of empty tables. A base snapshot was taken right after the dump was loaded, before InnoDB had computed the statistics of the large tables in the background (`mysql.innodb_table_stats` still said `n_rows = 0`), and every branch inherited them: MySQL then planned range queries as full scans (on the 2.8-million-row `salaries` table of the employees sample, a range of 137 rows read the whole primary key), which made the diff module and any application query slow. Before every base snapshot (create, `base snapshot`, scheduled refresh, masked bases) the agent now updates the statistics while the server still runs: MySQL `mysqlcheck --analyze --all-databases`, PostgreSQL `vacuumdb --all --freeze --analyze` (which also marks the rows visible and frozen, so that branches do not rewrite every page they read to set hint bits). New phase `analyzing`; a stopped base server is started for it and stopped again. Existing bases get it with their next snapshot (`db-branch base snapshot <name>`); branches made earlier keep their statistics until `ANALYZE TABLE` / `ANALYZE` is run in them.
- A new branch is reachable through the proxy (ProxySQL, ports 6033/6133) as soon as it is ready. Each node re-applied the proxy configuration only every 5 seconds, so a connection through the proxy failed for up to about 5 seconds after `branch create` returned (about 3 to 4 seconds on average in a four-node test), which made creating and connecting take up to about 10 seconds. Every node now applies it on each branch change it receives (the 5-second pass stays as a fallback). Direct connections to the branch port were not affected.
- Branch servers no longer fail now and then with `Can't start server: Bind on TCP/IP port: Address already in use`. The branch ports (`[ports]`, default 40000-40999) lie inside Linux's ephemeral port range (32768-60999), so an outgoing connection of any process could hold the port a new branch was given. The agent now adds the branch port range to `net.ipv4.ip_local_reserved_ports` when it starts and when the `ports.min`/`ports.max` settings change, keeping what is already reserved (the kernel then no longer picks those ports for outgoing connections; servers bind them as before). The setting is not persisted across reboots by the package; the agent sets it again at every start.
- A PostgreSQL base's holder status no longer shows nodes of another distribution as `pulling`. Such nodes were already skipped by placement and replication (nothing was ever copied), but `db-branch base show`, the API base view (`holders`) and the console still counted them as wanted holders, so they looked stuck (this includes bases with replicas on "all nodes" and legacy snapshots without a recorded distro, where the base node's distro applies). Those nodes now have state `skipped`, with `reason` (`other OS: ubuntu-26.04`) and `distro` (additive fields); the CLI prints `skipped (other OS: ubuntu-26.04)` and the console greys the node with the reason. `dbbranch_base_replicas_missing` no longer counts them, nor nodes the base's `replica_nodes` leaves out. MySQL bases are unaffected. See `docs/mixed-os.md`.
- Branches no longer hang in `provisioning` on a node whose `db-branch` user has other numeric ids than the node the base came from. The package creates the `db-branch` user with whatever uid/gid is free, and bases are copied between nodes with `zfs send/receive`, which keeps numeric owners; on such a node mysqld failed with `File './binlog.index' not found (OS errno 13 - Permission denied)`. The cluster now agrees on one uid/gid for `db-branch`: it is recorded in the cluster state (new Raft command `init_service_ids`, **protocol 15**; the first leader records its own ids, an existing cluster adopts the leader's once every node is upgraded). `db-branch cluster join` compares the joining node's ids with the cluster's before any data is received and, if they differ and the cluster's ids are free locally, stops the node's db-branch services, re-owns `/var/lib/db-branch`, `/etc/db-branch`, `/run/db-branch*` and the node's ZFS dataset mounts, and runs `groupmod`/`usermod`; if another account has those ids, the join is refused with instructions and nothing is changed. Existing nodes that disagree are reported (heartbeat `service_ids` / `id_problem`, `db-branch cluster status`, the console's Cluster page), take no new branches or replicas (`409` with the reason when named with `--node`), and are fixed with the new `db-branch cluster align-ids`. A server whose data directory belongs to another uid now fails the branch at once with a clear `status_reason` (`data directory ownership mismatch ... see db-branch cluster status`), as does any server that exits while starting, instead of waiting out the start timeout. The package does not hard-code a uid (it could collide with an existing account). See `docs/service-user-ids.md`.
