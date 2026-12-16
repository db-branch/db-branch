import { FormEvent, useEffect, useState } from "react";
import { api, ApiError, Branch, Checkpoint, HistoryRestorePreview } from "../api";
import { fullName, MAX_NAME, nameProblem } from "../lib/branchname";
import { normalizeIdlePause } from "../lib/duration";
import { formatDateTime } from "../lib/format";
import { txNumber } from "../lib/history";
import { t } from "../lib/i18n";
import { Dialog, ErrorLine, Field } from "./ui";

export type ForkPoint =
  | { gtid: string; tx: string; canBefore: boolean; when: "before" | "after"; line: number }
  | { at: string; line: number };

const ttls: [string, string][] = [
  ["1h", "1h"],
  ["4h", "4h"],
  ["24h", "1 day"],
  ["72h", "3 days"],
  ["168h", "7 days"],
  ["", "None"],
];

// ForkBranch opens a dialog to create an independent child branch from an
// existing branch's current state, one of its checkpoints, or a recorded point in time.
export function ForkBranch({
  branch,
  checkpoints: initialList,
  initialCheckpoint = "",
  point,
  initialPreview = null,
  prefix,
  onClose,
  onForked,
}: {
  branch: Branch;
  checkpoints?: Checkpoint[];
  initialCheckpoint?: string;
  point?: ForkPoint;
  initialPreview?: HistoryRestorePreview | null;
  prefix?: string;
  onClose: () => void;
  onForked?: (name: string, operationId: string) => void;
}) {
  const [name, setName] = useState("");
  const [checkpoint, setCheckpoint] = useState(initialCheckpoint);
  const [checkpoints, setCheckpoints] = useState<Checkpoint[]>(initialList ?? []);
  const [when, setWhen] = useState<"before" | "after">(point && "gtid" in point ? point.when : "after");
  const [preview, setPreview] = useState<HistoryRestorePreview | null>(initialPreview);
  const [previewing, setPreviewing] = useState(!!point && !initialPreview);
  const [previewError, setPreviewError] = useState<unknown>(null);
  const [ttl, setTtl] = useState("24h");
  const [idlePause, setIdlePause] = useState("");
  const [access, setAccess] = useState<"private" | "open">("private");
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (initialList || point) return;
    let alive = true;
    api.checkpoints(branch.name).then(
      (list) => {
        if (alive) setCheckpoints(list);
      },
      () => undefined,
    );
    return () => {
      alive = false;
    };
  }, [branch.name, initialList, point]);

  const pointKey = point ? ("gtid" in point ? `gtid:${point.gtid}:${when}:${point.line}` : `at:${point.at}:${point.line}`) : "";
  useEffect(() => {
    if (!point) return;
    let alive = true;
    setPreviewing(true);
    setPreviewError(null);
    const req = "gtid" in point ? { gtid: point.gtid, before: when === "before", line: point.line } : { at: point.at, line: point.line };
    api.forkBranchPreview(branch.name, req).then(
      (p) => {
        if (alive) {
          setPreview(p);
          setPreviewing(false);
        }
      },
      (err: unknown) => {
        if (alive) {
          setPreview(null);
          setPreviewError(err);
          setPreviewing(false);
        }
      },
    );
    return () => {
      alive = false;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [branch.name, pointKey]);

  const branchName = fullName(prefix, name);
  const problem = name ? nameProblem(prefix, name) : null;
  const hint =
    problem === "long"
      ? prefix
        ? t("Too long: after {prefix} you may type at most {max} characters.", { prefix, max: MAX_NAME - prefix.length })
        : t("Too long: at most {max} characters.", { max: MAX_NAME })
      : problem === "start"
        ? t("Start with a lowercase letter.")
        : problem === "chars"
          ? t("Use lowercase letters, digits and single hyphens; do not end with a hyphen.")
          : branchName && prefix
            ? t("The branch will be named {name}.", { name: branchName })
            : undefined;

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!name || problem || busy || (point && (previewing || !!previewError))) return;
    setError(null);
    setBusy(true);
    try {
      const pointBody = point
        ? "gtid" in point
          ? { gtid: point.gtid, ...(when === "before" ? { before: true } : {}), line: point.line }
          : { at: point.at, line: point.line }
        : { checkpoint: checkpoint || undefined };
      const op = await api.forkBranch(branch.name, {
        name,
        ...pointBody,
        ttl: ttl || undefined,
        idle_pause: normalizeIdlePause(idlePause),
        access,
      });
      onForked?.(branchName, op.id);
      onClose();
    } catch (err) {
      setError(err instanceof ApiError && err.code === "already_exists" ? t("A branch named {name} already exists. Pick another name, or delete that branch first.", { name: branchName }) : err);
      setBusy(false);
    }
  };

  const extraInitialCheckpoint = initialCheckpoint && initialCheckpoint !== "@reset" && !checkpoints.some((c) => c.name === initialCheckpoint);

  return (
    <Dialog title={point ? t("Open {name} as a new branch", { name: branch.name }) : t("Fork {name}", { name: branch.name })} onClose={onClose}>
      <form className="form" onSubmit={submit}>
        <Field label={t("Name")} hint={hint}>
          <div className="name-input">
            {prefix && <span className="name-prefix mono" aria-hidden="true">{prefix}</span>}
            <input
              className="mono"
              aria-label={prefix ? `${t("Name")} (${prefix}…)` : undefined}
              aria-invalid={problem ? true : undefined}
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder="experiment-1"
              autoFocus
              required
              maxLength={MAX_NAME}
            />
          </div>
        </Field>
        {point ? (
          <div className="fork-point">
            {"gtid" in point ? (
              <fieldset className="tx-when">
                <legend className="small">{t("Point in time")}</legend>
                {(["before", "after"] as const).map((w) => (
                  <label key={w} className="small">
                    <input
                      type="radio"
                      name="fork-at-when"
                      checked={when === w}
                      disabled={busy || (w === "before" && !point.canBefore)}
                      title={w === "before" && !point.canBefore ? t("There is no earlier recorded transaction to go back to, or older ones are not loaded yet.") : undefined}
                      onChange={() => setWhen(w)}
                    />{" "}
                    {w === "before" ? t("just before #{tx}", { tx: point.tx }) : t("just after #{tx}", { tx: point.tx })}
                  </label>
                ))}
              </fieldset>
            ) : (
              <p className="small muted">
                {t("Point in time")}: <span className="mono">{formatDateTime(point.at)}</span>
              </p>
            )}
            {previewing && <p className="muted small">{t("Loading...")}</p>}
            <ErrorLine error={previewError} />
            {preview && !previewing && (
              <p className="small fork-preview">
                {t("Forks from {base} and replays {count} transaction(s) up to #{tx} ({time}). {name} is not changed.", {
                  base: preview.base,
                  count: preview.replay,
                  tx: txNumber(preview.gtid),
                  time: formatDateTime(preview.time),
                  name: branch.name,
                })}
              </p>
            )}
          </div>
        ) : (
          <Field label={t("From")}>
            <select value={checkpoint} onChange={(e) => setCheckpoint(e.target.value)}>
              <option value="">{t("Current state")}</option>
              <option value="@reset">@reset</option>
              {extraInitialCheckpoint && <option value={initialCheckpoint}>{initialCheckpoint}</option>}
              {checkpoints.map((c) => (
                <option key={c.name} value={c.name}>
                  {c.name}
                </option>
              ))}
            </select>
          </Field>
        )}
        <Field label={t("TTL")}>
          <div className="segmented" role="radiogroup">
            {ttls.map(([v, l]) => (
              <button type="button" key={v} role="radio" aria-checked={ttl === v} className={ttl === v ? "on" : ""} onClick={() => setTtl(v)}>
                {l}
              </button>
            ))}
          </div>
        </Field>
        <Field label={t("Idle auto-pause")} hint={t("Duration such as 30m, off, or empty to inherit.")}>
          <input className="mono" value={idlePause} onChange={(e) => setIdlePause(e.target.value)} placeholder="30m" />
        </Field>
        <Field label={t("Access")}>
          <div className="segmented" role="radiogroup">
            {(["private", "open"] as const).map((v) => (
              <button type="button" key={v} role="radio" aria-checked={access === v} className={access === v ? "on" : ""} onClick={() => setAccess(v)}>
                {v === "private" ? t("Private") : t("Anyone")}
              </button>
            ))}
          </div>
        </Field>
        <ErrorLine error={error} />
        <div className="form-actions">
          <button type="button" onClick={onClose}>
            {t("Cancel")}
          </button>
          <button type="submit" className="primary" disabled={busy || !name || !!problem || (!!point && (previewing || !!previewError))}>
            {point ? t("Open as new branch") : "Fork"}
          </button>
        </div>
      </form>
    </Dialog>
  );
}
