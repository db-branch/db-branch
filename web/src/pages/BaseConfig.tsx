import { useEffect, useState } from "react";
import { api, type Base, canBase, type ConfigEntry, type ConfigView } from "../api";
import { ErrorLine, Info } from "../components/ui";
import { t } from "../lib/i18n";
import { useLive } from "../lib/live";

export function EffectiveConfigTable({ entries }: { entries: ConfigEntry[] }) {
  if (entries.length === 0) {
    return <p className="muted small">{t("No effective configuration entries.")}</p>;
  }
  return (
    <div className="table-wrap">
      <table className="rows compact">
        <thead>
          <tr>
            <th>Key</th>
            <th>Value</th>
            <th>Layer</th>
            <th>Line</th>
          </tr>
        </thead>
        <tbody>
          {entries.map((entry, idx) => (
            <tr key={`${entry.key}-${idx}`}>
              <td className="mono">{entry.key}</td>
              <td className="mono">{entry.value}</td>
              <td>
                <span className="badge">{entry.layer}</span>
              </td>
              <td className="mono muted">{entry.line}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

export function ConfigPanel({
  view,
  draft,
  manage,
  dirty,
  clearable,
  busy,
  error,
  notice,
  onDraft,
  onSave,
  onClear,
}: {
  view?: ConfigView;
  draft: string;
  manage: boolean;
  dirty: boolean;
  clearable: boolean;
  busy: boolean;
  error: unknown;
  notice: string | null;
  onDraft: (v: string) => void;
  onSave: () => void;
  onClear: () => void;
}) {
  const warnings = view?.warnings ?? [];
  const entries = view?.effective ?? [];
  return (
    <section className="panel" aria-label="Database config">
      <h2>
        Database config{" "}
        <Info label="About database config">
          {t("Per-base configuration overrides inherit to every branch forked or cloned from this base. Layer precedence: fixed < profile < engine < base < module.")}
        </Info>
      </h2>
      <label className="setting">
        <span className="field-label">Base override</span>
        <textarea
          className="mono"
          rows={4}
          value={draft}
          disabled={!manage || busy}
          placeholder={view?.engine === "postgres" ? "work_mem = '32MB'" : "max_connections = 300"}
          onChange={(e) => onDraft(e.target.value)}
        />
      </label>
      {manage && (
        <div className="form-actions">
          <button type="button" className="text-button" disabled={busy || !clearable} onClick={onClear}>
            {t("Clear")}
          </button>
          <button type="button" className="primary" disabled={busy || !dirty} onClick={onSave}>
            {t("Save")}
          </button>
        </div>
      )}
      <ErrorLine error={error} />
      {notice && <p className="muted small">{t(notice)}</p>}
      {warnings.map((w, i) => (
        <p key={i} className="reason warn">
          {w}
        </p>
      ))}
      <h3>Effective config</h3>
      <EffectiveConfigTable entries={entries} />
    </section>
  );
}

export function ConfigCard({ base }: { base: Base }) {
  const allowed = canBase(base, "base.config.read");
  const { data: view, error: loadError, reload } = useLive(() => (allowed ? api.getBaseConfig(base.name) : Promise.resolve(null)), ["base", "setting"]);
  const manage = canBase(base, "base.config");
  const current = view?.base_override ?? base.config_override ?? "";
  const [synced, setSynced] = useState(current);
  const [draft, setDraft] = useState(current);
  const [savedView, setSavedView] = useState<ConfigView | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [saveError, setSaveError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    setSavedView(null);
    setNotice(null);
    setSaveError(null);
    setSynced(current);
    setDraft(current);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [base.name]);

  useEffect(() => {
    setSavedView(null);
  }, [view]);

  useEffect(() => {
    if (current !== synced) {
      setDraft((d) => (d === synced ? current : d));
      setSynced(current);
    }
  }, [current, synced]);

  if (!allowed) return null;

  const shown = savedView ?? view ?? undefined;
  const baseline = savedView ? (savedView.base_override ?? "") : current;
  const dirty = draft !== baseline;

  const submit = async (next: string) => {
    setBusy(true);
    try {
      const res = await api.putBaseConfig(base.name, next);
      const nextOverride = res.base_override ?? "";
      setSavedView(res);
      setSynced(nextOverride);
      setDraft(nextOverride);
      setNotice(res.notice ?? "Changes apply from the next server start (restarted, resumed, restored, forked, or upgraded branches and bases).");
      setSaveError(null);
      reload();
    } catch (e) {
      setNotice(null);
      setSaveError(e);
    } finally {
      setBusy(false);
    }
  };

  return (
    <ConfigPanel
      view={shown}
      draft={draft}
      manage={manage}
      dirty={dirty}
      clearable={baseline !== ""}
      busy={busy}
      error={saveError ?? loadError}
      notice={notice}
      onDraft={setDraft}
      onSave={() => submit(draft)}
      onClear={() => submit("")}
    />
  );
}
