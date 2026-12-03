import { useState } from "react";
import { osLabel, zfsLabel } from "../lib/system";
import { api, AvailableExtension, can, ClusterNode, CompatIssue, NodeSystem, Operation, Runtime, RuntimeInstallOperation, RuntimeInstallResult } from "../api";
import { Engine, Icon, Status } from "../components/marks";
import { Sparkline } from "../components/sparkline";
import { Dialog, Drawer, ErrorLine, ErrorText, Info } from "../components/ui";
import { engineDisplayName, useCapabilities } from "../lib/caps";
import { bytes, relative } from "../lib/format";
import { serverError } from "../lib/errors";
import { useLive, useNow } from "../lib/live";
import { t } from "../lib/i18n";

// Each node is a column: role, health, pool usage, the branches it holds and
// its engines. Everything is managed from whichever node serves the console.
export function Cluster() {
  const { data: cluster, error } = useLive(api.cluster, ["node", "branch", "runtime"]);
  const { data: branches } = useLive(api.branches, ["branch"]);
  const { data: ops } = useLive(api.operations, ["operation"]);
  useNow(10000);
  // Installs in progress, by node.
  const installOps = (ops ?? []).filter((o) => o.kind === "runtime.install" || o.kind === "runtime.extension.install");
  const installing = installOps.filter((o) => o.state === "running" && o.kind === "runtime.install");

  return (
    <section className="page">
      <header className="page-head">
        <h1>{t("Cluster")}</h1>
        <span className="spacer" />
        {cluster && (
          <span className="muted mono">
            {cluster.mode === "single" ? "single node" : `${cluster.nodes.filter((n) => !n.down).length}/${cluster.nodes.length} up`}
            {cluster.nodes.some((n) => n.protocol > cluster.protocol) && (
              <span className="warn" title={t("Newer features wait until every node is upgraded (cluster protocol {protocol})", { protocol: cluster.protocol })}>
                {" "}· upgrading
              </span>
            )}
          </span>
        )}
      </header>
      <ErrorLine error={error} />
      {cluster?.nodes.some((n) => n.id_problem) && (
        <p className="warn" role="alert">
          {t("Some nodes use other db-branch user ids than the cluster and take no new branches or replicas until they are fixed (db-branch cluster align-ids).")}
        </p>
      )}
      <div className="nodes">
        {cluster?.nodes.map((n) => (
          <NodeColumn
            key={n.name}
            node={n}
            branches={(branches ?? []).filter((b) => b.node === n.name)}
          />
        ))}
      </div>
      {cluster && <Engines nodes={cluster.nodes} installing={installing} installOps={installOps} />}
    </section>
  );
}

