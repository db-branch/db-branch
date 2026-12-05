import { useEffect, useRef, useState } from "react";
import { api, Branch, HistoryRestorePreview, HistoryRestoreTarget, HistoryTx, Line } from "../api";
import { historyRange, previousTx, prepareHistoryRestore, TxFilter, txNumber } from "../lib/history";
import { t } from "../lib/i18n";
import { Confirm, PREVIEW_UNSUPPORTED, previewConfirmText } from "./checkpoints";
import { TimeRestore } from "./timerestore";
import { TxTableView } from "./txtable";
import { ErrorLine } from "./ui";

const REFRESH_MS = 15000;
const PAGE = 100;
// How long an armed Confirm stays before it goes back to the plain button.
const CONFIRM_MS = 8000;

// A restore waiting for the person's confirmation: where it goes, the server's
// dry run of it (when the module has one) and where it was asked from.
type Pending = { origin: "time" | "row"; target: HistoryRestoreTarget & { line: number }; preview: HistoryRestorePreview | null; tx?: string; when?: "before" | "after" };

// BranchHistory is the Transactions panel: the transactions the Branch's
// changes were recorded as (newest first, refreshed now and then, older ones on
// request), and the ways back from them: a time inside the recorded range, or a
// row. Without allow, it only shows them.
export function BranchHistory({ branch, ready = true, allow }: { branch: Branch; ready?: boolean; allow?: (action: string) => boolean }) {
  const name = branch.name;
  const [lines, setLines] = useState<Line[]>([]);
  const [live, setLive] = useState(0);
  const [chosen, setChosen] = useState<number | null>(null);
  const [newest, setNewest] = useState<HistoryTx[]>([]);
  const [older, setOlder] = useState<HistoryTx[]>([]);
  const [cursor, setCursor] = useState<string | null>(null);
  const [loaded, setLoaded] = useState(false);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [filter, setFilter] = useState<TxFilter>({ text: "", table: "" });
  const [timeInput, setTimeInput] = useState("");
  const [pending, setPending] = useState<Pending | null>(null);
  const [previewing, setPreviewing] = useState(false);
  const [working, setWorking] = useState(false);
  const [note, setNote] = useState("");
  const [previewSupported, setPreviewSupported] = useState<boolean>();
  const reqRef = useRef(0);
  const line = lines.some((l) => l.line === chosen) ? chosen! : live;
  const lineRef = useRef(line);
  lineRef.current = line;

  useEffect(() => {
    let alive = true;
    const load = async () => {
      try {
        const g = await api.checkpointGraph(name);
        const want = g.lines.some((l) => l.line === lineRef.current) ? lineRef.current : g.live;
        const r = await api.historyEvents(name, want, PAGE);
        if (!alive) return;
        setError(null);
        setLines(g.lines);
        setLive(g.live);
        setNewest(r.items);
        // Keep the cursor of what was read further back; the first page's own cursor only before any.
        setCursor((c) => (c === null || c === undefined ? r.next_before : c));
        setLoaded(true);
      } catch (e) {
        if (alive) setError(e);
      }
    };
    void load();
    const id = setInterval(load, REFRESH_MS);
    return () => {
      alive = false;
      clearInterval(id);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [name, line]);
  useEffect(() => {
    // Another line has other transactions: start again from its newest page.
    setOlder([]);
    setCursor(null);
    setFilter({ text: "", table: "" });
    setTimeInput("");
    reqRef.current++;
    setPending(null);
    setPreviewing(false);
  }, [name, line]);
  useEffect(() => {
    if (!pending) return;
    const id = setTimeout(() => setPending(null), CONFIRM_MS);
    return () => clearTimeout(id);
  }, [pending]);
  useEffect(() => {
    if (!note) return;
    const id = setTimeout(() => setNote(""), 4000);
    return () => clearTimeout(id);
  }, [note]);

  const more = async () => {
    if (!cursor) return;
    setLoading(true);
    try {
      const r = await api.historyEvents(name, line, PAGE, cursor);
      setOlder((o) => [...o, ...r.items]);
      setCursor(r.next_before);
    } catch (e) {
      setError(e);
    } finally {
      setLoading(false);
    }
  };
  // The first page may have moved on since older ones were read: show each transaction once.
  const seen = new Set(newest.map((x) => x.gtid));
  const items = [...newest, ...older.filter((x) => !seen.has(x.gtid))];
  const range = historyRange(items, !!cursor);

  const why = !allow ? undefined : !allow("ext.history.write") ? t("Your role cannot do this.") : !ready ? t("Available once it is ready.") : undefined;
  const canRestore = !!allow;
  const saveWhy = !allow || !allow("branch.checkpoint") ? t("Your role cannot do this.") : !ready ? t("Available once it is ready.") : undefined;

  const request = (origin: Pending["origin"], target: HistoryRestoreTarget, tx?: string, when?: Pending["when"]) => {
    if (why || previewing || working) return;
    const id = ++reqRef.current;
    setPreviewing(true);
    setError(null);
    const to = { ...target, line };
    void prepareHistoryRestore(branch.node, previewSupported, api.historyStatus, () => api.historyRestorePreview(name, to))
      .then(
        (res) => {
          if (reqRef.current !== id) return;
          if (res.known) setPreviewSupported(res.supported);
          setPending({ origin, target: to, preview: res.preview, tx, when });
        },
        (e: unknown) => {
          if (reqRef.current !== id) return;
          setPending(null);
          setError(e);
        },
      )
      .finally(() => {
        if (reqRef.current === id) setPreviewing(false);
      });
  };
  const previewTime = () => {
    const ms = Date.parse(timeInput);
    if (!timeInput || Number.isNaN(ms)) {
      setError(t("Enter a valid date and time."));
      return;
    }
    request("time", { time: new Date(ms).toISOString() });
  };
  const fromRow = (tx: HistoryTx, when: "before" | "after") => {
    const target = when === "after" ? tx : previousTx(items, tx.gtid);
    if (target) request("row", { gtid: target.gtid }, txNumber(tx.gtid), when);
  };
  const cancel = () => {
    reqRef.current++;
    setPreviewing(false);
    setPending(null);
  };
  const confirm = () => {
    if (!pending) return;
    const { preview, target } = pending;
    const to: HistoryRestoreTarget = preview ? { line: preview.line, gtid: preview.gtid } : target;
    setPending(null);
    setTimeInput("");
    setWorking(true);
    api
      .historyRestore(name, to)
      .then(
        () => (setError(null), setNote(t("Restore started"))),
        (e: unknown) => setError(e),
      )
      .finally(() => setWorking(false));
  };
  const saveFirst = () => {
    setWorking(true);
    api
      .createCheckpoint(name)
      .then(
        () => (setError(null), setNote(t("Saved checkpoint"))),
        (e: unknown) => setError(e),
      )
      .finally(() => setWorking(false));
  };

  if (!loaded) return error ? <ErrorLine error={error} /> : <p className="muted small">{t("Loading...")}</p>;
  const rowConfirm = pending?.origin === "row" ? pending : null;
  return (
    <>
      <ErrorLine error={error} />
      {note && (
        <p className="brow-note" role="status">
          {note}
        </p>
      )}
      {lines.length > 1 && (
        <label className="tx-line small">
          {t("History line")}{" "}
          <select value={line} onChange={(e) => setChosen(Number(e.target.value))} disabled={working}>
            {lines.map((l) => (
              <option key={l.line} value={l.line}>
                {t("line {line}", { line: l.line })}
              </option>
            ))}
          </select>
        </label>
      )}
      {canRestore && range && (
        <TimeRestore
          branch={name}
          range={range}
          value={timeInput}
          why={why}
          working={working}
          previewing={previewing}
          previewSupported={previewSupported}
          preview={pending?.origin === "time" ? pending.preview : null}
          ask={pending?.origin === "time" && !pending.preview && "time" in pending.target && pending.target.time ? { time: pending.target.time } : null}
          onValue={(v) => (setTimeInput(v), pending?.origin === "time" && cancel())}
          onPreview={previewTime}
          onCancel={cancel}
          onConfirm={confirm}
          saveFirst={{ onSave: saveFirst, why: saveWhy }}
        />
      )}
      {rowConfirm && (
        <Confirm
          label={t("Restore to here")}
          text={
            rowConfirm.preview
              ? previewConfirmText(name, rowConfirm.preview)
              : rowConfirm.when === "before"
                ? t("Restore {name} to just before #{tx}? The branch continues on a new line. The current state of {name} is replaced and is not saved: save a checkpoint first if you may need it. Every checkpoint you already have stays.", { name, tx: rowConfirm.tx ?? "" })
                : t("Restore {name} to just after #{tx}? The branch continues on a new line. The current state of {name} is replaced and is not saved: save a checkpoint first if you may need it. Every checkpoint you already have stays.", { name, tx: rowConfirm.tx ?? "" })
          }
          note={!rowConfirm.preview && previewSupported === false ? t(PREVIEW_UNSUPPORTED) : undefined}
          action={t("Confirm restore")}
          working={working}
          onCancel={cancel}
          onConfirm={confirm}
          saveFirst={{ onSave: saveFirst, why: saveWhy }}
        />
      )}
      <TxTableView
        items={items}
        filter={filter}
        onFilter={setFilter}
        more={!!cursor}
        loading={loading}
        onMore={() => void more()}
        line={line}
        restore={canRestore ? { why, busy: previewing || working, onRestore: fromRow } : undefined}
      />
    </>
  );
}
