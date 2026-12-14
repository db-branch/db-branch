import { useId, type ReactNode } from "react";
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
  restore,
  forkAt,
}: {
  items: HistoryTx[];
  filter: TxFilter;
  onFilter: (f: TxFilter) => void;
  more: boolean;
  loading: boolean;
  onMore: () => void;
  // restore: a row can take the branch back to just before or just after it. picked is the
  // row whose way back is being chosen; panel is what the person confirms there.
  restore?: { why?: string; busy: boolean; picked: { gtid: string; when: "before" | "after" } | null; onPick: (tx: HistoryTx, when: "before" | "after") => void; onClose: () => void; panel: ReactNode };
  // forkAt: a row can open a new independent branch at this transaction without changing the source.
  forkAt?: { why?: string; busy: boolean; onPick: (tx: HistoryTx) => void };
}): ReactNode {
  const uid = useId();
  const shown = filterTxs(items, filter);
  const tables = tablesOf(items);
  const hasActions = !!(restore || forkAt);
  return (
    <div className="tx-table">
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
                {hasActions && <th scope="col">{restore && !forkAt ? t("Restore") : t("Actions")}</th>}
              </tr>
            </thead>
            <tbody>
              {shown.flatMap((x) => [
                <tr key={x.gtid} className={restore?.picked?.gtid === x.gtid ? "chosen" : ""}>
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
                  {hasActions && (
                    <td className="tx-restore">
                      {restore && (
                        <button
                          type="button"
                          className="text-button"
                          disabled={!!restore.why || restore.busy}
                          data-tx-restore={x.gtid}
                          title={restore.why ?? t("Go back to the state around this transaction")}
                          aria-label={t("Restore here, transaction #{tx}", { tx: txNumber(x.gtid) })}
                          aria-expanded={restore.picked?.gtid === x.gtid}
                          aria-controls={restore.picked?.gtid === x.gtid ? `${uid}-restore-${txNumber(x.gtid)}` : undefined}
                          onClick={() => (restore.picked?.gtid === x.gtid ? restore.onClose() : restore.onPick(x, "after"))}
                        >
                          {t("Restore here…")}
                        </button>
                      )}
                      {forkAt && (
                        <button
                          type="button"
                          className="text-button"
                          disabled={!!forkAt.why || forkAt.busy}
                          data-tx-fork={x.gtid}
                          title={forkAt.why ?? t("Open a new branch at the state around this transaction")}
                          aria-label={t("Open as new branch, transaction #{tx}", { tx: txNumber(x.gtid) })}
                          onClick={() => forkAt.onPick(x)}
                        >
                          {t("Open as new branch…")}
                        </button>
                      )}
                    </td>
                  )}
                </tr>,
                ...(restore?.picked?.gtid === x.gtid
                  ? [
                      <tr key={`${x.gtid}-restore`} className="tx-restore-row">
                        <td colSpan={6} id={`${uid}-restore-${txNumber(x.gtid)}`}>
                          <fieldset className="tx-when">
                            <legend className="small">{t("Go back to")}</legend>
                            {(["before", "after"] as const).map((w) => (
                              <label key={w} className="small">
                                <input type="radio" autoFocus={w === restore.picked!.when} name={`${uid}-when-${txNumber(x.gtid)}`} checked={restore.picked!.when === w} disabled={restore.busy || (w === "before" && !previousTx(items, x.gtid))} title={w === "before" && !previousTx(items, x.gtid) ? t("There is no earlier recorded transaction to go back to, or older ones are not loaded yet.") : undefined} onChange={() => restore.onPick(x, w)} />{" "}
                                {w === "before" ? t("just before #{tx}", { tx: txNumber(x.gtid) }) : t("just after #{tx}", { tx: txNumber(x.gtid) })}
                              </label>
                            ))}
                          </fieldset>
                          {restore.panel}
                        </td>
                      </tr>,
                    ]
                  : []),
              ])}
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