function NodeColumn({ node, branches }: { node: ClusterNode; branches: { name: string; status: string }[] }) {
  const used = node.pool_size - node.pool_free;
  const fill = node.pool_size > 0 ? used / node.pool_size : 0;
  return (
    <article className={`node ${node.down ? "node-down" : ""}`}>
      <header className="node-head">
        <Status status={node.down ? "lost" : "ready"} reason={node.down && node.last_seen ? t("last seen {when}", { when: relative(node.last_seen) }) : null} />
        <span className="mono strong">{node.name}</span>
        {node.leader && (
          <span className="leader" title={t("Leader")}>
            L
          </span>
        )}
        <span className="spacer" />
        <span className={`voting ${node.voter ? "voting-voter" : ""}`}>{node.voter ? t("Voter") : t("Non-voter")}</span>
        <Info label={t("About voters")}>
          {t("Only an odd number of nodes, at most five, vote on cluster changes, so writes wait for few nodes and a split cannot leave two halves. The others keep a full copy and are promoted automatically when a voter is lost.")}
        </Info>
        <span className="mono muted node-host" title={`version ${node.version}`}>
          {node.host}
        </span>
      </header>
      <div className="node-section">
        <h3>{t("Pool")}</h3>
        <span className={`pool ${fill > 0.9 ? "pool-bad" : fill > 0.8 ? "pool-warn" : ""}`} title={t("{used} used of {total}", { used: bytes(used), total: bytes(node.pool_size) })}>
          <span className="bar">
            <span className="bar-own" style={{ width: `${Math.max(1, fill * 100)}%` }} />
          </span>
          <span className="mono">{bytes(node.pool_free)} free</span>
        </span>
      </div>
      {node.arc_max_mb > 0 && (
        <div className="node-section">
          <h3>{t("ZFS ARC max")}</h3>
          <span className="mono">{bytes(node.arc_max_mb * 1024 * 1024)}</span>
          {node.arc_problem && (
            <span className="warn" title={node.arc_problem}>
              {" "}
              {node.arc_problem}
            </span>
          )}
        </div>
      )}
      {node.id_problem && (
        <div className="node-section">
          <h3>{t("db-branch ids")}</h3>
          <span className="mono">{node.service_ids ? `uid ${node.service_ids.uid} / gid ${node.service_ids.gid}` : "—"}</span>
          <span className="warn" role="alert">
            {" "}
            {node.id_problem}
          </span>
        </div>
      )}
      <NodeSystemInfo system={node.system} />
      {!node.down && <NodeMetrics node={node.name} />}
      <div className="node-section">
        <h3>{t("Branches")}</h3>
        <div className="cells">
          {branches.map((b) => (
            <span key={b.name} className="cell" title={`${b.name} · ${b.status}`}>
              <Status status={b.status} />
            </span>
          ))}
          {branches.length === 0 && <span className="muted">—</span>}
        </div>
      </div>
    </article>
  );
}

// NodeSystemInfo shows what the node runs on. Nodes of mixed distributions
// matter for PostgreSQL (docs/mixed-os.md), so the key is shown with the name.
function NodeSystemInfo({ system }: { system?: NodeSystem }) {
  const os = osLabel(system);
  const zfs = zfsLabel(system?.zfs);
  return (
    <div className="node-section">
      <h3>{t("System")}</h3>
      <dl className="kv">
        <dt>{t("OS")}</dt>
        <dd className="mono" title={os.title}>
          {os.text}
        </dd>
        <dt>{t("Kernel")}</dt>
        <dd className="mono">{system?.kernel || "unknown"}</dd>
        <dt>{t("ZFS")}</dt>
        <dd className="mono" title={zfs.title}>
          {zfs.text}
        </dd>
      </dl>
    </div>
  );
}

// NodeMetrics shows the last hour of a node: CPU, memory, network.
function NodeMetrics({ node }: { node: string }) {
  const { data } = useLive(() => api.nodeMetrics(node), ["node"]);
  const list = data ?? [];
  const times = list.map((m) => m.time);
  const total = list.length ? list[list.length - 1].mem_total : 0;
  const rate = (v: number) => `${bytes(v)}/s`;
  return (
    <div className="node-section metrics">
      <h3>{t("Last hour")}</h3>
      <div className="metric">
        <span className="muted">{t("CPU")}</span>
        <Sparkline label={t("CPU")} values={list.map((m) => m.cpu)} times={times} max={100} format={(v) => `${v.toFixed(0)}%`} />
      </div>
      <div className="metric">
        <span className="muted" title={total ? t("of {total}", { total: bytes(total) }) : undefined}>
          {t("Memory")}
        </span>
        <Sparkline label={t("Memory used")} values={list.map((m) => m.mem_used)} times={times} max={total} format={(v) => bytes(v)} />
      </div>
      <div className="metric">
        <span className="muted">{t("Net in")}</span>
        <Sparkline label={t("Network in")} values={list.map((m) => m.net_rx)} times={times} format={rate} />
      </div>
      <div className="metric">
        <span className="muted">{t("Net out")}</span>
        <Sparkline label={t("Network out")} values={list.map((m) => m.net_tx)} times={times} format={rate} />
      </div>
    </div>
  );
}

function asInstallResult(raw: unknown): RuntimeInstallResult | null {
  if (!raw || typeof raw !== "object") return null;
  const r = raw as Partial<RuntimeInstallResult>;
  if (typeof r.runtime !== "string" || typeof r.status !== "string") return null;
  return r as RuntimeInstallResult;
}

