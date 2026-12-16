import { ReactNode, useContext, useState } from "react";
import { api, QuotaStatus, UsageReport } from "../api";
import { ErrorLine } from "../components/ui";
import { bytes, relative } from "../lib/format";
import { GoContext } from "../lib/gocontext";
import { t } from "../lib/i18n";
import { useLive, useNow } from "../lib/live";
import { ADMIN } from "../lib/nav";

type Tab = "branches" | "users" | "teams" | "bases";
type SortField = "size" | "accessed" | "created" | "name";

function statusClass(status: QuotaStatus): string {
  if (status === "exceeded") return "badge bad";
  if (status === "warning") return "badge warn";
  return "badge ok";
}

function formatLimitCell(limitBytes: number, pct: number): string {
  if (limitBytes <= 0) return "—";
  return `${bytes(limitBytes)} (${pct.toFixed(1)}%)`;
}

export function UsageView({
  report,
  now,
  tab,
  sortBy,
  order,
  onTab,
  onSort,
  onOrder,
  onOpen,
}: {
  report: UsageReport;
  now: number;
  tab: Tab;
  sortBy: SortField;
  order: "desc" | "asc";
  onTab: (next: Tab) => void;
  onSort: (next: SortField) => void;
  onOrder: (next: "desc" | "asc") => void;
  onOpen: (href: string) => void;
}): ReactNode {
  return (
    <section className="page usage-page">
      <header className="page-head">
        <div>
          <h1>{t("Disk Usage & Quotas")}</h1>
          <p className="muted small">
            {t("Cached ZFS written + snapshot consumption across cluster nodes (bases are reported separately from user and team quotas).")}
          </p>
        </div>
        <div className="storage-controls">
          <select aria-label="Sort by" value={sortBy} onChange={(e) => onSort(e.target.value as SortField)}>
            <option value="size">{t("Size")}</option>
            <option value="accessed">{t("Last accessed")}</option>
            <option value="created">{t("Created")}</option>
            <option value="name">{t("Name")}</option>
          </select>
          <button type="button" className="small" onClick={() => onOrder(order === "desc" ? "asc" : "desc")}>
            {order === "desc" ? t("Largest / newest first") : t("Smallest / oldest first")}
          </button>
        </div>
      </header>

      <div className="segmented tabs" role="tablist" aria-label="Usage breakdown">
        {(
          [
            ["branches", `${t("Branches")} (${report.branches.length})`],
            ["users", `${t("Users")} (${report.users.length})`],
            ["teams", `${t("Teams")} (${report.teams.length})`],
            ["bases", `${t("Bases")} (${report.bases.length})`],
          ] as [Tab, string][]
        ).map(([k, label]) => (
          <button key={k} type="button" role="tab" aria-selected={tab === k} className={tab === k ? "on" : ""} onClick={() => onTab(k)}>
            {label}
          </button>
        ))}
      </div>

      {tab === "branches" && (
        <div className="table-wrap">
          <table className="hg-table">
            <thead>
              <tr>
                <th>{t("Branch")}</th>
                <th>{t("Owner")}</th>
                <th>{t("Team")}</th>
                <th className="num">{t("Written")}</th>
                <th className="num">{t("Snapshots")}</th>
                <th className="num">{t("Total")}</th>
                <th className="num">{t("Limit")}</th>
                <th>{t("Status")}</th>
                <th>{t("Last accessed")}</th>
                <th>{t("Created")}</th>
              </tr>
            </thead>
            <tbody>
              {report.branches.length === 0 ? (
                <tr>
                  <td colSpan={10} className="muted">
                    {t("No branches.")}
                  </td>
                </tr>
              ) : (
                report.branches.map((b) => (
                  <tr key={b.name}>
                    <td>
                      <a
                        href={`${ADMIN}/branches/${encodeURIComponent(b.name)}`}
                        onClick={(e) => {
                          e.preventDefault();
                          onOpen(`${ADMIN}/branches/${encodeURIComponent(b.name)}`);
                        }}
                      >
                        <span className="mono">{b.name}</span>
                      </a>
                    </td>
                    <td>{b.owner_name || b.owner || "—"}</td>
                    <td>{b.team || "—"}</td>
                    <td className="num mono">{bytes(b.written_bytes)}</td>
                    <td className="num mono">{bytes(b.snapshots_bytes)}</td>
                    <td className="num mono strong">{bytes(b.total_bytes)}</td>
                    <td className="num mono">{formatLimitCell(b.limit_bytes, b.usage_percent)}</td>
                    <td>
                      <span className={statusClass(b.status)}>{b.status}</span>
                    </td>
                    <td className="muted small">{b.last_accessed_at ? relative(b.last_accessed_at, now) : "—"}</td>
                    <td className="muted small">{b.created_at ? relative(b.created_at, now) : "—"}</td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>
      )}

      {tab === "users" && (
        <div className="table-wrap">
          <table className="hg-table">
            <thead>
              <tr>
                <th>{t("User")}</th>
                <th>{t("Team")}</th>
                <th className="num">{t("Branches")}</th>
                <th className="num">{t("Written")}</th>
                <th className="num">{t("Snapshots")}</th>
                <th className="num">{t("Total")}</th>
                <th className="num">{t("Limit")}</th>
                <th>{t("Status")}</th>
              </tr>
            </thead>
            <tbody>
              {report.users.length === 0 ? (
                <tr>
                  <td colSpan={8} className="muted">
                    {t("No user usage recorded.")}
                  </td>
                </tr>
              ) : (
                report.users.map((u) => (
                  <tr key={u.user}>
                    <td>{u.display_name || u.user}</td>
                    <td>{u.team || "—"}</td>
                    <td className="num mono">{u.branch_count}</td>
                    <td className="num mono">{bytes(u.written_bytes)}</td>
                    <td className="num mono">{bytes(u.snapshots_bytes)}</td>
                    <td className="num mono strong">{bytes(u.total_bytes)}</td>
                    <td className="num mono">{formatLimitCell(u.limit_bytes, u.usage_percent)}</td>
                    <td>
                      <span className={statusClass(u.status)}>{u.status}</span>
                    </td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>
      )}

      {tab === "teams" && (
        <div className="table-wrap">
          <table className="hg-table">
            <thead>
              <tr>
                <th>{t("Team")}</th>
                <th className="num">{t("Branches")}</th>
                <th className="num">{t("Written")}</th>
                <th className="num">{t("Snapshots")}</th>
                <th className="num">{t("Total")}</th>
                <th className="num">{t("Limit")}</th>
                <th>{t("Status")}</th>
              </tr>
            </thead>
            <tbody>
              {report.teams.length === 0 ? (
                <tr>
                  <td colSpan={7} className="muted">
                    {t("No team usage recorded.")}
                  </td>
                </tr>
              ) : (
                report.teams.map((tm) => (
                  <tr key={tm.team}>
                    <td className="mono">{tm.team}</td>
                    <td className="num mono">{tm.branch_count}</td>
                    <td className="num mono">{bytes(tm.written_bytes)}</td>
                    <td className="num mono">{bytes(tm.snapshots_bytes)}</td>
                    <td className="num mono strong">{bytes(tm.total_bytes)}</td>
                    <td className="num mono">{formatLimitCell(tm.limit_bytes, tm.usage_percent)}</td>
                    <td>
                      <span className={statusClass(tm.status)}>{tm.status}</span>
                    </td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>
      )}

      {tab === "bases" && (
        <div className="table-wrap">
          <table className="hg-table">
            <thead>
              <tr>
                <th>{t("Base")}</th>
                <th className="num">{t("Nodes")}</th>
                <th className="num">{t("Written")}</th>
                <th className="num">{t("Snapshots")}</th>
                <th className="num">{t("Total")}</th>
                <th>{t("Created")}</th>
              </tr>
            </thead>
            <tbody>
              {report.bases.length === 0 ? (
                <tr>
                  <td colSpan={6} className="muted">
                    {t("No bases.")}
                  </td>
                </tr>
              ) : (
                report.bases.map((b) => (
                  <tr key={b.name}>
                    <td>
                      <a
                        href={`${ADMIN}/bases/${encodeURIComponent(b.name)}`}
                        onClick={(e) => {
                          e.preventDefault();
                          onOpen(`${ADMIN}/bases/${encodeURIComponent(b.name)}`);
                        }}
                      >
                        <span className="mono">{b.name}</span>
                      </a>
                    </td>
                    <td className="num mono">{b.node_count}</td>
                    <td className="num mono">{bytes(b.written_bytes)}</td>
                    <td className="num mono">{bytes(b.snapshots_bytes)}</td>
                    <td className="num mono strong">{bytes(b.total_bytes)}</td>
                    <td className="muted small">{b.created_at ? relative(b.created_at, now) : "—"}</td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>
      )}

      <section style={{ marginTop: "20px" }}>
        <header style={{ marginBottom: "8px" }}>
          <h2>{t("Cleanup candidates")}</h2>
          <p className="muted small">{t("Large branches that have not been accessed recently (7+ days idle).")}</p>
        </header>
        {report.cleanup_candidates.length === 0 ? (
          <p className="muted small">{t("No stale branches found.")}</p>
        ) : (
          <div className="table-wrap">
          <table className="hg-table">
            <thead>
              <tr>
                <th>{t("Branch")}</th>
                <th>{t("Owner")}</th>
                <th>{t("Team")}</th>
                <th className="num">{t("Total")}</th>
                <th className="num">{t("Idle")}</th>
              </tr>
            </thead>
            <tbody>
              {report.cleanup_candidates.map((c) => (
                <tr key={c.name}>
                  <td>
                    <a
                      href={`${ADMIN}/branches/${encodeURIComponent(c.name)}`}
                      onClick={(e) => {
                        e.preventDefault();
                        onOpen(`${ADMIN}/branches/${encodeURIComponent(c.name)}`);
                      }}
                    >
                      <span className="mono">{c.name}</span>
                    </a>
                  </td>
                  <td>{c.owner_name || c.owner || "—"}</td>
                  <td>{c.team || "—"}</td>
                  <td className="num mono strong">{bytes(c.total_bytes)}</td>
                  <td className="num mono">{t("{days}d", { days: c.idle_days })}</td>
                </tr>
              ))}
            </tbody>
          </table>
          </div>
        )}
      </section>
    </section>
  );
}

export function Usage() {
  const go = useContext(GoContext);
  const [tab, setTab] = useState<Tab>("branches");
  const [sortBy, setSortBy] = useState<SortField>("size");
  const [order, setOrder] = useState<"desc" | "asc">("desc");
  const now = useNow();
  const { data: report, error } = useLive(
    () => api.usage({ sort: sortBy, order }),
    ["branch", "base", "setting", `@${sortBy}:${order}`],
  );
  return (
    <>
      <ErrorLine error={error} />
      {report && (
        <UsageView
          report={report}
          now={now}
          tab={tab}
          sortBy={sortBy}
          order={order}
          onTab={setTab}
          onSort={setSortBy}
          onOrder={setOrder}
          onOpen={go}
        />
      )}
    </>
  );
}
