import { ReactNode, useEffect, useId, useRef, useState } from "react";
import { Icon } from "./marks";
import { formatError } from "../lib/errors";
import { normalizeIdlePause } from "../lib/duration";
import { t } from "../lib/i18n";

export function Drawer({ title, onClose, children, wide }: { title: string; onClose: () => void; children: ReactNode; wide?: boolean }) {
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);
  return (
    <div className="scrim" onMouseDown={onClose}>
      <aside className={wide ? "drawer wide" : "drawer"} role="dialog" aria-label={title} onMouseDown={(e) => e.stopPropagation()}>
        <header className="drawer-head">
          <h2>{title}</h2>
          <button className="text-button" onClick={onClose}>
            {t("Close")}
          </button>
        </header>
        {children}
      </aside>
    </div>
  );
}

export function Dialog({ title, onClose, children }: { title: string; onClose: () => void; children: ReactNode }) {
  return (
    <div className="scrim center" onMouseDown={onClose}>
      <div className="dialog" role="dialog" aria-label={title} onMouseDown={(e) => e.stopPropagation()}>
        <h2>{title}</h2>
        {children}
      </div>
    </div>
  );
}

export type MenuItem = { label: string; onSelect: () => void; danger?: boolean; disabled?: boolean };

// Menu opens a list of actions. The list is fixed-positioned against the
// viewport (flipping up near the bottom), so a scrolling table cannot clip it.
export function Menu({ items, label }: { items: MenuItem[]; label: string }) {
  const [at, setAt] = useState<{ right: number; top?: number; bottom?: number } | null>(null);
  const ref = useRef<HTMLDivElement>(null);
  const open = at !== null;
  useEffect(() => {
    if (!open) return;
    const close = (e: Event) => {
      if (e.type === "mousedown" && ref.current?.contains(e.target as Node)) return;
      setAt(null);
    };
    const esc = (e: KeyboardEvent) => e.key === "Escape" && setAt(null);
    window.addEventListener("mousedown", close);
    window.addEventListener("scroll", close, true);
    window.addEventListener("resize", close);
    window.addEventListener("keydown", esc);
    return () => {
      window.removeEventListener("mousedown", close);
      window.removeEventListener("scroll", close, true);
      window.removeEventListener("resize", close);
      window.removeEventListener("keydown", esc);
    };
  }, [open]);
  const toggle = (e: { currentTarget: HTMLElement }) => {
    if (open) return setAt(null);
    const r = e.currentTarget.getBoundingClientRect();
    const right = Math.max(8, window.innerWidth - r.right);
    const roomBelow = window.innerHeight - r.bottom;
    setAt(roomBelow < items.length * 28 + 24 ? { right, bottom: window.innerHeight - r.top + 4 } : { right, top: r.bottom + 4 });
  };
  return (
    <div className="menu" ref={ref}>
      <button className="icon-button" aria-label={label} title={label} aria-expanded={open} onClick={toggle}>
        <Icon name="more" />
      </button>
      {at && (
        <ul className="menu-list" role="menu" style={{ position: "fixed", right: at.right, top: at.top, bottom: at.bottom, left: "auto" }}>
          {items.map((it) => (
            <li key={it.label}>
              <button
                role="menuitem"
                className={it.danger ? "danger" : ""}
                disabled={it.disabled}
                onClick={() => {
                  setAt(null);
                  it.onSelect();
                }}
              >
                {it.label}
              </button>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

export function Field({ label, hint, children }: { label: string; hint?: string; children: ReactNode }) {
  return (
    <label className="field">
      <span className="field-label">{label}</span>
      {children}
      {hint && <span className="field-hint">{hint}</span>}
    </label>
  );
}

function renderError(f: NonNullable<ReturnType<typeof formatError>>, note?: string) {
  return (
    <>
      {f.text}
      {note ? ` ${note}` : ""}
      {f.detail && <small className="error-detail">{f.detail}</small>}
    </>
  );
}

export function ErrorText({ error, note }: { error: unknown; note?: string }) {
  const f = formatError(error);
  return f ? renderError(f, note) : null;
}

export function ErrorLine({ error, note }: { error: unknown; note?: string }) {
  const f = formatError(error);
  return f ? (
    <p className="error-line" role="alert">
      {renderError(f, note)}
    </p>
  ) : null;
}

export function Empty({ line, action }: { line: string; action?: ReactNode }) {
  return (
    <div className="empty">
      <p>{line}</p>
      {action}
    </div>
  );
}

// Info is an "i" mark that explains something on hover or focus. The tip is
// fixed-positioned so scrolling containers do not clip it.
export function Info({ children, label = "More information" }: { children: ReactNode; label?: string }) {
  const [at, setAt] = useState<{ x: number; y: number } | null>(null);
  const id = useId();
  const show = (e: { currentTarget: HTMLElement }) => {
    const r = e.currentTarget.getBoundingClientRect();
    setAt({ x: Math.min(Math.max(r.left + r.width / 2, 150), window.innerWidth - 150), y: r.bottom + 6 });
  };
  return (
    <span
      className="info"
      tabIndex={0}
      role="button"
      aria-label={label}
      aria-describedby={at ? id : undefined}
      onMouseEnter={show}
      onFocus={show}
      onMouseLeave={() => setAt(null)}
      onBlur={() => setAt(null)}
      onKeyDown={(e) => e.key === "Escape" && setAt(null)}
    >
      i
      {at && (
        <span role="tooltip" id={id} className="info-tip" style={{ left: at.x, top: at.y }}>
          {children}
        </span>
      )}
    </span>
  );
}

/** IdlePauseEditor displays and edits an optional idle auto-pause override (duration, "off", or null to inherit). */
export function IdlePauseEditor({
  value,
  canEdit,
  onSave,
}: {
  value?: string | null;
  canEdit?: boolean;
  onSave: (idlePause: string | null) => Promise<unknown>;
}) {
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState(value ?? "");
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);

  if (!editing) {
    return (
      <span>
        <span className="mono">{value || t("inherit")}</span>
        {canEdit && (
          <>
            {" "}
            <button
              type="button"
              className="text-button"
              onClick={() => {
                setDraft(value ?? "");
                setError(null);
                setEditing(true);
              }}
            >
              {t("Edit")}
            </button>
          </>
        )}
      </span>
    );
  }

  const save = async () => {
    setBusy(true);
    setError(null);
    const next = normalizeIdlePause(draft) ?? null;
    try {
      await onSave(next);
      setEditing(false);
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div>
      <div className="form-actions">
        <input
          className="mono"
          value={draft}
          onChange={(e) => setDraft(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter") {
              e.preventDefault();
              void save();
            } else if (e.key === "Escape") {
              e.preventDefault();
              setEditing(false);
            }
          }}
          placeholder="30m"
          aria-label={t("Idle auto-pause")}
          disabled={busy}
        />
        <button type="button" className="primary" disabled={busy} onClick={save}>
          {t("Save")}
        </button>
        <button type="button" disabled={busy} onClick={() => setEditing(false)}>
          {t("Cancel")}
        </button>
      </div>
      <p className="muted small">{t("Duration such as 30m, off, or empty to inherit.")}</p>
      <ErrorLine error={error} />
    </div>
  );
}