const HINT_KEYS = new Set([
  "This build uses OpenSSL 1.1, which is not included in Ubuntu 24.04 or newer.",
  "This build uses OpenSSL 1.0, which is not included in modern distributions.",
  "Install libaio1t64 (or libaio1 on older releases).",
  "Install libncurses6 (or libncurses5 on older releases).",
  "Install libncurses6.",
  "Install libnuma1.",
  "Install libxml2.",
  "This build links an ICU version from another distribution release.",
  "Install libstdc++6.",
]);

export function formatCompatIssue(issue: CompatIssue): string {
  const binary = issue.binary || "runtime";
  let base: string;
  switch (issue.kind) {
    case "glibc":
    case "glibcxx":
    case "cxxabi": {
      const prefix = issue.kind.toUpperCase();
      const req = issue.required?.startsWith(prefix + "_") ? issue.required : `${prefix}_${issue.required ?? ""}`;
      base = issue.host
        ? t("{binary} requires {required} or newer, but this host provides {host}.", { binary, required: req, host: issue.host })
        : t("{binary} requires {required}, which is not available on this host.", { binary, required: req });
      break;
    }
    case "missing_library":
      base = t("{binary} requires {library}, which is not installed on this host.", { binary, library: issue.library ?? "" });
      break;
    case "missing_symbol":
      base = t("{binary} requires symbol {required} from {library}, which is not available in this runtime.", { binary, library: issue.library ?? "postgres", required: issue.required ?? "" });
      break;
    case "wrong_arch":
      base = t("{binary} is built for {required}, not {host}.", { binary, required: issue.required ?? "", host: issue.host ?? "" });
      break;
    default:
      base = `${binary} ${issue.library ?? ""} ${issue.required ?? ""}`.trim();
  }
  if (!issue.hint) return base;
  const hint = HINT_KEYS.has(issue.hint) ? t(issue.hint) : issue.hint;
  return `${base} (${hint})`;
}

export function RuntimeInstallFailures({
  ops,
  nodes,
  dismissed,
  onDismiss,
}: {
  ops: Array<Operation | RuntimeInstallOperation>;
  nodes: ClusterNode[];
  dismissed: string[];
  onDismiss: (opId: string) => void;
}) {
  const latestByRuntime = new Map<string, Operation | RuntimeInstallOperation>();
  for (const op of ops) {
    if (!latestByRuntime.has(op.target.name)) {
      latestByRuntime.set(op.target.name, op);
    }
  }
  const failed = [...latestByRuntime.values()].filter(
    (op) =>
      op.state === "failed" &&
      !dismissed.includes(op.id) &&
      !(nodes.length > 0 && nodes.every((n) => n.runtimes.includes(op.target.name))),
  );
  if (failed.length === 0) return null;

  return (
    <div className="install-failures">
      {failed.map((op) => {
        const res = asInstallResult(op.result);
        const nodeFailures = res?.nodes ?? [];
        const issues = res?.issues ?? [];
        return (
          <div key={op.id} className="upgrade-box upgrade-bad install-failure" role="alert">
            <div className="install-failure-head">
              <p className="upgrade-headline">{t("Could not install {runtime}", { runtime: op.target.name })}</p>
              <button type="button" className="text-button" onClick={() => onDismiss(op.id)}>
                {t("Dismiss")}
              </button>
            </div>
            {nodeFailures.length > 0 ? (
              <ul className="plain-list install-failure-list">
                {nodeFailures.map((nf) => (
                  <li key={nf.node}>
                    <span className="mono strong">{nf.node}</span>
                    {nf.distro && <span className="muted mono"> ({nf.distro})</span>}
                    {nf.issues && nf.issues.length > 0 ? (
                      <ul className="install-issue-list">
                        {nf.issues.map((is, idx) => (
                          <li key={idx}>{formatCompatIssue(is)}</li>
                        ))}
                      </ul>
                    ) : (
                      <div className="small">
                        <ErrorText error={serverError(nf.error, nf.code || "unknown")} />
                      </div>
                    )}
                  </li>
                ))}
              </ul>
            ) : issues.length > 0 ? (
              <ul className="install-issue-list">
                {issues.map((is, idx) => (
                  <li key={idx}>{formatCompatIssue(is)}</li>
                ))}
              </ul>
            ) : (
              <p className="small upgrade-error">
                <ErrorText error={op.error ? serverError(op.error, res?.code ?? "unknown") : t("Install failed.")} />
              </p>
            )}
            {(res?.code === "runtime_incompatible" || res?.suggestion) && (
              <p className="muted small">
                {t("Choose another version in the same major series that supports this host, or check available versions.")}
              </p>
            )}
          </div>
        );
      })}
    </div>
  );
}

