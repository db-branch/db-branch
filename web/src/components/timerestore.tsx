import type { HistoryRestorePreview } from "../api";
import { formatDateTime } from "../lib/format";
import { toLocalInput } from "../lib/history";
import { t } from "../lib/i18n";
import { Confirm, PREVIEW_UNSUPPORTED, previewConfirmText } from "./checkpoints";

// TimeRestore: pick a time inside the recorded range and take the Branch back
// to its state then. The server's dry run is shown before the restore is done.
export function TimeRestore({
  branch,
  range,
  value,
  why,
  working,
  previewing,
  previewSupported,
  preview,
  ask,
  onValue,
  onPreview,
  onCancel,
  onConfirm,
  saveFirst,
  forkAt,
}: {
  branch: string;
  range: { newest: string; oldest?: string };
  value: string;
  why?: string;
  working: boolean;
  previewing: boolean;
  previewSupported?: boolean;
  preview: HistoryRestorePreview | null;
  ask: { time: string } | null;
  onValue: (v: string) => void;
  onPreview: () => void;
  onCancel: () => void;
  onConfirm: () => void;
  saveFirst: { onSave: () => void; why?: string };
  forkAt?: { why?: string; onPick: () => void };
}) {
  // Whole seconds inside the range: the field has no milliseconds.
  const min = range.oldest ? toLocalInput(new Date(Math.ceil(Date.parse(range.oldest) / 1000) * 1000).toISOString()) : undefined;
  const max = toLocalInput(new Date(Math.floor(Date.parse(range.newest) / 1000) * 1000).toISOString());
  return (
    <section className="tx-time" aria-label={t("Restore to a point in time")}>
      <h3 className="tx-time-title">{t("Restore to a point in time")}</h3>
      <p className="muted small">{t("Choose a time within the recorded range to return to the state at that moment. The current state is not saved, so save a checkpoint first (in the Checkpoints tab) if you may need it.")}</p>
      <p className="small">
        {range.oldest ? t("Recorded range") : t("Recorded up to")}: <span className="mono">{range.oldest ? `${formatDateTime(range.oldest)} – ${formatDateTime(range.newest)}` : formatDateTime(range.newest)}</span>
      </p>
      <form
        className="cps-restore-time"
        onSubmit={(e) => {
          e.preventDefault();
          onPreview();
        }}
      >
        <input type="datetime-local" step="1" min={min} max={max} value={value} onChange={(e) => onValue(e.target.value)} aria-label={t("Restore to time")} disabled={(!!why && (!forkAt || !!forkAt.why)) || working} />
        <button type="submit" disabled={!!why || !value || previewing || working} title={why}>
          {t("Restore to time")}
        </button>
        {forkAt && (
          <button type="button" disabled={!!forkAt.why || !value || working} title={forkAt.why} onClick={forkAt.onPick}>
            {t("Open as new branch…")}
          </button>
        )}
      </form>
      {previewSupported === false && !preview && !ask && <p className="muted small">{t(PREVIEW_UNSUPPORTED)}</p>}
      {(preview || ask) && (
        <Confirm
          label={t("Restore to time")}
          text={
            preview
              ? previewConfirmText(branch, preview)
              : t("Restore {name} to {time}? The branch continues on a new line. The current state of {name} is replaced and is not saved: save a checkpoint first if you may need it. Every checkpoint you already have stays.", {
                  name: branch,
                  time: formatDateTime(ask!.time),
                })
          }
          note={!preview && previewSupported === false ? t(PREVIEW_UNSUPPORTED) : undefined}
          action={t("Confirm restore")}
          working={working}
          onCancel={onCancel}
          onConfirm={onConfirm}
          saveFirst={saveFirst}
        />
      )}
    </section>
  );
}
