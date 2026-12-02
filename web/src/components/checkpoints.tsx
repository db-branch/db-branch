import { FormEvent, ReactNode, RefObject, useEffect, useMemo, useRef, useState } from "react";
import { api, Branch, HistoryRestorePreview, HistoryTx } from "../api";
import { engineHasFeature, useCapabilities } from "../lib/caps";
import { checkpointNameProblem, MAX_CHECKPOINT_NAME, newestFirst, notes, spaceWarning } from "../lib/checkpoints";
import { bytes, engineLabel, formatDateTime, formatTime, relative } from "../lib/format";
import { hasHistoryModule, hasRestorePreview, mergeLineEvents, prepareHistoryRestore, rowsLabel, txNumber } from "../lib/history";
import { GNode, mergeLines } from "../lib/historygraph";
import { t } from "../lib/i18n";
import { useLive } from "../lib/live";
import { HistoryGraph } from "./historygraph";
import { Icon } from "./marks";
import { MergeBranchModal } from "./mergebranch";
import { Modal } from "./modal";
import { ErrorLine } from "./ui";

// How long an armed Confirm stays before it goes back to the plain button.
const CONFIRM_MS = 8000;

// How much larger the graph is drawn in the modal.
const MODAL_SCALE = 1.5;

type Asking = { what: "restore" | "delete"; name: string; from: "list" | "graph" } | null;

// How often the transactions on the graph are read again while it is shown.
const EVENTS_MS = 15000;