// Engines lists every engine version against every node, so it is plain
// where each one is, what uses it, and what can be added. Installing and
// removing act on the whole cluster.
function Engines({ nodes, installing, installOps = [] }: { nodes: ClusterNode[]; installing: Operation[]; installOps?: Operation[] }) {
  const { data: report } = useLive(api.availableRuntimesReport, ["runtime"]);
  const available = report?.items;
  const { data: bases } = useLive(api.bases, ["base"]);
  const { data: branches } = useLive(api.branches, ["branch"]);
  const [adding, setAdding] = useState(false);
  const [removing, setRemoving] = useState<string | null>(null);
  const [managingExt, setManagingExt] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [dismissed, setDismissed] = useState<string[]>([]);
  const pending = (rt: string, node: string) => installing.some((o) => o.target.name === rt && (o.node ?? node) === node);
  const installed = [...new Set(nodes.flatMap((n) => n.runtimes))];
  const busy = [...new Set(installing.map((o) => o.target.name))].filter((r) => !installed.includes(r));
  const rows = [...installed, ...busy].sort();
  const uses = (rt: string) => (bases ?? []).filter((b) => b.runtime === rt).length + (branches ?? []).filter((b) => b.runtime === rt).length;
  const install = (rt: string) => api.installRuntime(rt).then(() => setError(null), (e: unknown) => setError(e));
  const addable = (available ?? []).filter((r) => !nodes.every((n) => n.runtimes.includes(r.runtime)));

  return (
    <section className="engines">
      <header className="section-head">
        <h2>
          Engines{" "}
          <Info label={t("About engines")}>
            {t("An engine version (e.g. MySQL 8.4) must be installed before bases can use it. Installing puts it on every node, so branches can start anywhere. An engine in use by a base or branch cannot be removed.")}
          </Info>
        </h2>
        {can("runtime.install") && (
          <button onClick={() => setAdding(true)} disabled={addable.length === 0} title={addable.length === 0 ? t("Every available version is installed") : undefined}>
            <Icon name="plus" /> {t("Add engine")}
          </button>
        )}
      </header>
      <ErrorLine error={error} />
      <RuntimeInstallFailures ops={installOps.filter((o) => o.kind === "runtime.install")} nodes={nodes} dismissed={dismissed} onDismiss={(id) => setDismissed((d) => [...d, id])} />
      {rows.length === 0 ? (
        <p className="muted">{t("No engines yet. Add one to create bases.")}</p>
      ) : (
        <div className="table-wrap">
          <table className="rows">
            <thead>
              <tr>
                <th>{t("Engine")}</th>
                {nodes.map((n) => (
                  <th key={n.name} className="mono">
                    {n.name}
                  </th>
                ))}
                <th>{t("Used by")}</th>
                <th aria-label={t("Actions")} />
              </tr>
            </thead>
            <tbody>
              {rows.map((rt) => {
                const missing = nodes.filter((n) => !n.runtimes.includes(rt) && !pending(rt, n.name) && !n.down);
                const used = uses(rt);
                return (
                  <tr key={rt}>
                    <td>
                      <Engine runtime={rt} />
                      {rt.startsWith("postgres@") && (
                        <div className="muted" style={{ fontSize: "12px", marginTop: "2px" }}>
                          {[...new Set(nodes.flatMap((n) => (n.extensions?.[rt] ?? []).map((e) => e.name)))].sort().join(", ")}
                        </div>
                      )}
                    </td>
                    {nodes.map((n) => (
                      <td key={n.name}>
                        {n.runtimes.includes(rt) ? (
                          <span className="ok" title={t("Installed")}>
                            ✓
                          </span>
                        ) : pending(rt, n.name) ? (
                          <span className="muted">
                            <Status status="provisioning" /> installing
                          </span>
                        ) : (
                          <span className="muted" title={n.down ? t("Node is down") : t("Not installed")}>
                            —
                          </span>
                        )}
                      </td>
                    ))}
                    <td className="muted">{used === 0 ? "—" : t("{n} base/branches", { n: used })}</td>
                    <td className="col-actions">
                      {rt.startsWith("postgres@") && missing.length < nodes.length && (
                        <button className="text-button" onClick={() => setManagingExt(rt)}>
                          {t("Extensions")}
                        </button>
                      )}
                      {can("runtime.install") && missing.length > 0 && (
                        <button className="text-button" onClick={() => install(rt)} title={t("Install on {nodes}", { nodes: missing.map((n) => n.name).join(", ") })}>
                          {missing.length === nodes.length ? t("Install on all") : t("Install on {n} missing", { n: missing.length })}
                        </button>
                      )}
                      {can("runtime.install") && missing.length === 0 && used === 0 && !busy.includes(rt) && (
                        <button className="text-button danger" onClick={() => setRemoving(rt)}>
                          {t("Remove")}
                        </button>
                      )}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      {adding && (
        <AddEngine
          available={addable}
          warnings={report?.warnings ?? []}
          onClose={() => setAdding(false)}
          onInstall={(rt) => install(rt).then(() => setAdding(false))}
        />
      )}
      {removing && (
        <Dialog title={t("Remove {name}?", { name: removing })} onClose={() => setRemoving(null)}>
          <p>{t("It is uninstalled from every node. Nothing uses it now; you can install it again later.")}</p>
          <div className="form-actions">
            <button onClick={() => setRemoving(null)}>{t("Cancel")}</button>
            <button
              className="danger-button"
              onClick={() =>
                api.removeRuntime(removing).then(
                  () => (setRemoving(null), setError(null)),
                  (e: unknown) => (setRemoving(null), setError(e)),
                )
              }
            >
              {t("Remove")}
            </button>
          </div>
        </Dialog>
      )}
      {managingExt && <RuntimeExtensionsManager runtime={managingExt} ops={installOps} onClose={() => setManagingExt(null)} />}
    </section>
  );
}

function runtimeSeriesOf(r: Runtime): string {
  const base = r.version.split("-")[0];
  const parts = base.split(".");
  return (r.engine === "mysql" || r.engine === "mariadb") && parts.length >= 2 ? `${parts[0]}.${parts[1]}` : parts[0] ?? "";
}

// AddEngine offers the versions not yet everywhere, with search, series filtering,
// built-in indicators, and host/cluster compatibility reasons.
export function AddEngine({
  available,
  warnings = [],
  onClose,
  onInstall,
}: {
  available: Runtime[];
  warnings?: string[];
  onClose: () => void;
  onInstall: (rt: string) => void;
}) {
  const caps = useCapabilities();
  const [query, setQuery] = useState("");
  const [engineFilter, setEngineFilter] = useState("all");
  const [seriesFilter, setSeriesFilter] = useState("");

  const engines = [...new Set(available.map((r) => r.engine))];
  const engineScoped = engineFilter === "all" ? available : available.filter((r) => r.engine === engineFilter);
  const seriesOptions = [...new Set(engineScoped.map(runtimeSeriesOf).filter(Boolean))];
  const q = query.trim().toLowerCase();
  const filtered = engineScoped.filter((r) => {
    if (seriesFilter && runtimeSeriesOf(r) !== seriesFilter) return false;
    if (q && !r.runtime.toLowerCase().includes(q) && !r.version.toLowerCase().includes(q)) return false;
    return true;
  });
  const visibleEngines = [...new Set(filtered.map((r) => r.engine))];

  return (
    <Drawer title={t("Add engine")} onClose={onClose}>
      <p className="muted">{t("Installs on every node. Takes a minute or two; progress shows in the Engines table.")}</p>
      {warnings.length > 0 && (
        <div className="upgrade-box upgrade-warn" role="status">
          <p className="upgrade-headline small">{t("Could not reach some upstream repositories; showing cached/built-in versions.")}</p>
          <ul className="plain-list small muted">
            {warnings.map((w, i) => (
              <li key={i}>{w}</li>
            ))}
          </ul>
        </div>
      )}
      <div className="engine-filters">
        <input
          type="search"
          aria-label={t("Search versions")}
          placeholder={t("Search versions")}
          value={query}
          onChange={(e) => setQuery(e.target.value)}
        />
        {engines.length > 1 && (
          <div className="segmented small">
            <button type="button" className={engineFilter === "all" ? "active" : ""} onClick={() => { setEngineFilter("all"); setSeriesFilter(""); }}>
              {t("All")}
            </button>
            {engines.map((e) => (
              <button type="button" key={e} className={engineFilter === e ? "active" : ""} onClick={() => { setEngineFilter(e); setSeriesFilter(""); }}>
                {engineDisplayName(caps, e)}
              </button>
            ))}
          </div>
        )}
        {seriesOptions.length > 1 && (
          <div className="segmented small">
            <button type="button" className={seriesFilter === "" ? "active" : ""} onClick={() => setSeriesFilter("")}>
              {t("All")}
            </button>
            {seriesOptions.map((s) => (
              <button type="button" key={s} className={seriesFilter === s ? "active" : ""} onClick={() => setSeriesFilter(s)}>
                {s}
              </button>
            ))}
          </div>
        )}
      </div>
      {visibleEngines.length === 0 ? (
        <p className="muted">{t("No versions match.")}</p>
      ) : (
        visibleEngines.map((e) => (
          <div key={e} className="engine-group">
            <h3>{engineDisplayName(caps, e)}</h3>
            <ul className="plain-list">
              {filtered
                .filter((r) => r.engine === e)
                .map((r) => {
                  const compatible = r.compatible !== false;
                  return (
                    <li key={r.runtime} className={`engine-choice${compatible ? "" : " engine-incompat"}`}>
                      <div className="engine-choice-info">
                        <span>
                          <Engine runtime={r.runtime} />
                          {r.builtin && <span className="badge">{t("built-in")}</span>}
                        </span>
                        {!compatible && r.reason && <span className="muted small">{r.reason}</span>}
                      </div>
                      <span className="spacer" />
                      <button disabled={!compatible} title={!compatible ? r.reason : undefined} onClick={() => onInstall(r.runtime)}>
                        {t("Install")}
                      </button>
                    </li>
                  );
                })}
            </ul>
          </div>
        ))
      )}
    </Drawer>
  );
}

function RuntimeExtensionsManager({ runtime, ops, onClose }: { runtime: string; ops: Operation[]; onClose: () => void }) {
  const { data: report, error: loadErr } = useLive(() => api.availableRuntimeExtensions(runtime), ["runtime", "operation", "node"]);
  const [actionErr, setActionErr] = useState<unknown>(null);
  const [dismissed, setDismissed] = useState<string[]>([]);
  const extOps = ops.filter((o) => o.kind === "runtime.extension.install" && o.target.name.startsWith(runtime + "/"));
  const busyExtensions = extOps
    .filter((o) => o.state === "running")
    .map((o) => o.target.name.slice(runtime.length + 1));
  const latestByExt = new Map<string, Operation>();
  for (const op of extOps) {
    if (!latestByExt.has(op.target.name)) {
      latestByExt.set(op.target.name, op);
    }
  }
  const failedOps = [...latestByExt.values()].filter((o) => o.state === "failed" && !dismissed.includes(o.id));
  const restartNotices = extOps
    .filter((o) => o.state === "succeeded")
    .map((o) => asInstallResult(o.result))
    .filter((r): r is RuntimeInstallResult => Boolean(r && r.restart_required && r.restart_required.length > 0))
    .map((r) => `${r.extension ?? "extension"} (${(r.restart_required ?? []).join(", ")})`);

  const install = (extName: string) => {
    setActionErr(null);
    return api.installRuntimeExtension(runtime, extName).then(
      () => {},
      (e: unknown) => setActionErr(e),
    );
  };
  const remove = (extName: string) => {
    setActionErr(null);
    return api.removeRuntimeExtension(runtime, extName).then(
      () => {},
      (e: unknown) => setActionErr(e),
    );
  };

  return (
    <RuntimeExtensionsDrawer
      runtime={runtime}
      available={report?.items}
      warnings={report?.warnings ?? []}
      busyExtensions={busyExtensions}
      restartNotices={restartNotices}
      failedOps={failedOps}
      onDismissFailure={(id) => setDismissed((d) => [...d, id])}
      error={actionErr ?? loadErr}
      onClose={onClose}
      onInstall={install}
      onRemove={remove}
    />
  );
}

export function RuntimeExtensionsDrawer({
  runtime,
  available,
  warnings,
  busyExtensions = [],
  restartNotices = [],
  failedOps = [],
  onDismissFailure,
  canInstall = can("runtime.install"),
  canRemove = can("runtime.remove"),
  error,
  onClose,
  onInstall,
  onRemove,
}: {
  runtime: string;
  available?: AvailableExtension[];
  warnings: string[];
  busyExtensions?: string[];
  restartNotices?: string[];
  failedOps?: Array<Operation | RuntimeInstallOperation>;
  onDismissFailure?: (id: string) => void;
  canInstall?: boolean;
  canRemove?: boolean;
  error?: unknown;
  onClose: () => void;
  onInstall: (extName: string) => void;
  onRemove: (extName: string) => void;
}) {
  return (
    <Drawer title={t("Extensions for {runtime}", { runtime })} onClose={onClose}>
      <p className="muted">{t("Installed across cluster nodes. Except for pgvector and hypopg, an admin must run CREATE EXTENSION on the base (Base SQL); branches inherit it.")}</p>
      <ErrorLine error={error} />
      {failedOps.length > 0 && <RuntimeInstallFailures ops={failedOps} nodes={[]} dismissed={[]} onDismiss={(id) => onDismissFailure?.(id)} />}
      {warnings.map((w, i) => (
        <p key={i} className="upgrade-box upgrade-warn" role="status">
          {w}
        </p>
      ))}
      {restartNotices.length > 0 && (
        <div className="upgrade-box upgrade-warn" role="status">
          <p className="upgrade-headline">{t("Restart required for running instances to load preload libraries")}</p>
          <p>{restartNotices.join("; ")}</p>
        </div>
      )}
      {!available ? (
        <p className="muted">{t("Loading...")}</p>
      ) : available.length === 0 ? (
        <p className="muted">{t("No extensions available for this runtime.")}</p>
      ) : (
        <ul className="runtime-pick-list">
          {available.map((ext) => {
            const busy = busyExtensions.includes(ext.name);
            return (
              <li key={ext.name} className={`runtime-pick-item ${ext.compatible ? "" : "runtime-pick-incompat"}`.trim()}>
                <div className="runtime-pick-info">
                  <div className="runtime-pick-head">
                    <code>{ext.name}</code>
                    {ext.version && <span className="muted">{ext.version}</span>}
                    {ext.preload && <span className="badge badge-builtin">{t("preload")}</span>}
                    {ext.installed && <span className="ok">{t("Installed")}</span>}
                  </div>
                  {ext.description && <p className="muted runtime-pick-reason">{ext.description}</p>}
                  {!ext.compatible && ext.reason && <p className="muted runtime-pick-reason">{ext.reason}</p>}
                </div>
                <span className="spacer" />
                {ext.installed
                  ? canRemove && (
                      <button className="text-button danger" disabled={busy} onClick={() => onRemove(ext.name)}>
                        {t("Remove")}
                      </button>
                    )
                  : canInstall && (
                      <button disabled={!ext.compatible || busy} title={!ext.compatible ? ext.reason : undefined} onClick={() => onInstall(ext.name)}>
                        {busy ? t("Installing...") : t("Install")}
                      </button>
                    )}
              </li>
            );
          })}
        </ul>
      )}
    </Drawer>
  );
}
