import { useEffect, useMemo, useRef, useState } from "react";
import { api, Branch, CheckpointList, HistoryRestorePreview, HistoryRestoreTarget, HistoryTx } from "../api";
import { hasForkAt, hasRestorePreview, historyRange, lineChoices, previousTx, prepareHistoryRestore, TxFilter, txNumber } from "../lib/history";
import { announceHistoryChange, useHistoryChanged } from "../lib/historysync";
import { mergeLines } from "../lib/historygraph";
import { t } from "../lib/i18n";
import { Confirm, PREVIEW_UNSUPPORTED, previewConfirmText } from "./checkpoints";
import { useTabActive } from "./branchtabs";
import { TimeRestore } from "./timerestore";
import { TxTableView } from "./txtable";
import { ErrorLine } from "./ui";
import { ForkBranch, type ForkPoint } from "./forkbranch";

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
export function BranchHistory({
  branch,
  ready = true,
  prefix,
  allow,
  onForked,
}: {
  branch: Branch;
  ready?: boolean;
  prefix?: string;
  allow?: (action: string) => boolean;
  onForked?: (name: string, operationId: string) => void;
}) {
  const name = branch.name;
  const [graph, setGraph] = useState<CheckpointList>();
  const [heads, setHeads] = useState<Record<number, HistoryTx[]>>({});
  const [fromTx, setFromTx] = useState<Record<number, string>>({});
  const [tick, setTick] = useState(0);
  const [picked, setPicked] = useState<{ gtid: string; when: "before" | "after" } | null>(null);
  const [chosen, setChosen] = useState<number | null>(null);
  const [newest, setNewest] = useState<HistoryTx[]>([]);
  const [older, setOlder] = useState<HistoryTx[]>([]);
  const [cursor, setCursor] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [filter, setFilter] = useState<TxFilter>({ text: "", table: "" });
  const [timeInput, setTimeInput] = useState("");
  const [pending, setPending] = useState<Pending | null>(null);
  const [previewing, setPreviewing] = useState(false);
  const [working, setWorking] = useState(false);
  const [note, setNote] = useState("");
  const [previewSupported, setPreviewSupported] = useState<boolean>();
  const [forkSupported, setForkSupported] = useState<boolean>();
  const [forkPoint, setForkPoint] = useState<ForkPoint | null>(null);
  const reqRef = useRef(0);
  const lanes = useMemo(() => (graph ? mergeLines({ lines: graph.lines, checkpoints: graph.items, head: graph.head, events: heads, recorded: branch.record, fromTx }) : new Map<number, number>()), [graph, heads, fromTx, branch.record]);
  const { choices, line } = lineChoices(graph?.lines ?? [], lanes, chosen);
  const lineRef = useRef(line);
  lineRef.current = line;
  const headsRef = useRef(heads);
  headsRef.current = heads;
  const graphRef = useRef(graph);
  graphRef.current = graph;
  const noteRef = useRef<HTMLParagraphElement>(null);
  const [focusNote, setFocusNote] = useState(false);
  const active = useTabActive();
  const activeRef = useRef(active);
  activeRef.current = active;
  const readBackRef = useRef(false);
  const olderRef = useRef(0);

  const nextsRef = useRef<Record<number, string | null>>({});

  useEffect(() => {
    let alive = true;
    const load = async () => {
      try {
        const g = await api.checkpointGraph(name);
        // The first page of every line: the graph's lane numbers depend on them.
        // A line other than the one shown that cannot be read only costs the graph's lane hint, not the panel.
        // Before the first read the line shown is a guess: start on the live one.
        const target = graphRef.current ? lineRef.current : g.live;
        const rs = (await Promise.all(g.lines.map((l) => api.historyEvents(name, l.line, PAGE).then((r) => [l.line, r] as const, (e: unknown) => (l.line === target || (l.live && !g.lines.some((x) => x.line === target)) ? Promise.reject(e) : null))))).filter((r) => r !== null);
        if (!alive) return;
        const mine = rs.find(([n]) => n === target)?.[1] ?? rs.find(([n]) => n === g.live)?.[1];
        setError(null);
        setGraph(g);
        nextsRef.current = Object.fromEntries(rs.map(([n, r]) => [n, r.next_before]));
        setHeads(Object.fromEntries(rs.map(([n, r]) => [n, r.items])));
        setFromTx(Object.fromEntries(rs.filter(([, r]) => !!r.from_tx).map(([n, r]) => [n, r.from_tx!])));
        // Once older pages were read, keep the first page that older pages continue from: new transactions go on top of it.
        const fresh = mine?.items ?? [];
        setNewest((prev) => (readBackRef.current ? [...fresh, ...prev.filter((x) => !fresh.some((y) => y.gtid === x.gtid))] : fresh));
        // Keep the cursor of what was read further back; the first page's own cursor only before any.
        if (!readBackRef.current) setCursor(mine?.next_before ?? null);
      } catch (e) {
        if (alive) setError(e);
      }
    };
    void load();
    const id = setInterval(() => activeRef.current && void load(), REFRESH_MS);
    return () => {
      alive = false;
      clearInterval(id);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [name, line, tick]);
  useEffect(() => {
    // Another line has other transactions: start again from its newest page.
    readBackRef.current = false;
    setOlder([]);
    setNewest(headsRef.current[line] ?? []);
    setCursor(nextsRef.current[line] ?? null);
    setFilter({ text: "", table: "" });
    setTimeInput("");
    reqRef.current++;
    setPending(null);
    setPicked(null);
    setPreviewing(false);
    setForkPoint(null);
  }, [name, line]);
  useHistoryChanged(name, () => setTick((n) => n + 1));
  useEffect(() => {
    let alive = true;
    void api.historyStatus(branch.node).then(
      (st) => {
        if (!alive) return;
        setForkSupported(hasForkAt(st));
        setPreviewSupported((p) => (p === undefined ? hasRestorePreview(st) : p));
      },
      () => undefined,
    );
    return () => {
      alive = false;
    };
  }, [branch.node]);
  // Back on this tab: read what changed meanwhile.
  useEffect(() => {
    if (active) setTick((n) => n + 1);
  }, [active]);
  useEffect(() => {
    if (!pending) return;
    const id = setTimeout(() => (setPending(null), setPicked(null)), CONFIRM_MS);
    return () => clearTimeout(id);
  }, [pending]);
  // After a restore starts, put keyboard focus on the note (the row that held it is gone), unless it went elsewhere on purpose.
  useEffect(() => {
    if (!focusNote) return;
    setFocusNote(false);
    const a = document.activeElement;
    if (!a || a === document.body || a.hasAttribute("data-tx-restore") || a.closest("fieldset.tx-when")) noteRef.current?.focus();
  }, [focusNote, note]);
  useEffect(() => {
    if (!note) return;
    const id = setTimeout(() => setNote(""), 4000);
    return () => clearTimeout(id);
  }, [note]);

  const more = async () => {
    if (!cursor) return;
    const at = line;
    // From now on a refresh must keep the first page these older ones continue from.
    readBackRef.current = true;
    setLoading(true);
    try {
      const r = await api.historyEvents(name, at, PAGE, cursor);
      // The line was switched meanwhile: these belong to the other one.
      if (lineRef.current !== at) return;
      setOlder((o) => [...o, ...r.items.filter((x) => !o.some((y) => y.gtid === x.gtid))]);
      setCursor(r.next_before);
    } catch (e) {
      if (lineRef.current === at) readBackRef.current = olderRef.current > 0;
      setError(e);
    } finally {
      setLoading(false);
    }
  };
  // The first page may have moved on since older ones were read: show each transaction once.
  const seen = new Set(newest.map((x) => x.gtid));
  const items = [...newest, ...older.filter((x) => !seen.has(x.gtid))];
  olderRef.current = older.length;
  const range = historyRange(items, !!cursor);

  const why = !allow ? undefined : !allow("ext.history.write") ? t("Your role cannot do this.") : !ready ? t("Available once it is ready.") : undefined;
  const canRestore = !!allow;
  const canForkAt = canRestore && forkSupported !== false;
  const forkWhy = !allow ? undefined : !allow("branch.fork") ? t("Your role cannot do this.") : !ready && branch.status !== "paused" ? t("Available once it is ready.") : undefined;
  const saveWhy = !allow || !allow("branch.checkpoint") ? t("Your role cannot do this.") : !ready ? t("Available once it is ready.") : undefined;

  const request = (origin: Pending["origin"], target: HistoryRestoreTarget, tx?: string, when?: Pending["when"]) => {
    if (why || working) return;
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
          setPicked(null);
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
    setPicked(null);
    request("time", { time: new Date(ms).toISOString() });
  };
  const fromRow = (tx: HistoryTx, when: "before" | "after") => {
    const target = when === "after" ? tx : previousTx(items, tx.gtid);
    if (!target || why || working) return;
    setPending(null);
    setPicked({ gtid: tx.gtid, when });
    request("row", { gtid: target.gtid }, txNumber(tx.gtid), when);
  };
  const cancel = () => {
    const was = picked?.gtid;
    if (was) setTimeout(() => document.querySelector<HTMLElement>(`[data-tx-restore="${CSS.escape(was)}"]`)?.focus(), 0);
    reqRef.current++;
    setPreviewing(false);
    setPending(null);
    setPicked(null);
  };
  const confirm = () => {
    if (!pending) return;
    const { preview, target } = pending;
    const to: HistoryRestoreTarget = preview ? { line: preview.line, gtid: preview.gtid } : target;
    setPending(null);
    setPicked(null);
    setTimeInput("");
    setWorking(true);
    api
      .historyRestore(name, to)
      .then(
        () => (setError(null), setNote(t("Restore started")), announceHistoryChange(name), setFocusNote(true)),
        (e: unknown) => setError(e),
      )
      .finally(() => setWorking(false));
  };
  const forkTime = () => {
    const ms = Date.parse(timeInput);
    if (!timeInput || Number.isNaN(ms)) {
      setError(t("Enter a valid date and time."));
      return;
    }
    if (forkWhy) return;
    setForkPoint({ at: new Date(ms).toISOString(), line });
  };
  const forkRow = (tx: HistoryTx) => {
    if (forkWhy) return;
    setForkPoint({ gtid: tx.gtid, tx: txNumber(tx.gtid), canBefore: !!previousTx(items, tx.gtid), when: "after", line });
  };
  const saveFirst = () => {
    setWorking(true);
    api
      .createCheckpoint(name)
      .then(
        () => (setError(null), setNote(t("Saved checkpoint")), announceHistoryChange(name)),
        (e: unknown) => setError(e),
      )
      .finally(() => setWorking(false));
  };

  if (!graph) return error ? <ErrorLine error={error} /> : <p className="muted small">{t("Loading...")}</p>;
  const rowConfirm = pending?.origin === "row" && picked && pending.when === picked.when && pending.tx === txNumber(picked.gtid) ? pending : null;
  const rowPanel = rowConfirm ? (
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
        /> ) : previewing ? <p className="muted small">{t("Loading...")}</p> : null;
  return (
    <>
      <ErrorLine error={error} />
      {note && (
        <p className="brow-note" role="status" tabIndex={-1} ref={noteRef}>
          {note}
        </p>
      )}
      {choices.length > 1 && (
        <label className="tx-line small">
          {t("Line to show (a restore starts a new line; earlier lines are kept)")}{" "}
          <select value={line} onChange={(e) => setChosen(Number(e.target.value))} disabled={working}>
            {choices.map((c) => (
              <option key={c.line} value={c.line}>
                {t("line {line}", { line: c.lane })}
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
          forkAt={canForkAt ? { why: forkWhy, onPick: forkTime } : undefined}
        />
      )}
      <TxTableView
        items={items}
        filter={filter}
        onFilter={setFilter}
        more={!!cursor}
        loading={loading}
        onMore={() => void more()}
        restore={canRestore ? { why, busy: working, picked, onPick: fromRow, onClose: cancel, panel: rowPanel } : undefined}
        forkAt={canForkAt ? { why: forkWhy, busy: working, onPick: forkRow } : undefined}
      />
      {forkPoint && (
        <ForkBranch
          branch={branch}
          point={forkPoint}
          prefix={prefix}
          onClose={() => setForkPoint(null)}
          onForked={(made, opId) => {
            setForkPoint(null);
            setNote(t("Forked from {name}", { name }));
            onForked?.(made, opId);
          }}
        />
      )}
    </>
  );
}
