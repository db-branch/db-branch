import { ReactNode, useEffect, useId, useReducer, useRef, useState } from "react";
import { api, Branch, ownerLabel } from "../api";
import { confirmReducer, countdown, elapsed, expiryState, extendTtl, isBusy, longerChoices, ttlChoices } from "../lib/branches";
import { bytes, formatDateTime, relative } from "../lib/format";
import { t } from "../lib/i18n";
import { splitOwned } from "../lib/branchname";
import { showCheckpoints } from "../lib/checkpoints";
import { BranchTabs } from "./branchtabs";
import { CheckpointPanel } from "./checkpoints";
import { ForkBranch } from "./forkbranch";
import { UpgradePanel } from "./upgrade";
import { isUpgraded } from "../lib/upgrade";
import { ConnectPanel } from "./connect";
import { CopyButton, Engine, Status, StorageBar, TtlBar } from "./marks";
import { RecordingBadge, RecordingValue } from "./recording";
import { ErrorLine, ErrorText, IdlePauseEditor } from "./ui";
import { serverError } from "../lib/errors";

export type SnapInfo = { created_at: string; masked: boolean };

// Job: a branch this page is making right now (or failed to make).
export type Job = { name: string; base: string; runtime: string; startedAt: number; state: "running" | "failed"; error?: unknown };

// allowed: the session lists the actions it knows; one it does not list is
// left to the server, which decides for the branch's owner.
export const allowed = (can: Record<string, boolean> | undefined, action: string) => !can || !(action in can) || can[action];

export const allowedAction = (can: Record<string, boolean> | undefined, action: string, legacy?: string) =>
  !can ? true : action in can ? can[action] : legacy && legacy in can ? can[legacy] : true;

// How long a "Confirm" stays armed before it goes back to the plain button.
const CONFIRM_MS = 8000;

function Elapsed({ since }: { since: number }) {
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(id);
  }, []);
  return <span className="mono">{elapsed(since, now)}</span>;
}