// usePanel holds everything the Checkpoints panel knows and does: the data, the
// selection, the pending confirmations and the actions. The panel is drawn from
// it twice while it is enlarged (on the page and in the modal), so both always
// show the same thing, and an action in one refreshes the other.
function usePanel({ branch: b, ready, allow, onChange }: { branch: Branch; ready: boolean; allow: (action: string) => boolean; onChange?: () => void }) {
  const { data: graph, error: loadError, reload } = useLive(() => api.checkpointGraph(b.name), ["branch", "operation"]);
  const caps = useCapabilities();
  // The transactions are the history module's, and only the owner and admins may read them.
  const overlay = hasHistoryModule(caps) && allow("ext.history.read");
  const [newest, setNewest] = useState<Record<number, HistoryTx[]>>();
  const [older, setOlder] = useState<Record<number, HistoryTx[]>>({});
  const [cursors, setCursors] = useState<Record<number, string | null>>({});
  const [loadingOlder, setLoadingOlder] = useState(false);
  const [fromTx, setFromTx] = useState<Record<number, string>>();
  const [selected, setSelected] = useState<GNode | null>(null);
  const [askingTx, setAskingTx] = useState(false);
  const [txPreview, setTxPreview] = useState<HistoryRestorePreview | null>(null);
  const [previewingTx, setPreviewingTx] = useState(false);
  const [previewingTime, setPreviewingTime] = useState(false);
  const [previewSupported, setPreviewSupported] = useState<boolean>();
  const [timeInput, setTimeInput] = useState("");
  const [timeLine, setTimeLine] = useState<number | null>(null);
  const [timePreview, setTimePreview] = useState<HistoryRestorePreview | null>(null);
  const [timeAsk, setTimeAsk] = useState<{ line: number; time: string } | null>(null);
  const statusReqRef = useRef(0);
  const txReqRef = useRef(0);
  const timeReqRef = useRef(0);
  const olderReqRef = useRef(0);
  const [name, setName] = useState("");
  const [asking, setAsking] = useState<Asking>(null);
  const [error, setError] = useState<unknown>(null);
  const [note, setNote] = useState("");
  const [warning, setWarning] = useState("");
  const [working, setWorking] = useState(false);
  const problem = checkpointNameProblem(name);
  const noRole = t("Your role cannot do this.");
  const why = (action: string) => (!allow(action) ? noRole : !ready ? t("Available once it is ready.") : undefined);
  const saveWhy = why("branch.checkpoint");
  const restoreWhy = why("branch.restore");
  const deleteWhy = !allow("branch.checkpoint.delete") && !allow("branch.checkpoint_delete") ? noRole : !ready ? t("Available once it is ready.") : undefined;
  const forkWhy = !allow("branch.fork") ? noRole : b.status !== "ready" && b.status !== "paused" ? t("Available once it is ready.") : undefined;
  const bEngine = engineLabel(b.runtime).engine;
  const mergeWhy =
    engineHasFeature(caps, bEngine, "branch_merge") === false
      ? `${t("Not supported for this engine")}: ${t("Branch merging is not supported for this engine.")}`
      : !allow("branch.merge")
        ? noRole
        : b.status !== "ready" && b.status !== "paused"
          ? t("Available once it is ready.")
          : undefined;

  const shape = useMemo(() => JSON.stringify([graph?.lines, graph?.items.map((c) => c.name)]), [graph]);
  useEffect(() => {
    setNewest(undefined);
    setFromTx(undefined);
  }, [b.name]);
  useEffect(() => {
    txReqRef.current++;
    timeReqRef.current++;
    olderReqRef.current++;
    setSelected(null);
    setAskingTx(false);
    setTxPreview(null);
    setPreviewingTx(false);
    setTimeInput("");
    setTimeLine(null);
    setTimePreview(null);
    setTimeAsk(null);
    setPreviewingTime(false);
    setOlder({});
    setCursors({});
    setLoadingOlder(false);
  }, [b.name, shape]);
  useEffect(() => {
    const reqId = ++statusReqRef.current;
    if (!overlay) {
      setPreviewSupported(undefined);
      return;
    }
    setPreviewSupported(undefined);
    let live = true;
    api.historyStatus(b.node).then(
      (st) => {
        if (live && statusReqRef.current === reqId) setPreviewSupported(hasRestorePreview(st));
      },
      () => {
        // Leave previewSupported undefined on transient errors so interactive actions re-probe.
      },
    );
    return () => {
      live = false;
    };
  }, [overlay, b.node]);
  useEffect(() => {
    if (!overlay || !graph) return;
    let live = true;
    const load = () =>
      Promise.all(graph.lines.map((l) => api.historyEvents(b.name, l.line).then((r) => [l.line, r.items, r.next_before, r.from_tx] as const, () => null))).then((rs) => {
        const ok = rs.filter((r) => r !== null);
        if (!live) return;
        setNewest(ok.length > 0 ? Object.fromEntries(ok.map(([n, items]) => [n, items])) : undefined);
        setCursors((prev) => {
          const next: Record<number, string | null> = {};
          for (const [n, , nb] of ok) {
            next[n] = n in prev ? prev[n] : nb;
          }
          return next;
        });
        setFromTx(Object.fromEntries(ok.filter(([, , , f]) => !!f).map(([n, , , f]) => [n, f!])));
      });
    load();
    const id = setInterval(load, EVENTS_MS);
    return () => {
      live = false;
      clearInterval(id);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [overlay, b.name, shape]);
  const events = useMemo(() => {
    if (!newest) return undefined;
    const out: Record<number, HistoryTx[]> = {};
    for (const [k, items] of Object.entries(newest)) {
      const line = Number(k);
      out[line] = mergeLineEvents(items, older[line] ?? []);
    }
    return out;
  }, [newest, older]);
  const hasMore = Object.values(cursors).some((c) => !!c);
  const loadOlder = async () => {
    const due = Object.entries(cursors).filter(([, c]) => !!c) as [string, string][];
    if (due.length === 0) return;
    const reqId = ++olderReqRef.current;
    setLoadingOlder(true);
    try {
      const res = await Promise.all(due.map(([l, cur]) => api.historyEvents(b.name, Number(l), 200, cur).then((r) => [Number(l), r] as const)));
      if (olderReqRef.current !== reqId) return;
      setOlder((prev) => {
        const next = { ...prev };
        for (const [l, r] of res) next[l] = [...(next[l] ?? []), ...r.items];
        return next;
      });
      setCursors((prev) => {
        const next = { ...prev };
        for (const [l, r] of res) next[l] = r.next_before;
        return next;
      });
    } catch (e) {
      if (olderReqRef.current === reqId) setError(e);
    } finally {
      if (olderReqRef.current === reqId) setLoadingOlder(false);
    }
  };
  useEffect(() => {
    if (!asking && !askingTx && !timePreview && !timeAsk) return;
    const id = setTimeout(() => (setAsking(null), setAskingTx(false), setTxPreview(null), setTimePreview(null), setTimeAsk(null)), CONFIRM_MS);
    return () => clearTimeout(id);
  }, [asking, askingTx, timePreview, timeAsk]);
  useEffect(() => {
    if (!note) return;
    const id = setTimeout(() => setNote(""), 4000);
    return () => clearTimeout(id);
  }, [note]);

  const run = (p: Promise<unknown>, done: string) => {
    setWorking(true);
    return p
      .then(
        () => (setError(null), setNote(done), reload(), onChange?.()),
        (e: unknown) => setError(e),
      )
      .finally(() => setWorking(false));
  };

  const saveNow = () => {
    if (problem || saveWhy) return;
    const label = name.trim();
    setWarning("");
    run(
      api.createCheckpoint(b.name, label || undefined).then((cp) => {
        setWarning(spaceWarning(cp));
        if (typeof window !== "undefined") window.dispatchEvent(new CustomEvent("dbb:tour-checkpoint-saved"));
      }),
      label ? t("Saved checkpoint {name}", { name: label }) : t("Saved checkpoint"),
    ).then(() => setName(""));
  };
  const save = (e: FormEvent) => {
    e.preventDefault();
    saveNow();
  };

  const rows = graph ? newestFirst(graph.items) : [];
  // The line a node is drawn on: a line that continued another one's lane is shown as that one.
  const lanes = useMemo(() => (graph ? mergeLines({ lines: graph.lines, checkpoints: graph.items, head: graph.head, events, recorded: b.record, fromTx }) : new Map<number, number>()), [graph, events, fromTx, b.record]);

  const txRestoreWhy = !allow("ext.history.write") ? noRole : !ready ? t("Available once it is ready.") : undefined;
  const effectiveTimeLine = graph?.lines.some((l) => l.line === timeLine) ? timeLine! : graph?.live ?? 0;

  const requestTxRestore = (line: number, gtid: string) => {
    if (txRestoreWhy || previewingTx || working) return;
    const reqId = ++txReqRef.current;
    setPreviewingTx(true);
    setError(null);
    void prepareHistoryRestore(b.node, previewSupported, api.historyStatus, () => api.historyRestorePreview(b.name, { line, gtid }))
      .then(
        (res) => {
          if (txReqRef.current !== reqId) return;
          if (res.known) setPreviewSupported(res.supported);
          setTxPreview(res.preview);
          setAskingTx(true);
        },
        (e: unknown) => {
          if (txReqRef.current !== reqId) return;
          setTxPreview(null);
          setAskingTx(false);
          setError(e);
        },
      )
      .finally(() => {
        if (txReqRef.current === reqId) setPreviewingTx(false);
      });
  };

  const previewTimeRestore = (e: FormEvent) => {
    e.preventDefault();
    if (txRestoreWhy || previewingTime || working) return;
    const ms = Date.parse(timeInput);
    if (!timeInput || Number.isNaN(ms)) {
      setError(t("Enter a valid date and time."));
      return;
    }
    const iso = new Date(ms).toISOString();
    const line = effectiveTimeLine;
    const reqId = ++timeReqRef.current;
    setPreviewingTime(true);
    setError(null);
    void prepareHistoryRestore(b.node, previewSupported, api.historyStatus, () => api.historyRestorePreview(b.name, { line, time: iso }))
      .then(
        (res) => {
          if (timeReqRef.current !== reqId) return;
          if (res.known) setPreviewSupported(res.supported);
          if (res.preview) {
            setTimePreview(res.preview);
            setTimeAsk(null);
          } else {
            setTimePreview(null);
            setTimeAsk({ line, time: iso });
          }
        },
        (err: unknown) => {
          if (timeReqRef.current !== reqId) return;
          setTimePreview(null);
          setTimeAsk(null);
          setError(err);
        },
      )
      .finally(() => {
        if (timeReqRef.current === reqId) setPreviewingTime(false);
      });
  };

  const confirmTimeRestore = () => {
    const target = timePreview ? { line: timePreview.line, gtid: timePreview.gtid } : timeAsk ? { line: timeAsk.line, time: timeAsk.time } : null;
    if (!target) return;
    setTimePreview(null);
    setTimeAsk(null);
    setTimeInput("");
    void run(api.historyRestore(b.name, target), t("Restore started"));
  };

  return {
    branch: b,
    graph,
    rows,
    events,
    fromTx,
    hasMore,
    loadingOlder,
    loadOlder,
    error: error ?? loadError,
    note,
    warning,
    working,
    name,
    setName,
    problem,
    saveWhy,
    restoreWhy,
    deleteWhy,
    forkWhy,
    mergeWhy,
    txRestoreWhy,
    save,
    // saveFirst: the button of a restore confirmation, which saves a checkpoint (named as typed in the form, or by time).
    saveFirst: saveNow,
    selected,
    select: (n: GNode) => {
      txReqRef.current++;
      setPreviewingTx(false);
      setSelected(n);
      setAsking(null);
      setAskingTx(false);
      setTxPreview(null);
    },
    asking,
    setAsking,
    askingTx,
    setAskingTx: (on: boolean) => {
      if (!on) {
        txReqRef.current++;
        setPreviewingTx(false);
        setTxPreview(null);
      }
      setAskingTx(on);
    },
    txPreview,
    previewingTx,
    previewingTime,
    previewSupported,
    requestTxRestore,
    timeRestoreAvailable: !!b.record && overlay,
    timeInput,
    setTimeInput,
    timeLine: effectiveTimeLine,
    setTimeLine,
    timePreview,
    timeAsk,
    previewTimeRestore,
    confirmTimeRestore,
    cancelTimeRestore: () => {
      timeReqRef.current++;
      setPreviewingTime(false);
      setTimePreview(null);
      setTimeAsk(null);
    },
    restoreCheckpoint: (cp: string): void => {
      setAsking(null);
      void run(api.restoreCheckpoint(b.name, cp), t("Restore started"));
    },
    deleteCheckpoint: (cp: string): void => {
      setAsking(null);
      void run(api.deleteCheckpoint(b.name, cp), t("Deleted checkpoint"));
    },
    restoreTx: (line: number, gtid: string): void => {
      setAskingTx(false);
      setTxPreview(null);
      void run(api.historyRestore(b.name, { line, gtid }), t("Restore started"));
    },
    // shown: the line number to tell the person for a line of the server.
    shown: (line: number) => lanes.get(line) ?? line,
    // showLines: the lines are worth naming once there is more than one lane.
    showLines: new Set(lanes.values()).size > 1,
  };
}

export type Panel = ReturnType<typeof usePanel>;

// CheckpointPanel: save the branch's state, see the saved states, go back to
// one or delete it. A restore saves nothing by itself, and the panel says so before it
// asks to confirm. allow tells which actions the signed-in person may do. The
// graph has an Expand button that opens the whole panel in a modal.
export function CheckpointPanel(props: { branch: Branch; ready: boolean; allow: (action: string) => boolean; hideTitle?: boolean; onChange?: () => void; onFork?: (checkpoint: string) => void }) {
  const p = usePanel(props);
  const [open, setOpen] = useState(false);
  const opener = useRef<HTMLButtonElement>(null);
  return <PanelView p={p} open={open} hideTitle={props.hideTitle} onOpen={() => setOpen(true)} onClose={() => setOpen(false)} expandRef={opener} onFork={props.onFork} />;
}

// PanelView draws the panel on the page and, while open, the same panel
// enlarged in a modal. The one on the page is inert meanwhile: out of reach of
// the keyboard and of screen readers, so there is one of each control to find.
export function PanelView({ p, open, hideTitle, onOpen, onClose, expandRef, onFork }: { p: Panel; open: boolean; hideTitle?: boolean; onOpen: () => void; onClose: () => void; expandRef?: RefObject<HTMLButtonElement | null>; onFork?: (checkpoint: string) => void }) {
  const [mergeTarget, setMergeTarget] = useState<{ checkpoint: string; line: number } | null>(null);
  return (
    <>
      <section className="cps" aria-label="Checkpoints" data-tour="checkpoints" inert={open}>
        <PanelBody p={p} hideTitle={hideTitle} onExpand={onOpen} expandRef={expandRef} onFork={onFork} onMerge={(checkpoint, line) => setMergeTarget({ checkpoint, line })} />
      </section>
      {open && (
        <Modal title={t("Checkpoints of {name}", { name: p.branch.name })} onClose={onClose} returnFocus={expandRef}>
          <section className="cps cps-modal" aria-label="Checkpoints">
            <PanelBody p={p} modal onFork={onFork ? (cp) => (onClose(), onFork(cp)) : undefined} onMerge={(checkpoint, line) => (onClose(), setMergeTarget({ checkpoint, line }))} />
          </section>
        </Modal>
      )}
      {mergeTarget && (
        <MergeBranchModal
          branch={p.branch}
          checkpoint={mergeTarget.checkpoint}
          sourceLine={mergeTarget.line}
          onClose={() => setMergeTarget(null)}
        />
      )}
    </>
  );
}

// PanelBody is the panel itself: save, the graph with the selected node and its
// actions, and the list. modal draws it enlarged for the modal.
export function PanelBody({ p, modal, hideTitle, onExpand, expandRef, onFork, onMerge }: { p: Panel; modal?: boolean; hideTitle?: boolean; onExpand?: () => void; expandRef?: RefObject<HTMLButtonElement | null>; onFork?: (checkpoint: string) => void; onMerge?: (checkpoint: string, line: number) => void }): ReactNode {
  const { branch: b, graph, rows, selected, asking, working } = p;
  const [localMerge, setLocalMerge] = useState<{ checkpoint: string; line: number } | null>(null);
  const openMerge = onMerge ?? ((checkpoint: string, line: number) => setLocalMerge({ checkpoint, line }));
  const dots = !!p.events && Object.values(p.events).some((l) => l.length > 0);
  return (
    <>
      {!modal && !hideTitle && <h3 className="cps-title">Checkpoints</h3>}
      <p className="muted small">{t("Save the state of this Branch before risky work. A restore replaces the current state and saves nothing.")}</p>
      <form className="cps-save" onSubmit={p.save}>
        <input
          className="mono"
          value={p.name}
          onChange={(e) => p.setName(e.target.value)}
          placeholder="Name (optional)"
          aria-label="Name (optional)"
          maxLength={MAX_CHECKPOINT_NAME + 10}
          aria-invalid={p.problem ? true : undefined}
          disabled={!!p.saveWhy}
        />
        <button type="submit" disabled={!!p.saveWhy || !!p.problem || working} title={p.saveWhy}>
          Save checkpoint
        </button>
      </form>
      {p.problem && <p className="field-error small">{p.problem === "long" ? t("At most {max} characters.", { max: MAX_CHECKPOINT_NAME }) : t("Use lowercase letters, digits and hyphens, not at the ends.")}</p>}
      {p.note && (
        <p className="brow-note" role="status">
          {p.note}
        </p>
      )}
      {p.warning && (
        <p className="cps-warning small" role="status">
          {p.warning}
        </p>
      )}
      <ErrorLine error={p.error} />
      {graph && (rows.length > 0 || graph.lines.length > 1 || dots) && (
        <>
          {!modal && (
            <div className="hg-bar">
              <button type="button" className="hg-expand" ref={expandRef} aria-haspopup="dialog" title={t("Show the Checkpoints larger")} onClick={onExpand}>
                <Icon name="expand" />
                Expand
              </button>
            </div>
          )}
          <HistoryGraph
            branch={b.name}
            lines={graph.lines}
            checkpoints={graph.items}
            head={graph.head}
            events={p.events}
            fromTx={p.fromTx}
            recorded={b.record}
            scale={modal ? MODAL_SCALE : 1}
            selected={selected?.id ?? null}
            onSelect={p.select}
          />
          <div className="hg-legend-row">
            <p className="muted small hg-legend">{dots ? t("Dots are recorded transactions. Select a checkpoint or a dot.") : t("Select a checkpoint.")}</p>
            {p.hasMore && (
              <button type="button" onClick={() => void p.loadOlder()} disabled={p.loadingOlder || working}>
                {t("Load older")}
              </button>
            )}
          </div>
          {p.timeRestoreAvailable && (
            <div className="cps-time-box">
              <form className="cps-restore-time" onSubmit={p.previewTimeRestore}>
                <input
                  type="datetime-local"
                  step="1"
                  value={p.timeInput}
                  onChange={(e) => {
                    p.setTimeInput(e.target.value);
                    p.cancelTimeRestore();
                  }}
                  aria-label={t("Restore to time")}
                  disabled={!!p.txRestoreWhy || working}
                />
                {graph.lines.length > 1 && (
                  <select
                    value={p.timeLine}
                    aria-label={t("History line")}
                    onChange={(e) => {
                      p.setTimeLine(Number(e.target.value));
                      p.cancelTimeRestore();
                    }}
                    disabled={!!p.txRestoreWhy || working}
                  >
                    {graph.lines.map((l) => (
                      <option key={l.line} value={l.line}>
                        {t("line {line}", { line: p.shown(l.line) })}
                      </option>
                    ))}
                  </select>
                )}
                <button type="submit" disabled={!!p.txRestoreWhy || !p.timeInput || p.previewingTime || working} title={p.txRestoreWhy}>
                  {t("Restore to time")}
                </button>
              </form>
              {p.previewSupported === false && !p.timePreview && !p.timeAsk && <p className="muted small">{t(PREVIEW_UNSUPPORTED)}</p>}
              {(p.timePreview || p.timeAsk) && (
                <Confirm
                  label={t("Restore to time")}
                  text={
                    p.timePreview
                      ? previewConfirmText(b.name, p.timePreview)
                      : t("Restore {name} to {time}? The branch continues on a new line. The current state of {name} is replaced and is not saved: save a checkpoint first if you may need it. Every checkpoint you already have stays.", {
                          name: b.name,
                          time: formatDateTime(p.timeAsk!.time),
                        })
                  }
                  note={!p.timePreview && p.previewSupported === false ? t(PREVIEW_UNSUPPORTED) : undefined}
                  action={t("Confirm restore")}
                  working={working}
                  onCancel={p.cancelTimeRestore}
                  onConfirm={p.confirmTimeRestore}
                  saveFirst={{ onSave: p.saveFirst, why: p.saveWhy }}
                />
              )}
            </div>
          )}
          {selected && (
            <div className="hg-detail" role="region" aria-label="Selected" aria-live="polite">
              {selected.kind === "group" && selected.group ? (
                <GroupDetail
                  key={selected.id}
                  group={selected.group}
                  line={selected.shown}
                  asking={p.askingTx}
                  preview={p.txPreview}
                  previewSupported={p.previewSupported}
                  previewing={p.previewingTx}
                  working={working}
                  why={p.txRestoreWhy}
                  branch={b.name}
                  onAsk={(on, gtid) => (on ? p.requestTxRestore(selected.line, gtid) : p.setAskingTx(false))}
                  onRestore={(gtid) => p.restoreTx(selected.line, gtid)}
                  saveFirst={{ onSave: p.saveFirst, why: p.saveWhy }}
                />
              ) : selected.kind === "tx" && selected.tx ? (
                <TxDetail
                  tx={selected.tx}
                  line={selected.shown}
                  asking={p.askingTx}
                  preview={p.txPreview}
                  previewSupported={p.previewSupported}
                  previewing={p.previewingTx}
                  working={working}
                  why={p.txRestoreWhy}
                  branch={b.name}
                  onAsk={(on) => (on ? p.requestTxRestore(selected.line, selected.tx!.gtid) : p.setAskingTx(false))}
                  onRestore={() => p.restoreTx(selected.line, selected.tx!.gtid)}
                  saveFirst={{ onSave: p.saveFirst, why: p.saveWhy }}
                />
              ) : selected.kind === "checkpoint" && selected.checkpoint ? (
                <CheckpointDetail
                  c={selected.checkpoint}
                  line={selected.shown}
                  branch={b.name}
                  asking={asking?.from === "graph" && asking.name === selected.checkpoint.name}
                  working={working}
                  why={p.restoreWhy}
                  onAsk={(on) => p.setAsking(on ? { what: "restore", name: selected.checkpoint!.name, from: "graph" } : null)}
                  onRestore={() => p.restoreCheckpoint(selected.checkpoint!.name)}
                  onFork={onFork ? () => onFork(selected.checkpoint!.name) : undefined}
                  forkWhy={p.forkWhy}
                  liveLine={graph.live}
                  mergeWhy={p.mergeWhy}
                  onMerge={() => openMerge(selected.checkpoint!.name, selected.checkpoint!.line)}
                  saveFirst={{ onSave: p.saveFirst, why: p.saveWhy }}
                />
              ) : (
                <p className="small">{t("The branch's creation state. Reset returns here.")}</p>
              )}
            </div>
          )}
          {!onMerge && localMerge && (
            <MergeBranchModal
              branch={b}
              checkpoint={localMerge.checkpoint}
              sourceLine={localMerge.line}
              onClose={() => setLocalMerge(null)}
            />
          )}
        </>
      )}
      {graph && rows.length === 0 && <p className="muted small">{t("No checkpoints yet.")}</p>}
      {rows.length > 0 && (
        <ul className="cps-list">
          {rows.map((c) => (
            <li key={c.name} className={`cp ${c.current ? "current" : ""}`}>
              <div className="cp-main">
                <span className="mono strong cp-name">{c.name}</span>
                {notes(c).map((n) => (
                  <span key={n} className={n === "current" ? "badge on" : "badge"} title={n === "current" ? t("The branch's data descends from this checkpoint.") : t("Saved automatically before a restore.")}>
                    {n}
                  </span>
                ))}
                <span className="muted small" title={formatDateTime(c.created_at)}>
                  {relative(c.created_at)}
                </span>
                <span className="muted small" title={t("Space only this checkpoint holds")}>
                  {bytes(c.size)}
                </span>
                {c.runtime && <span className="muted small mono" title={t("The runtime the Branch ran when this Checkpoint was taken")}>{c.runtime}</span>}
                {p.showLines && <span className="muted small">{t("line {line}", { line: p.shown(c.line) })}</span>}
              </div>
              {asking?.name === c.name && asking.from === "list" ? (
                <div className="confirm" role="group" aria-label={asking.what === "restore" ? t("Restore {name}", { name: c.name }) : t("Delete {name}", { name: c.name })} onKeyDown={(e) => e.key === "Escape" && (e.stopPropagation(), p.setAsking(null))}>
                  <span role="alert">
                    {asking.what === "restore"
                      ? t("Restore {name} to {checkpoint}? The current state of {name} is replaced and is not saved; changes after the last checkpoint are lost. Save a checkpoint first if you want to keep them. Every checkpoint you already have stays.", { name: b.name, checkpoint: c.name })
                      : t("Delete checkpoint {checkpoint}? The other checkpoints are not affected.", { checkpoint: c.name })}
                  </span>
                  <span className="confirm-buttons">
                    <button type="button" autoFocus onClick={() => p.setAsking(null)}>
                      {t("Cancel")}
                    </button>
                    {asking.what === "restore" && (
                      <button type="button" disabled={p.working || !!p.saveWhy} title={p.saveWhy} onClick={p.saveFirst}>
                        {t("Save a checkpoint first")}
                      </button>
                    )}
                    <button
                      type="button"
                      className={asking.what === "delete" ? "danger-button" : "primary"}
                      disabled={working}
                      onClick={() => (asking.what === "restore" ? p.restoreCheckpoint(c.name) : p.deleteCheckpoint(c.name))}
                    >
                      {asking.what === "restore" ? t("Confirm restore") : t("Confirm delete")}
                    </button>
                  </span>
                </div>
              ) : (
                <span className="cp-actions">
                  <button type="button" disabled={!!p.restoreWhy || working} title={p.restoreWhy ?? t("Go back to this state")} onClick={() => p.setAsking({ what: "restore", name: c.name, from: "list" })}>
                    Restore
                  </button>
                  <button type="button" className="text-button danger" disabled={!!p.deleteWhy || working} title={p.deleteWhy} onClick={() => p.setAsking({ what: "delete", name: c.name, from: "list" })}>
                    Delete
                  </button>
                </span>
              )}
            </li>
          ))}
        </ul>
      )}
    </>
  );
}

// Message shown when the installed history module predates dry-run restore previews.
const PREVIEW_UNSUPPORTED = "Restore preview is not supported by this history module. Update the history module to enable it.";

// The confirmation of a restore: what it does, in a sentence, before it is done.
function Confirm({ label, text, note, action, danger, working, onCancel, onConfirm, saveFirst }: { label: string; text: string; note?: string; action: string; danger?: boolean; working: boolean; onCancel: () => void; onConfirm: () => void; saveFirst?: { onSave: () => void; why?: string } }) {
  return (
    <div className="confirm" role="group" aria-label={label} onKeyDown={(e) => e.key === "Escape" && (e.stopPropagation(), onCancel())}>
      <span role="alert">{text}</span>
      {note && <span className="muted small">{note}</span>}
      <span className="confirm-buttons">
        <button type="button" autoFocus onClick={onCancel}>
          {t("Cancel")}
        </button>
        {saveFirst && (
          <button type="button" disabled={working || !!saveFirst.why} title={saveFirst.why} onClick={saveFirst.onSave}>
            {t("Save a checkpoint first")}
          </button>
        )}
        <button type="button" className={danger ? "danger-button" : "primary"} disabled={working} onClick={onConfirm}>
          {action}
        </button>
      </span>
    </div>
  );
}

function CheckpointDetail({ c, line, liveLine, branch, asking, working, why, forkWhy, mergeWhy, onAsk, onRestore, onFork, onMerge, saveFirst }: { c: import("../api").Checkpoint; line: number; liveLine: number; branch: string; asking: boolean; working: boolean; why?: string; forkWhy?: string; mergeWhy?: string; onAsk: (on: boolean) => void; onRestore: () => void; onFork?: () => void; onMerge?: () => void; saveFirst: { onSave: () => void; why?: string } }) {
  return (
    <div className="hg-detail-body">
      <div className="cp-main">
        <span className="mono strong">{c.name}</span>
        {notes(c).map((n) => (
          <span key={n} className={n === "current" ? "badge on" : "badge"}>
            {n}
          </span>
        ))}
        <span className="muted small">{t("line {line}", { line })}</span>
        <span className="muted small" title={formatDateTime(c.created_at)}>
          {relative(c.created_at)}
        </span>
        <span className="muted small">{bytes(c.size)}</span>
      </div>
      {asking ? (
        <Confirm
          label={t("Restore {name}", { name: c.name })}
          text={t("Restore {name} to {checkpoint}? The current state of {name} is replaced and is not saved; changes after the last checkpoint are lost. Save a checkpoint first if you want to keep them. Every checkpoint you already have stays.", { name: branch, checkpoint: c.name })}
          action={t("Confirm restore")}
          working={working}
          onCancel={() => onAsk(false)}
          onConfirm={onRestore}
          saveFirst={saveFirst}
        />
      ) : (
        <span className="cp-actions">
          <button type="button" disabled={!!why || working} title={why ?? t("Go back to this state")} onClick={() => onAsk(true)}>
            Restore
          </button>
          {onFork && (
            <button type="button" disabled={!!forkWhy || working} title={forkWhy} onClick={onFork}>
              Fork
            </button>
          )}
          {onMerge && (
            <button type="button" disabled={!!mergeWhy || c.line === liveLine || working} title={mergeWhy ?? (c.line === liveLine ? t("Select a checkpoint on another line to merge.") : t("Merge changes from this checkpoint's line into the live branch."))} onClick={onMerge}>
              Merge into live
            </button>
          )}
        </span>
      )}
    </div>
  );
}

function previewConfirmText(branch: string, pre: HistoryRestorePreview): string {
  const base = pre.base === "@reset" ? t("creation state") : pre.base;
  return t("Restores {base} and replays {count} transaction(s) up to #{tx} ({time}). The current state of {name} is replaced and is not saved: save a checkpoint first if you may need it.", {
    base,
    count: pre.replay,
    tx: txNumber(pre.gtid),
    time: formatDateTime(pre.time),
    name: branch,
  });
}

// GroupDetail lists the transactions of a group in time order as a table; the
// chosen row (the last one at first) is shown below it with its restore.
function GroupDetail({ group, line, branch, asking, preview, previewSupported, previewing, working, why, onAsk, onRestore, saveFirst }: { group: HistoryTx[]; line: number; branch: string; asking: boolean; preview?: HistoryRestorePreview | null; previewSupported?: boolean; previewing?: boolean; working: boolean; why?: string; onAsk: (on: boolean, gtid: string) => void; onRestore: (gtid: string) => void; saveFirst: { onSave: () => void; why?: string } }) {
  const [pick, setPick] = useState(group[group.length - 1].gtid);
  const chosen = group.find((x) => x.gtid === pick) ?? group[group.length - 1];
  return (
    <div className="hg-detail-body">
      <div className="cp-main">
        <span className="strong">{t("{count} transactions", { count: group.length })}</span>
        <span className="muted small">{t("line {line}", { line })}</span>
        <span className="muted small" title={formatDateTime(group[0].time)}>
          {relative(group[group.length - 1].time)}
        </span>
      </div>
      <div className="hg-table-wrap">
        <table className="hg-table small">
          <thead>
            <tr>
              <th scope="col">#</th>
              <th scope="col">Time</th>
              <th scope="col">Rows</th>
              <th scope="col">Statement</th>
            </tr>
          </thead>
          <tbody>
            {group.map((x) => (
              <tr key={x.gtid} className={x.gtid === chosen.gtid ? "chosen" : ""}>
                <td>
                  <button
                    type="button"
                    className="link-button mono"
                    aria-pressed={x.gtid === chosen.gtid}
                    onClick={() => {
                      setPick(x.gtid);
                      onAsk(false, x.gtid);
                    }}
                  >
                    #{txNumber(x.gtid)}
                  </button>
                </td>
                <td className="mono muted" title={formatDateTime(x.time)}>
                  {formatTime(x.time)}
                </td>
                <td className="mono">{rowsLabel(x)}</td>
                <td className="mono hg-stmt">{x.sql ? x.sql.replace(/\s+/g, " ").slice(0, 120) : ""}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <TxDetail brief tx={chosen} line={line} asking={asking} preview={preview} previewSupported={previewSupported} previewing={previewing} working={working} why={why} branch={branch} onAsk={(on) => onAsk(on, chosen.gtid)} onRestore={() => onRestore(chosen.gtid)} saveFirst={saveFirst} />
    </div>
  );
}

function TxDetail({ tx, line, branch, asking, preview, previewSupported, previewing, working, why, onAsk, onRestore, saveFirst, brief }: { brief?: boolean; tx: HistoryTx; line: number; branch: string; asking: boolean; preview?: HistoryRestorePreview | null; previewSupported?: boolean; previewing?: boolean; working: boolean; why?: string; onAsk: (on: boolean) => void; onRestore: () => void; saveFirst: { onSave: () => void; why?: string } }) {
  const confirmText = preview
    ? previewConfirmText(branch, preview)
    : t("Restore {name} to just after this transaction? The branch continues on a new line. The current state of {name} is replaced and is not saved: save a checkpoint first if you may need it. Every checkpoint you already have stays.", { name: branch });
  return (
    <div className="hg-detail-body">
      {!brief && (
        <>
      <div className="cp-main">
        <span className="mono strong">#{txNumber(tx.gtid)}</span>
        <span className="muted small">{t("line {line}", { line })}</span>
        <span className="muted small" title={formatDateTime(tx.time)}>
          {relative(tx.time)}
        </span>
        <span className="small mono">{rowsLabel(tx)}</span>
      </div>
      {tx.sql && (
        <pre className="hg-sql mono small" aria-label="Statements">
          {tx.sql}
        </pre>
      )}
      {tx.tables.length > 0 && (
        <p className="muted small mono">
          {tx.tables.map((x) => `${x.name} ${rowsLabel({ ...x, ddl: false })}`).join(" · ")}
        </p>
      )}
        </>
      )}
      {asking ? (
        <Confirm
          label={t("Restore to here")}
          text={confirmText}
          note={!preview && previewSupported === false ? t(PREVIEW_UNSUPPORTED) : undefined}
          action={t("Confirm restore")}
          working={working}
          onCancel={() => onAsk(false)}
          onConfirm={onRestore}
          saveFirst={saveFirst}
        />
      ) : (
        <button type="button" disabled={!!why || previewing || working} title={why ?? t("Go back to just after this transaction")} onClick={() => onAsk(true)}>
          {brief ? t("Restore to #{tx}", { tx: txNumber(tx.gtid) }) : t("Restore to here")}
        </button>
      )}
    </div>
  );
}
