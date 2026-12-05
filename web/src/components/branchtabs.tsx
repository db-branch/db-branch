import { createContext, ReactNode, useContext, useEffect, useId, useRef, useState } from "react";
import { t } from "../lib/i18n";
import { SHOW_TAB, savedTab, saveTab, shownTab, tabAfterKey, takeRequestedTab } from "../lib/tabs";

export type BranchTab = { id: string; label: string; hint?: string; body: ReactNode };

// Whether the tab a panel is in is the one shown. A panel that polls can wait while it is not.
const ActiveTab = createContext(true);
export const useTabActive = () => useContext(ActiveTab);

// BranchTabs: SQL, Checkpoints and Transactions of a branch as tabs, in the order given. With one
// there is nothing to switch, so only its heading is drawn instead of the tab bar. Every
// panel stays mounted (the others are only hidden), in the same tree whatever
// the number of tabs, so a query being typed or a restore being confirmed is
// still there when the person comes back to the tab.
export function BranchTabs({ branch, tabs, bare }: { branch: string; tabs: BranchTab[]; bare?: boolean }) {
  const uid = useId();
  const ids = tabs.map((x) => x.id);
  const [want, setWant] = useState(() => takeRequestedTab() || savedTab(branch));
  const current = shownTab(ids, want);
  const buttons = useRef<Record<string, HTMLButtonElement | null>>({});
  const choose = (id: string) => {
    setWant(id);
    saveTab(branch, id);
  };
  const first = useRef(true);
  useEffect(() => {
    if (first.current) {
      first.current = false;
      return;
    }
    setWant(savedTab(branch));
  }, [branch]);
  // Something else (the tour) asks for a tab.
  useEffect(() => {
    const on = (e: Event) => {
      const id = (e as CustomEvent<string>).detail;
      takeRequestedTab();
      if (ids.includes(id)) setWant(id);
    };
    window.addEventListener(SHOW_TAB, on);
    const asked = takeRequestedTab();
    if (asked && ids.includes(asked)) setWant(asked);
    return () => window.removeEventListener(SHOW_TAB, on);
  }, [ids.join(",")]); // eslint-disable-line react-hooks/exhaustive-deps

  if (tabs.length === 0) return null;
  const single = tabs.length === 1;
  const active = tabs.find((x) => x.id === current);
  const Wrap = bare ? "div" : "section";
  return (
    <Wrap className={bare ? "branch-tabs" : "branch-section branch-tabs"} id={single ? tabs[0].id : undefined}>
      {single ? (
        <h2>{tabs[0].label}</h2>
      ) : (
        <div className="segmented tabs" role="tablist">
          {tabs.map((x) => (
            <button
              key={x.id}
              ref={(el) => void (buttons.current[x.id] = el)}
              type="button"
              role="tab"
              id={`${uid}-tab-${x.id}`}
              aria-selected={current === x.id}
              aria-controls={`${uid}-panel-${x.id}`}
              tabIndex={current === x.id ? 0 : -1}
              className={current === x.id ? "on" : ""}
              title={x.hint ? t(x.hint) : undefined}
              onClick={() => choose(x.id)}
              onKeyDown={(e) => {
                const next = tabAfterKey(ids, x.id, e.key);
                if (!next) return;
                e.preventDefault();
                choose(next);
                buttons.current[next]?.focus();
              }}
            >
              {x.label}
            </button>
          ))}
        </div>
      )}
      {!single && active?.hint && <p className="muted small tab-hint">{t(active.hint)}</p>}
      {tabs.map((x) => (
        <div
          key={x.id}
          role={single ? undefined : "tabpanel"}
          id={single ? undefined : `${uid}-panel-${x.id}`}
          aria-labelledby={single ? undefined : `${uid}-tab-${x.id}`}
          tabIndex={single ? undefined : 0}
          hidden={current !== x.id}
          className="branch-tabpanel"
        >
          <ActiveTab.Provider value={current === x.id}>{x.body}</ActiveTab.Provider>
        </div>
      ))}
    </Wrap>
  );
}
