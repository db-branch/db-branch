# Documentation index

The documents in this directory are written in **Japanese**. English user documentation is at <https://db-branch.com/docs/getting-started/>. Japanese documentation is at <https://db-branch.com/ja/>.

| File | What it covers |
|---|---|
| [getting-started.md](getting-started.md) | Getting started: one-click sample Base (`shop`), first-time admin guided tour, sample schema and CLI/console workflow |
| [design.md](design.md) | Overall design: goals, terminology, architecture, engines and runtimes, branch lifecycle, base snapshots, ZFS tuning, ProxySQL routing, clustering, packaging, the web console, extension modules |
| [api.md](api.md) | REST API design: conventions, resources, operations and events, with examples (machine-readable definition: [../api/openapi.yaml](../api/openapi.yaml)) |
| [checkpoints.md](checkpoints.md) | Branch checkpoints: saving a branch's state and restoring it without losing the others (dataset layout, restore steps, crash safety, limits) |
| [auto-pause.md](auto-pause.md) | Idle branch auto-pause and on-demand wake (`tunnel`, API/CLI/MCP `wake`, direct port caveat, Protocol 41 upgrade notes) |
| [upgrade.md](upgrade.md) | Per-branch database engine upgrades: pre-checks, automatic checkpoints and rollback, supported paths |
| [branch-fork.md](branch-fork.md) | Branch forking: cloning an existing running or paused branch (or one of its checkpoints) into a new independent child branch |
| [branch-merge.md](branch-merge.md) | Branch line merging: logical 3-way merge of row and schema changes from a past history line (or checkpoint) into the live line within a single branch |
| [resource-limits.md](resource-limits.md) | Resource limits: ZFS `refquota`, per-user branch caps, max TTL, pool free-space guard, memory budgets, refresh dump caps |
| [config-override.md](config-override.md) | Database configuration overrides: cluster-wide engine defaults, per-base overrides inherited by branches, layer precedence, forbidden keys, and dry-run validation |
| [performance.md](performance.md) | Performance benchmarks: creation latency, ZFS ARC sharing vs btrfs, `recordsize=16K` vs `128K`, InnoDB BP vs ARC sizing, and node capacity |
| [cluster-plan.md](cluster-plan.md) | Implementation plan for clustering: ports, steps and the verification done at each step |
| [mixed-os.md](mixed-os.md) | Running nodes of different distributions in one cluster: what each node reports and why PostgreSQL branches stay on the distribution their base was made on |
| [service-user-ids.md](service-user-ids.md) | Why every node of a cluster must use the same db-branch uid/gid, how `cluster join` and `cluster align-ids` align them, and how mismatches are reported |
| [base-refresh.md](base-refresh.md) | Reloading a base from a source database on a schedule |
| [masking.md](masking.md) | Masked bases: load a masked dump (the masker modules were discontinued on 2026-12-04) |
| [modules.md](modules.md) | Writing and deploying extension modules: ports, plugin protocol, settings, module APIs and pages, cluster-wide install |
| [runtime-module-install.md](runtime-module-install.md) | Installing, verifying, trusting and removing external runtime modules from GitHub Releases across a single node or cluster |
| [runtime-modules-standard.md](runtime-modules-standard.md) | Standard specification for external third-party database engine runtime modules (`RuntimeProvider` / gRPC contract) |
| [mcp.md](mcp.md) | The MCP server for LLM agents: endpoint, tokens and scopes, tools, connecting Claude Code |
| [monitoring.md](monitoring.md) | Prometheus metrics and health endpoints |
| [notifications.md](notifications.md) | Slack and webhook notifications and the events that trigger them |
| [updates.md](updates.md) | Minor-version and 0.x-to-1.x cluster updates from the console or CLI |
| [client-cli.md](client-cli.md) | Standalone remote client CLI (`login`, profiles, TOFU TLS, `connect`, `tunnel`, cross-platform release & Homebrew/Scoop) |
| [tunnel-reverse-proxy.md](tunnel-reverse-proxy.md) | Reverse proxy setup guide for HTTPS WebSocket DB tunnels (Nginx, Caddy, HAProxy, HTTP/1.1 backend, `trusted_proxies`) |
| [distribution.md](distribution.md) | The apt repository: user steps, contents, release pipeline and signing key handling |
| [license-renewal.md](license-renewal.md) | Monthly and yearly license keys and how automatic renewal works |
| [license-seats.md](license-seats.md) | Licenses count people, not nodes: Free (no key) 5, Team 20, Business no limit; how people are counted and what happens at the limit |
| [license-lockout.md](license-lockout.md) | Signing in and fixing the license when it is invalid or expired (built-in admin fallback) |
| [roadmap.md](roadmap.md) | Public roadmap toward 1.0 GA and post-1.0 plans |
| [seo-indexing-report.md](seo-indexing-report.md) | Historical investigation report on `db-branch.com` search indexing |
