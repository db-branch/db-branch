<h1>
  <img alt="db-branch" src="docs/assets/logo-banner.svg" height="64">
</h1>

[![Release](https://img.shields.io/github/v/release/db-branch/db-branch)](https://github.com/db-branch/db-branch/releases)
[![License](https://img.shields.io/github/license/db-branch/db-branch)](LICENSE)
[![Stars](https://img.shields.io/github/stars/db-branch/db-branch?style=flat)](https://github.com/db-branch/db-branch/stargazers)
[![Sponsor](https://img.shields.io/badge/Sponsor-GitHub%20Sponsors-ea4aaa?logo=githubsponsors)](https://github.com/sponsors/MaSuCcHI)

**Instant database branches for MySQL and PostgreSQL, on your own servers.** Create a copy-on-write branch of a large database in seconds, break it, reset it, throw it away.

**Try it in your browser in 10 seconds: <https://demo.db-branch.com/from/readme>** (nothing real is created).

![Create a branch, see how to connect, save a checkpoint, reset the branch](docs/assets/demo.gif)

Test a migration, let an AI agent loose, or give every pull request its own copy of the database. db-branch creates a branch with nothing copied. Built on ZFS clones, self-hosted, Apache-2.0.

**Status: 1.0 (GA).** Independent open-source project, built from scratch and following Semantic Versioning from 1.0.

## Try it

1. **In your browser, 0 minutes.** A live console demo runs entirely in the page (nothing real is created): <https://demo.db-branch.com/from/readme>
2. **On a Mac or Windows machine, about 2 minutes.** db-branch needs Linux and ZFS, so run it in an Ubuntu VM with [Multipass](https://multipass.run/). One command makes the VM, installs db-branch, initialises it on a file-backed ZFS pool and loads a small sample base, `shop` (MySQL 8.0), via `db-branch base create-sample` (first-time `admin` logins in the console also launch an interactive guide tour):

   ```sh
   multipass launch 24.04 --name db-branch-eval --memory 4G --disk 30G --timeout 900 \
     --cloud-init https://raw.githubusercontent.com/db-branch/db-branch/main/scripts/eval-cloud-init.yaml
   multipass exec db-branch-eval -- cloud-init status --wait    # wait for the setup (about two minutes)
   multipass exec db-branch-eval -- cat /etc/motd               # console URL and sign-in (admin / admin), or what failed
   multipass shell db-branch-eval                               # then: sudo db-branch branch create try --base shop --ttl 1h --record
   ```

   On Windows (PowerShell or cmd), put the `multipass launch` command on one line and drop the `\`:

   ```powershell
   multipass launch 24.04 --name db-branch-eval --memory 4G --disk 30G --timeout 900 --cloud-init https://raw.githubusercontent.com/db-branch/db-branch/main/scripts/eval-cloud-init.yaml
   ```

   - The history module is turned on. Without a key, the paid modules `history`, `auth` and `fsx` work for up to five people (the Free plan, no time limit). `--record` records a branch so it can be restored to any point.
   - The pool is a file, so it is slower and not meant for real data. The first admin password is `admin`; the console asks for a new one at the first sign-in.
   - On Apple Silicon (and other arm64 machines) the setup downloads about 800 MB for MySQL, against 80 MB on Intel, because Oracle ships no minimal build for arm64. `--timeout 900` keeps `launch` from giving up on a slow connection.
   - If the setup fails, `/etc/motd` says so, and `sudo tail -n 30 /var/log/cloud-init-output.log` in the VM shows why.
   - Delete the VM with `multipass delete --purge db-branch-eval`.
3. **On your own Ubuntu server.** See [Install](#install).

## Use cases

- **AI agent sandboxes.** The built-in MCP server lets an LLM agent create a branch, run a risky query or migration on it, and delete the branch, so production data is never touched. For sensitive data, mask at the base snapshot stage rather than after branching (see [Design notes and trade-offs](#design-notes-and-trade-offs)).
- **A database per pull request.** Each CI run or PR gets its own copy of a large database, ready in seconds, and removed by `--ttl` when it is no longer needed.
- **Version-upgrade checks.** Run a major-version upgrade (for example MySQL 8.0 to 8.4) on one branch first, with `branch upgrade --check-only` to see what it would run into, before touching the base.

## What it does

- **Branches in seconds.** On our own 3-node test cluster a PostgreSQL branch is ready in about 0.5 s and a MySQL branch in about 3–3.5 s, with 0 bytes copied at creation (copy-on-write). See [docs/performance.md](docs/performance.md) for full benchmarks and sizing notes.
- **Reset and expire.** `branch reset` returns a branch to its creation state; `--ttl` deletes it automatically.
- **Checkpoints, fork and line merge.** `branch checkpoint` saves a running branch's state instantly; `branch restore` puts it back (restoring replaces the current state, and every checkpoint you already have stays restorable). `branch fork` clones a running or paused branch (or one of its checkpoints) into a new independent branch. Within a single branch, `branch merge` logically merges changes from an older history line (left behind by `branch restore`) into the live line, aborting without modifying live data if any conflict is detected.
- **Per-branch upgrades.** `branch upgrade` moves one branch to a newer MySQL or PostgreSQL version while the base and the other branches stay put. A checkpoint is saved first, and a failed upgrade rolls back by itself.
- **MySQL and PostgreSQL, several versions at once.** Engine runtimes are installed by version and can live side by side.
- **One interface everywhere.** CLI, REST API, web console and an MCP server (so LLM agents can create and query their own branches) all use the same API.
- **Single node or cluster.** A Raft cluster of VMs, with optional ProxySQL routing so applications keep one address.

## Web Console

![The branches page of the web console](docs/assets/branch-home.png)
![The branch graph of the web console, showing which branch comes from which base](docs/assets/branch-graph.png)

## Install

Requirements: Ubuntu 24.04 LTS or 26.04 LTS, and a ZFS pool (the `zfsutils-linux` package is installed as a dependency).

```sh
curl -fsSL https://apt.db-branch.com/db-branch.gpg | gpg --show-keys   # verify fingerprint: 3F404C4E5D49FA653F8385692C6E89E341D4D7A5
curl -fsSL https://apt.db-branch.com/db-branch.gpg | sudo tee /usr/share/keyrings/db-branch.gpg >/dev/null
echo "deb [signed-by=/usr/share/keyrings/db-branch.gpg] https://apt.db-branch.com stable main" | sudo tee /etc/apt/sources.list.d/db-branch.list
sudo apt update && sudo apt install db-branch
sudo db-branch init --pool <zpool>
```

The APT repository signing key fingerprint is `3F404C4E5D49FA653F8385692C6E89E341D4D7A5` (also recorded in [`packaging/apt-signing-key.fpr`](packaging/apt-signing-key.fpr)). `db-branch init` prints the initial admin password once.

Each tagged release on [GitHub Releases](https://github.com/db-branch/db-branch/releases) also attaches the `.deb` packages (`db-branch` and `db-branch-proxysql` for `amd64` and `arm64`), `SHA256SUMS`, and `SHA256SUMS.asc` signed with the key above:

```sh
curl -fsSL https://apt.db-branch.com/db-branch.gpg | gpg --import
gpg --verify SHA256SUMS.asc SHA256SUMS
sha256sum -c SHA256SUMS --ignore-missing
sudo apt install ./db-branch_<version>_<arch>.deb
```

### Build from source

To build and install the open-source (Apache-2.0) edition yourself without using `apt.db-branch.com`:

**Prerequisites:**

- Go 1.27.3 or later (per [`go.mod`](go.mod))
- Node.js 26 and npm (required for building the embedded web console in `web/`, including `make deb-oss`)
- `make` and `git` (used for version detection; or pass `VERSION=<version>` when building from a source archive)
- `nfpm` (only for `make deb-oss`: `go install github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.48.0`, with `$(go env GOPATH)/bin` on `PATH`)

**Build the binary only:**

```sh
git clone https://github.com/db-branch/db-branch.git
cd db-branch
make build        # Go binary only (bin/db-branch); run `make web` first to embed the web console
```

**Build and install the `.deb` package (OSS edition, excludes paid modules):**

```sh
make deb-oss
sudo apt install ./dist/db-branch_<version>_<arch>.deb
sudo db-branch init --pool <zpool>
```

`make deb-oss` writes `db-branch_<version>_<arch>.deb` and `db-branch-proxysql_<version>_<arch>.deb` to `dist/`. If you also want ProxySQL cluster routing without using the APT repository, download and SHA-256-verify the pinned upstream `proxysql` package first and install them together:

```sh
scripts/fetch-proxysql.sh dist/upstream --no-source
sudo apt install ./dist/db-branch_<version>_<arch>.deb ./dist/db-branch-proxysql_<version>_<arch>.deb ./dist/upstream/proxysql_*_$(dpkg --print-architecture).deb
```

### Client CLI (macOS / Linux / Windows)

To manage branches on a remote db-branch server or cluster from your laptop or CI runner without installing the server:

```sh
# macOS / Linux (quick install with SHA-256 verification)
curl -fsSL https://raw.githubusercontent.com/db-branch/db-branch/main/scripts/install-client.sh | sh

# macOS / Linux (Homebrew)
brew install db-branch/tap/db-branch
```

```powershell
# Windows (PowerShell quick install with SHA-256 verification)
irm https://raw.githubusercontent.com/db-branch/db-branch/main/scripts/install-client.ps1 | iex

# Windows (Scoop)
scoop bucket add db-branch https://github.com/db-branch/scoop-bucket
scoop install db-branch
```

Then sign in to your server over HTTPS and connect to a branch:

```sh
db-branch login --server https://<server>:7080
db-branch branch create try --base prod --ttl 1h
db-branch connect try --exec auto
```

See [docs/client-cli.md](docs/client-cli.md) for profiles, self-signed TLS fingerprint pinning (TOFU), CI environment variables, and GUI connection exports.

## First branch

```sh
db-branch base create-sample                                                 # or load the built-in shop dataset (MySQL/Postgres)
db-branch runtime install postgres@18.6                                     # a database engine version
db-branch base create prod --runtime postgres@18.6 --dump prod.sql.gz       # a base: your data, loaded once
db-branch branch create feature-x --base prod --ttl 72h                     # a branch: instant, copy-on-write
db-branch branch dsn feature-x                                              # connection URL (includes the password)
db-branch branch checkpoint feature-x --name before-migration               # save the state (instant)
db-branch branch restore feature-x before-migration                         # go back to the saved state
db-branch branch reset feature-x                                            # discard every change
db-branch branch delete feature-x                                           # remove it
```

MySQL works the same way, for example `mysql@8.4.13`. List installable versions with `db-branch runtime available`. To try a version upgrade on one MySQL branch:

```sh
db-branch branch upgrade feature-x --runtime mysql@8.4.13 --check-only      # what would the upgrade run into?
db-branch branch upgrade feature-x --runtime mysql@8.4.13                   # move this branch only; a checkpoint is saved first
```

## How it works

A base is a ZFS dataset holding a loaded database. A branch is a ZFS clone of a base snapshot, so creating one copies nothing, and each branch runs its own database server on its own port. Optionally, ProxySQL routes client connections to the right branch by user name (or by a `/*db_branch='name'*/` query comment). Several nodes form a Raft cluster that shares bases, branches, settings and users.

### Design notes and trade-offs

- **Disposable by design (no cross-branch merge or rebase).** Branches are block-level ZFS copy-on-write clones, not hooks into the database engine's MVCC. Divergent writes across separate concurrent branches cannot be merged or rebased back into a base or into another branch like Git (within a single branch, `branch merge` can logically 3-way merge row and schema changes between history lines created by `branch restore`; see [docs/branch-merge.md](docs/branch-merge.md)). db-branch is built for disposable sandboxes (AI agents, CI runs, migration tests) that you reset or throw away.
- **Clean-shutdown vs. live snapshots.** Because PostgreSQL and MySQL (InnoDB) are crash-consistent, an atomic ZFS snapshot of a running instance (with data files and WAL/redo logs on the same volume) does work—and db-branch uses crash-consistent live snapshots for running-branch checkpoints. However, starting a branch from a live snapshot triggers crash recovery (WAL/redo log replay), which added about 10 s of startup latency in our MySQL testing. Base snapshots are therefore taken after a clean shutdown to keep branch creation sub-second / a few seconds.
- **Mask at the base, not after branching.** Branches isolate writes from production, but an AI agent or user with access to a branch can still *read* everything in it. If you load unmasked production data, sensitive records remain exposed to `SELECT` queries. Load masked data when creating the base (using a masked dump) rather than relying on post-branch masking. There is no official masker module (`greenmask`, `anon` and the paid `masking` were discontinued on 2026-12-04); see [docs/masking.md](docs/masking.md).
- **ZFS `recordsize` tuning.** ZFS's default `recordsize` (128K) does not match database page sizes, causing double copy-on-write / `fsync` write amplification and hurting random I/O. Matching `recordsize` to the engine's page size—`16K` for MySQL/InnoDB and `8K` for PostgreSQL—avoids this overhead. (`db-branch` automatically sets `recordsize=16K` on base datasets, matching InnoDB; for PostgreSQL workloads sensitive to random I/O, `8K` is the page-matched setting, trading some `lz4` compression efficiency.)

## Editions

- **Core (this repository), Apache-2.0:** branches, bases, unlimited console users (`admin` and email-based admins via Web/API/CLI), runtimes, clustering, CLI, API, web console, MCP, monitoring, notifications, anonymous (no sign-in) branches with limits, scheduled base refresh, backup of cluster state.
- **Free modules** in the same apt repository: `proxysql` (routing).
- **Paid modules** (roles/teams/SSO via `auth`, `history`, `fsx` storage, and the `audit` log) are separate, closed-source packages, self-hosted. See [docs/modules.md](docs/modules.md) for the extension points they use.
  - **Free** (no key): `history`, `auth` and `fsx` for up to 5 people.
  - **Team** (licence key, monthly or yearly): the same modules for up to 20 people.
  - **Business** (licence key, yearly, by quote): no limit on people, and adds `audit`.
  - People are those who signed in to the console or API in the last 30 days; the built-in `admin`, API tokens and database accounts are not counted. Going over the limit never stops anyone who already signs in; only new people are refused. No plan limits the number of nodes.

There is no hosted or cloud version of db-branch.

Prices are on the [plans page](https://db-branch.com/plans/). To buy Team or Business, use [this form](https://demo.db-branch.com/go/interest) or write to <sales@db-branch.com>.

## Documentation

- [docs/README.md](docs/README.md): index of the design and reference documents (written in Japanese)
- [docs/performance.md](docs/performance.md): performance benchmarks, ZFS ARC sharing, tuning and sizing guide (written in Japanese)
- [docs/roadmap.md](docs/roadmap.md): public roadmap toward 1.0 (written in Japanese)
- English user documentation: <https://db-branch.com/docs/getting-started/>
- Website: <https://db-branch.com> (English), <https://db-branch.com/ja/> (Japanese)
- [api/openapi.yaml](api/openapi.yaml): machine-readable REST API definition
- [CHANGELOG.md](CHANGELOG.md)

## Contributing, security, support

- Contributions are welcome: see [CONTRIBUTING.md](CONTRIBUTING.md). Commits need a DCO sign-off (`git commit -s`).
- Security issues: see [SECURITY.md](SECURITY.md). Please use private vulnerability reporting, not public issues.
- Support: see [SUPPORT.md](SUPPORT.md). No support is promised; Issues are read when possible.
- X: [@db_branch1](https://x.com/db_branch1)
- Sponsor: if db-branch is useful to you, you can support its development on [GitHub Sponsors](https://github.com/sponsors/MaSuCcHI). It is optional and does not buy support or paid modules.
- Please follow the [Code of Conduct](CODE_OF_CONDUCT.md).

## License

Apache-2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).

## 日本語

db-branch は、ZFS クローンで MySQL / PostgreSQL のデータベースブランチを発行・リセット・破棄するツールです。コアは Apache-2.0 で、有償モジュール（認証/SSO・監査・履歴・FSx ストレージ）は別パッケージ（クローズドソース、セルフホスト、ライセンスキー）です。

APT 公開鍵の指紋（`3F404C4E5D49FA653F8385692C6E89E341D4D7A5`）は `gpg --show-keys` で照合でき、[GitHub Releases](https://github.com/db-branch/db-branch/releases) に添付される `.deb` と `SHA256SUMS`（`sha256sum -c`）の検証、またはソースからのビルド（`make build` / `make deb-oss`）も利用できます。手順は [Install](#install) を参照してください。

Mac / Windows では、Multipass のコマンド1つで試せます: <https://db-branch.com/ja/docs/getting-started/#multipass-ですぐ試す>。日本語のサイトは <https://db-branch.com/ja/>、設計ドキュメントは [docs/](docs/) にあります（日本語）。

X: [@db_branch1](https://x.com/db_branch1)

開発を支援する場合は、[GitHub Sponsors](https://github.com/sponsors/MaSuCcHI) から行えます（任意です。サポートや有償モジュールの提供は伴いません）。
