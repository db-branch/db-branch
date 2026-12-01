// Helpers for the paid history module as the console shows it. Pure.
import type { Capabilities, HistoryRestorePreview, HistoryStatus, HistoryTx } from "../api";

// hasHistoryModule: the history module is loaded (capabilities list "name version").
export function hasHistoryModule(caps: Pick<Capabilities, "modules"> | undefined): boolean {
  return !!caps?.modules.some((m) => m === "history" || m.startsWith("history "));
}

// hasRestorePreview reports whether the installed history module advertises dry-run restore preview.
export function hasRestorePreview(status: Pick<HistoryStatus, "capabilities"> | undefined): boolean {
  return !!status?.capabilities?.includes("restore_dry_run");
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

