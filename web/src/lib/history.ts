// Helpers for the paid history module as the console shows it. Pure.
import type { Capabilities, HistoryRestorePreview, HistoryStatus, HistoryTx, Line } from "../api";

// hasHistoryModule: the history module is loaded (capabilities list "name version").
export function hasHistoryModule(caps: Pick<Capabilities, "modules"> | undefined): boolean {
  return !!caps?.modules.some((m) => m === "history" || m.startsWith("history "));
}

// hasRestorePreview reports whether the installed history module advertises dry-run restore preview.
export function hasRestorePreview(status: Pick<HistoryStatus, "capabilities"> | undefined): boolean {
  return !!status?.capabilities?.includes("restore_dry_run");
}

// hasForkAt reports whether the installed history module supports point-in-time fork.
export function hasForkAt(status: Pick<HistoryStatus, "capabilities"> | undefined): boolean {
  return !!status?.capabilities?.includes("fork_at");
}

// prepareHistoryRestore checks whether the target node's history module supports
// dry-run preview before calling POST /restore with dry_run: true, because older
// history releases ignore dry_run and would execute a real restore.
export async function prepareHistoryRestore(
  node: string | undefined,
  knownSupported: boolean | undefined,
  fetchStatus: (node?: string) => Promise<HistoryStatus>,
  fetchPreview: () => Promise<HistoryRestorePreview>,
): Promise<{ supported: boolean; known: boolean; preview: HistoryRestorePreview | null }> {
  let supported = knownSupported;
  let known = knownSupported !== undefined;
  if (supported === undefined) {
    try {
      supported = hasRestorePreview(await fetchStatus(node));
      known = true;
    } catch {
      return { supported: false, known: false, preview: null };
    }
  }
  if (!supported) {
    return { supported: false, known, preview: null };
  }
  return { supported: true, known: true, preview: await fetchPreview() };
}

// txNumber: the transaction's sequence number in its GTID ("uuid:42" is 42).
export function txNumber(gtid: string): string {
  return gtid.split(":").pop() ?? gtid;
}

// rowsLabel: "+2 ~1 -0" style counts, leaving out what is zero.
export function rowsLabel(tx: Pick<HistoryTx, "inserted" | "updated" | "deleted" | "ddl">): string {
  if (tx.ddl && tx.inserted + tx.updated + tx.deleted === 0) return "schema";
  return [tx.inserted && `+${tx.inserted}`, tx.updated && `~${tx.updated}`, tx.deleted && `-${tx.deleted}`].filter(Boolean).join(" ") || "no rows";
}

// firstLine: the statement shortened to one line for a list or a tooltip.
export function firstLine(sql: string, max = 90): string {
  const one = sql.replace(/\s+/g, " ").trim();
  return one.length > max ? one.slice(0, max - 1) + "…" : one;
}

export type TxFilter = { text: string; table: string };

// tablesOf: the tables the transactions touched, once each, sorted.
export function tablesOf(items: HistoryTx[]): string[] {
  return [...new Set(items.flatMap((x) => x.tables.map((y) => y.name)))].sort();
}

// filterTxs keeps the transactions that match the search text (in the statement,
// or the transaction number, with or without "#") and touch the table.
export function filterTxs(items: HistoryTx[], f: TxFilter): HistoryTx[] {
  const q = f.text.trim().toLowerCase().replace(/^#/, "");
  return items.filter((x) => (!f.table || x.tables.some((y) => y.name === f.table)) && (!q || x.sql.toLowerCase().includes(q) || txNumber(x.gtid) === q));
}

// mergeLineEvents combines the latest page (newest first) with previously
// loaded older pages (newest first), deduplicates by GTID, and returns
// transactions oldest-first for the graph.
export function mergeLineEvents(newest: HistoryTx[], older: HistoryTx[]): HistoryTx[] {
  const seen = new Set(newest.map((x) => x.gtid));
  return [...newest, ...older.filter((x) => !seen.has(x.gtid))].reverse();
}


// historyRange: the span of time the recorded transactions cover (items newest
// first). The oldest is unknown while older transactions are still unread
// (more), and there is no range at all without a transaction.
export function historyRange(items: HistoryTx[], more: boolean): { newest: string; oldest?: string } | null {
  if (items.length === 0) return null;
  return { newest: items[0].time, oldest: more ? undefined : items[items.length - 1].time };
}

// toLocalInput writes an instant as the local "YYYY-MM-DDTHH:mm:ss" a
// datetime-local field takes and gives back ("" when it is not a time).
export function toLocalInput(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}

// previousTx: the transaction just before gtid in a newest-first list, if it is loaded.
export function previousTx(items: HistoryTx[], gtid: string): HistoryTx | undefined {
  const i = items.findIndex((x) => x.gtid === gtid);
  return i >= 0 ? items[i + 1] : undefined;
}

// lineChoices: which line's transactions to show. The graph draws a line that
// continues another's lane under that lane's number, so there is one choice per
// lane (its newest line, named by the lane). chosen is the person's pick; it
// falls back to the live line when it is none or the branch has no such line.
export function lineChoices(lines: Line[], lanes: Map<number, number>, chosen: number | null): { choices: { line: number; lane: number }[]; line: number } {
  const laneOf = (l: number) => lanes.get(l) ?? l;
  const newest = new Map<number, number>();
  for (const l of [...lines].sort((a, b) => a.line - b.line)) newest.set(laneOf(l.line), l.line);
  const choices = [...newest].map(([lane, line]) => ({ line, lane })).sort((a, b) => a.lane - b.lane);
  const start = lines.find((l) => l.line === chosen) ?? lines.find((l) => l.live) ?? lines[lines.length - 1];
  return { choices, line: start ? newest.get(laneOf(start.line))! : 0 };
}
