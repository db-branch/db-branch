import type { ReactNode } from "react";
import type { HistoryTx } from "../api";
import { formatDateTime, formatTime } from "../lib/format";
import { filterTxs, firstLine, previousTx, rowsLabel, tablesOf, TxFilter, txNumber } from "../lib/history";
import { t } from "../lib/i18n";

// TxTableView lists recorded transactions (newest first) with a search and a
// table filter. The statement opens to its full text. With restore, each row
// can take the branch back to just before or just after it.
export function TxTableView({
  items,
  filter,
  onFilter,
  more,
  loading,
  onMore,
  line,
  restore,
}: {
  items: HistoryTx[];
  filter: TxFilter;
  onFilter: (f: TxFilter) => void;
  more: boolean;
  loading: boolean;
  onMore: () => void;
  line: number;
  restore?: { why?: string; busy: boolean; onRestore: (tx: HistoryTx, when: "before" | "after") => void };
}): ReactNode {
  const shown = filterTxs(items, filter);
  const tables = tablesOf(items);
  return (
    <div className="tx-table">
      {items.length > 0 && <p className="muted small">{t("Recorded transactions of this Branch, newest first.")}</p>}
      {items.length > 0 && (
      <div className="tx-filter">
        <input type="search" value={filter.text} placeholder={t("Search statements")} aria-label={t("Search statements")} onChange={(e) => onFilter({ ...filter, text: e.target.value })} />
        <select value={filter.table} aria-label={t("Table")} onChange={(e) => onFilter({ ...filter, table: e.target.value })}>
          <option value="">{t("All tables")}</option>
          {tables.map((x) => (
            <option key={x} value={x}>
              {x}
            </option>
          ))}
        </select>
        <span className="muted small">{t("line {line}", { line })}</span>
      </div>
      )}
      {items.length === 0 ? (
        <p className="muted small">{t("No transactions recorded yet. Once changes to this Branch are recorded, they are listed here and you can go back to any point.")}</p>
      ) : shown.length === 0 ? (
        <p className="muted small">{t("No match")}</p>
      ) : (
        <div className="hg-table-wrap tx-wrap">
          <table className="hg-table small">
            <thead>
              <tr>
                <th scope="col">#</th>
                <th scope="col">Time</th>
                <th scope="col">Rows</th>
                <th scope="col">Tables</th>
                <th scope="col">Statement</th>
                {restore && <th scope="col">{t("Restore")}</th>}
              </tr>
            </thead>
            <tbody>
              {shown.map((x) => (
                <tr key={x.gtid}>
                  <td className="mono">#{txNumber(x.gtid)}</td>
                  <td className="mono muted" title={formatDateTime(x.time)}>
                    {formatTime(x.time)}
                  </td>
                  <td className="mono">{rowsLabel(x)}</td>
                  <td className="mono small">{x.tables.map((y) => y.name).join(", ")}</td>
                  <td className="mono hg-stmt">
                    {x.sql ? (
                      <details>
                        <summary>{firstLine(x.sql, 100)}</summary>
                        <pre className="hg-sql mono small">{x.sql}</pre>
                        {x.truncated && <span className="muted small">{t("Cut")}</span>}
                      </details>
                    ) : (
                      ""
                    )}
                  </td>
                  {restore && (
                    <td className="tx-restore">
                      <button type="button" disabled={!!restore.why || restore.busy || !previousTx(items, x.gtid)} title={restore.why ?? (previousTx(items, x.gtid) ? t("Go back to just before this transaction") : t("There is no earlier recorded transaction to go back to, or older ones are not loaded yet."))} onClick={() => restore.onRestore(x, "before")}>
                        {t("Restore to just before")}
                      </button>
                      <button type="button" disabled={!!restore.why || restore.busy} title={restore.why ?? t("Go back to just after this transaction")} onClick={() => restore.onRestore(x, "after")}>
                        {t("Restore to just after")}
                      </button>
                    </td>
                  )}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {more && (
        <button type="button" onClick={onMore} disabled={loading}>
          {t("Load older")}
        </button>
      )}
    </div>
  );
}