// BranchRow: one branch as a compact row (state, expiry, the two actions people
// use most) that opens to the connection, the facts and the rest of the actions.
export function BranchRow({
  branch: b,
  job,
  now,
  manage,
  can,
  snapshot,
  fresh,
  mode,
  href,
  onOpen,
  sql,
  tunnel,
  extra,
  onChange,
  onDismiss,
  tourAnchor,
  prefix: ownerPrefix,
  onOpenParent,
  onForked,
}: {
  branch: Branch;
  job?: Job;
  now: number;
  manage: boolean;
  can?: Record<string, boolean>;
  snapshot?: SnapInfo;
  fresh?: boolean;
  // mode "list" is the summary in the list (a link to the branch's page); "page" is the branch's own page with its details.
  mode: "list" | "page";
  href?: string;
  onOpen?: () => void;
  // sql is the SQL runner section of the page.
  sql?: ReactNode;
  // tunnel is the HTTPS tunnel quickstart and active session section.
  tunnel?: ReactNode;
  // extra is a section of the page under its details (the transactions).
  extra?: ReactNode;
  onChange: () => void;
  onDismiss?: () => void;
  tourAnchor?: boolean;
  prefix?: string;
  onOpenParent?: (name: string) => void;
  onForked?: (job: Job, operationId: string) => void;
}) {
  const [confirm, ask] = useReducer(confirmReducer, null);
  const [forking, setForking] = useState<{ checkpoint?: string } | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [note, setNote] = useState("");
  const [working, setWorking] = useState(false);
  const detailsId = useId();
  const cancelButton = useRef<HTMLButtonElement>(null);
  const triggers = useRef<Record<string, HTMLButtonElement | null>>({});
  const open = mode === "page";

  // An armed Confirm goes back by itself; focus moves to Cancel, the safe choice.
  useEffect(() => {
    if (!confirm) return;
    cancelButton.current?.focus();
    const id = setTimeout(() => ask({ type: "timeout" }), CONFIRM_MS);
    return () => clearTimeout(id);
  }, [confirm]);
  useEffect(() => {
    if (!note) return;
    const id = setTimeout(() => setNote(""), 4000);
    return () => clearTimeout(id);
  }, [note]);

  const run = (p: Promise<unknown>, done?: string) => {
    setWorking(true);
    return p
      .then(
        () => (setError(null), done && setNote(done), onChange()),
        (e: unknown) => setError(e),
      )
      .finally(() => setWorking(false));
  };
  const extend = (ttl: string, done: string) =>
    run(
      api.extendBranch(b.name, ttl).then(() => {
        if (typeof window !== "undefined") window.dispatchEvent(new CustomEvent("dbb:tour-branch-extended"));
      }),
      done,
    );
  const cancel = () => {
    const was = confirm;
    ask({ type: "cancel" });
    if (was) requestAnimationFrame(() => triggers.current[was]?.focus());
  };

  const failedJob = job?.state === "failed";
  const failed = failedJob || b.status === "failed";
  const busy = !failed && (job?.state === "running" || isBusy(b.status));
  const ready = b.status === "ready" && !job;
  const ex = expiryState(b.expires_at, now);
  const soon = ready && ex === "soon";
  const expired = ready && ex === "expired";
  const noRole = t("Your role cannot do this.");
  const connectAllowed = allowed(can, "branch.connect");
  const pauseAllowed = allowedAction(can, "branch.pause", "branch.update");
  const resumeAllowed = allowedAction(can, "branch.resume", "branch.update");
  const extendAllowed = allowedAction(can, "branch.extend", "branch.update");
  const resetAllowed = allowed(can, "branch.reset");
  const deleteAllowed = allowed(can, "branch.delete");
  const resetWhy = !resetAllowed ? noRole : !ready ? t("Available once it is ready.") : undefined;
  const extendWhy = !extendAllowed ? noRole : undefined;
  const deleteWhy = !deleteAllowed ? noRole : undefined;
  const [prefix, rest] = splitOwned(b.name, ownerLabel(b) ?? undefined);
  const more = longerChoices(ttlChoices, b.expires_at, now);

  const paused = b.status === "paused" && !job;
  const chip = paused ? (
    <span className="chip chip-paused" title={b.paused_reason === "idle" ? t("Automatically paused due to inactivity.") : b.expires_at ? formatDateTime(b.expires_at) : undefined}>
      {b.paused_reason === "idle" ? t("Auto-paused") : t("Paused")}
    </span>
  ) : failed ? (
    <span className="chip chip-failed">{t("Failed")}</span>
  ) : busy ? (
    <span className="chip chip-busy">
      <span className="cap">{job || b.status === "provisioning" ? t("Provisioning") : b.status}</span>…
      {(job || b.status === "provisioning") && (
        <>
          {" "}
          <Elapsed since={job?.startedAt ?? Date.parse(b.created_at)} />
        </>
      )}
    </span>
  ) : (
    <span className={`chip chip-${ex}`} title={b.expires_at ? formatDateTime(b.expires_at) : undefined}>
      {ex === "soon" && <strong>{t("Expires soon")} · </strong>}
      {ex === "expired" ? t("Expired") : ex === "none" ? t("No expiry") : countdown(b.expires_at, now)}
    </span>
  );

  return (
    <li className={`brow ${soon ? "soon" : ""} ${expired ? "expired" : ""} ${failed ? "failed" : ""} ${fresh ? "fresh" : ""} ${open ? "open" : ""}`} data-tour={tourAnchor ? "branch" : undefined}>
      <div className="brow-main">
        {mode === "list" ? (
          <a
            className="brow-id"
            href={href}
            onClick={(e) => {
              if (e.metaKey || e.ctrlKey || e.shiftKey || e.button !== 0) return;
              e.preventDefault();
              onOpen?.();
            }}
          >
          <span className="brow-line">
            <Status status={failed ? "failed" : b.status} reason={b.status_reason} tone={soon ? "soon" : expired ? "expired" : undefined} />
            <span className="mono strong brow-name">
              {prefix && <span className="muted">{prefix}</span>}
              {rest}
            </span>
            {b.access === "open" && <span className="badge">{t("open")}</span>}
            <RecordingBadge record={b.record} />
            {b.stats_updating && (
              <span className="badge" title={t("Optimizer statistics are updating in the background; this Branch is ready to use.")}>
                {t("Updating stats")}
              </span>
            )}
            {chip}
          </span>
          <span className="brow-meta">
            <Engine runtime={b.runtime} />
            {isUpgraded(b.runtime, b.base_runtime) && <span className="badge" title={t("Upgraded: the Base runs {runtime}", { runtime: b.base_runtime ?? "" })}>{t("upgraded")}</span>}
            <span className="mono muted" title={t("Base")}>{b.base}</span>
            {b.storage && <span className="muted small" title={t("{own} own writes of {total} referenced", { own: bytes(b.storage.used), total: bytes(b.storage.referenced) })}>{bytes(b.storage.used)}</span>}
          </span>
          </a>
        ) : (
          <div className="brow-id">
          <span className="brow-line">
            <Status status={failed ? "failed" : b.status} reason={b.status_reason} tone={soon ? "soon" : expired ? "expired" : undefined} />
            <span className="mono strong brow-name">
              {prefix && <span className="muted">{prefix}</span>}
              {rest}
            </span>
            {b.access === "open" && <span className="badge">{t("open")}</span>}
            <RecordingBadge record={b.record} />
            {b.stats_updating && (
              <span className="badge" title={t("Optimizer statistics are updating in the background; this Branch is ready to use.")}>
                {t("Updating stats")}
              </span>
            )}
            {chip}
          </span>
          <span className="brow-meta">
            <Engine runtime={b.runtime} />
            {isUpgraded(b.runtime, b.base_runtime) && <span className="badge" title={t("Upgraded: the Base runs {runtime}", { runtime: b.base_runtime ?? "" })}>{t("upgraded")}</span>}
            <span className="mono muted" title={t("Base")}>{b.base}</span>
            {b.storage && <span className="muted small" title={t("{own} own writes of {total} referenced", { own: bytes(b.storage.used), total: bytes(b.storage.referenced) })}>{bytes(b.storage.used)}</span>}
          </span>
          </div>
        )}
        <div className="brow-side">
          <span className="brow-actions">
            {connectAllowed && <CopyButton text={t("Copy URL")} label={t("Copy connection URL")} load={() => api.dsn(b.name)} disabled={!ready} />}
            {open && manage && (ready || paused) && b.checkpoints && allowed(can, "branch.fork") && (
              <button type="button" disabled={working} onClick={() => setForking({})}>
                Fork
              </button>
            )}
            {manage && ready && pauseAllowed && (
              <button type="button" disabled={working} onClick={() => run(api.pauseBranch(b.name))}>
                Pause
              </button>
            )}
            {manage && paused && resumeAllowed && (
              <button type="button" disabled={working} onClick={() => run(api.resumeBranch(b.name))}>
                Resume
              </button>
            )}
            {manage && extendAllowed && (
              <button
                type="button"
                data-tour={open ? "extend-4h" : undefined}
                className={soon || expired ? "primary" : ""}
                disabled={!(ready || paused) || !!extendWhy || working}
                title={extendWhy ?? t("Adds 4 hours to the time left")}
                onClick={() => extend(extendTtl(b.expires_at, now), t("Extended by 4 hours"))}
              >
                {t("Extend +4h")}
              </button>
            )}
            {open && manage && !confirm && (resetAllowed || deleteAllowed) && (
              <span className="brow-danger" data-tour="branch-danger">
              {resetAllowed && (
                <button type="button" data-tour="branch-reset" ref={(el) => void (triggers.current.reset = el)} disabled={!!resetWhy || working} title={resetWhy ?? t("Back to the data it started with")} aria-label={t("Reset branch {name}", { name: b.name })} onClick={() => ask({ type: "ask", what: "reset" })}>
                  {t("Reset")}
                </button>
              )}
              {deleteAllowed && (
                <button type="button" ref={(el) => void (triggers.current.delete = el)} className="danger-button" disabled={!!deleteWhy || working} title={deleteWhy} aria-label={t("Delete branch {name}", { name: b.name })} onClick={() => ask({ type: "ask", what: "delete" })}>
                  {t("Delete")}
                </button>
              )}
              </span>
            )}
          </span>
        </div>
      </div>
      {(b.status_reason || b.stats_warning || failedJob) && (
        <p className="brow-reason" role={failedJob ? "alert" : undefined}>
          {failedJob ? (job?.error ? <ErrorText error={job.error} /> : null) : b.status_reason ? <>{b.status}: <ErrorText error={serverError(b.status_reason)} /></> : b.stats_warning ?? null}
          {failedJob && onDismiss && (
            <>
              {" "}
              <button type="button" className="text-button" onClick={onDismiss}>
                {t("Dismiss")}
              </button>
            </>
          )}
        </p>
      )}
      {note && (
        <p className="brow-note" role="status">
          {note}
        </p>
      )}
      {open && manage && confirm && (
      <div
        className="confirm"
        role="group"
        aria-label={confirm === "delete" ? t("Delete {name}?", { name: b.name }) : t("Reset {name}?", { name: b.name })}
        onKeyDown={(e) => e.key === "Escape" && (e.stopPropagation(), cancel())}
      >
        <span role="alert">
          {confirm === "delete"
            ? t("Delete {name}? Its data is lost. This cannot be undone.", { name: b.name })
            : t("Reset {name} to the data of its Snapshot? Changes you made are lost. Checkpoints are kept.", { name: b.name })}
        </span>
        <span className="confirm-buttons">
          <button type="button" ref={cancelButton} onClick={cancel}>
            {t("Cancel")}
          </button>
          <button
            type="button"
            className="danger-button"
            disabled={working}
            onClick={() => {
              const what = confirm;
              ask({ type: "done" });
              run(what === "delete" ? api.deleteBranch(b.name) : api.resetBranch(b.name), what === "reset" ? t("Reset started") : undefined);
            }}
          >
            {confirm === "delete" ? t("Confirm delete") : t("Confirm reset")}
          </button>
        </span>
      </div>
      )}
      <ErrorLine error={error} />
      {open && (
        <div className="brow-details" id={detailsId}>
          {fresh && ready && <p className="fresh-note">{t("Your Branch is ready. Connect with the details below.")}</p>}
          {ready && connectAllowed ? <ConnectPanel branch={b.name} proxy={b.proxy} /> : connectAllowed ? <p className="muted small">{failed || paused ? "" : t("Connection details appear once it is ready.")}</p> : null}
          <dl className="facts two">
            <dt>Snapshot</dt>
            <dd className="wide">
              <span className="mono">{b.snapshot}</span>
              {snapshot && <span className="muted"> · {relative(snapshot.created_at)}</span>}
              {snapshot?.masked && <span className="badge on">masked</span>}
            </dd>
            {b.parent_branch && (
              <>
                <dt>{t("Forked from")}</dt>
                <dd className="mono wide">
                  {onOpenParent ? (
                    <button type="button" className="link-button mono" onClick={() => onOpenParent(b.parent_branch!)}>
                      {b.parent_branch}
                    </button>
                  ) : (
                    b.parent_branch
                  )}
                  {b.parent_snapshot && <span className="muted"> @ {b.parent_snapshot}</span>}
                </dd>
              </>
            )}
            <dt>Runtime</dt>
            <dd className="wide">
              <span className="runtime-line">
                <Engine runtime={b.runtime} />
                <span className="mono">{b.runtime}</span>
                {isUpgraded(b.runtime, b.base_runtime) && <span className="muted small">{t("The Base runs {runtime}", { runtime: b.base_runtime ?? "" })}</span>}
                {manage && !failed && <UpgradePanel branch={b} ready={ready} allow={(a) => allowed(can, a)} onChange={onChange} />}
              </span>
            </dd>
            <dt>Node</dt>
            <dd className="mono">{b.node}</dd>
            <dt>Recording</dt>
            <dd>
              <RecordingValue record={b.record} />
            </dd>
            <dt>Owner</dt>
            <dd title={b.owner ?? undefined}>{ownerLabel(b) ?? <span className="muted">—</span>}</dd>
            <dt>Created</dt>
            <dd title={formatDateTime(b.created_at)}>{relative(b.created_at)}</dd>
            <dt>Expires</dt>
            <dd className="wide">
              <span className="ttl-line" data-tour="ttl-line">
                <TtlBar created={b.created_at} expires={b.expires_at} />
                {b.expires_at && <span className="muted small">{formatDateTime(b.expires_at)}</span>}
              </span>
            </dd>
            <dt>Storage</dt>
            <dd className="wide">
              {b.storage ? (
                <span className="storage-line">
                  <StorageBar storage={b.storage} max={b.storage.referenced} />
                  <span className="muted small">{t("{own} own writes of {total} referenced", { own: bytes(b.storage.used), total: bytes(b.storage.referenced) })}</span>
                </span>
              ) : (
                <span className="muted">—</span>
              )}
            </dd>
            <dt>{t("Idle pause")}</dt>
            <dd className="wide">
              <IdlePauseEditor value={b.idle_pause} canEdit={manage && extendAllowed} onSave={(v) => api.setBranchIdlePause(b.name, v).then(() => onChange())} />
            </dd>
            {b.last_connected_at && (
              <>
                <dt>{t("Last connected")}</dt>
                <dd className="wide" title={formatDateTime(b.last_connected_at)}>
                  {relative(b.last_connected_at)}
                </dd>
              </>
            )}
            {b.reset_at && (
              <>
                <dt>Reset</dt>
                <dd className="wide" title={formatDateTime(b.reset_at)}>
                  {relative(b.reset_at)}
                </dd>
              </>
            )}
          </dl>
          {manage ? (
            <div className="brow-manage">
              {more.length > 0 && ready && !extendWhy && (
                <div className="brow-keep" data-tour="branch-ttl">
                  <span className="field-label" id={`${detailsId}-keep`}>
                    {t("Keep for")}
                  </span>
                  <div className="segmented small" role="group" aria-labelledby={`${detailsId}-keep`}>
                    {more.map(([v, l]) => (
                      <button type="button" key={v} aria-pressed={false} disabled={working} onClick={() => extend(v, t("Extended"))}>
                        {t(l)}
                      </button>
                    ))}
                  </div>
                </div>
              )}
            </div>
          ) : (
            <p className="muted small">{t("Sign in to extend, reset or delete.")}</p>
          )}
          <BranchTabs
            branch={b.name}
            tabs={[
              ...(sql ? [{ id: "sql", label: "SQL", hint: "Run queries on this Branch.", body: sql }] : []),
              ...(manage && !failed && showCheckpoints(b, (a) => allowed(can, a))
                ? [
                    {
                      id: "checkpoints",
                      label: "Checkpoints",
                      body: <CheckpointPanel branch={b} ready={ready} allow={(a) => allowed(can, a)} hideTitle onChange={onChange} onFork={allowed(can, "branch.fork") ? (cp) => setForking({ checkpoint: cp }) : undefined} />,
                    },
                  ]
                : []),
              ...(extra ? [{ id: "transactions", label: "Transactions", hint: "Recorded changes of this Branch, newest first. You can search or filter them and, where your role allows, go back to a point in time.", body: extra }] : []),
              ...(tunnel ? [{ id: "tunnel", label: "Tunnel", body: tunnel }] : []),
            ]}
          />
        </div>
      )}
      {forking && (
        <ForkBranch
          branch={b}
          initialCheckpoint={forking.checkpoint}
          prefix={ownerPrefix}
          onClose={() => setForking(null)}
          onForked={(made, opId) => {
            onForked?.({ name: made, base: b.base, runtime: b.runtime, startedAt: Date.now(), state: "running" }, opId);
            onChange();
          }}
        />
      )}
    </li>
  );
}
