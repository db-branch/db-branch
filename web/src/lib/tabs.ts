// The tabs of a branch's page (SQL, Checkpoints, Transactions): which one is
// shown is remembered for each branch, and the arrow keys move between them.

const KEY = (branch: string) => `db-branch.branch-tab.${branch}`;

// savedTab: the tab last chosen for the branch ("" when none or storage is not available).
export function savedTab(branch: string): string {
  try {
    return localStorage.getItem(KEY(branch)) ?? "";
  } catch {
    return "";
  }
}

export function saveTab(branch: string, id: string): void {
  try {
    localStorage.setItem(KEY(branch), id);
  } catch {
    /* storage unavailable: the choice lasts until the page is left */
  }
}

// shownTab: the tab to show: the wanted one when it is there, else the first.
export function shownTab(ids: string[], want: string): string {
  return ids.includes(want) ? want : (ids[0] ?? "");
}

// tabAfterKey: the tab an arrow, Home or End key moves to from current (undefined for any other key).
export function tabAfterKey(ids: string[], current: string, key: string): string | undefined {
  const i = ids.indexOf(current);
  if (i < 0 || ids.length === 0) return undefined;
  switch (key) {
    case "ArrowRight":
    case "ArrowDown":
      return ids[(i + 1) % ids.length];
    case "ArrowLeft":
    case "ArrowUp":
      return ids[(i - 1 + ids.length) % ids.length];
    case "Home":
      return ids[0];
    case "End":
      return ids[ids.length - 1];
    default:
      return undefined;
  }
}

// The tour (or anything else) can ask for a tab to be shown.
export const SHOW_TAB = "dbb:show-tab";
// The request is kept, so a branch page that is not drawn yet shows the tab when it is.
let requested = "";
export function showTab(id: string): void {
  requested = id;
  if (typeof window !== "undefined") window.dispatchEvent(new CustomEvent(SHOW_TAB, { detail: id }));
}
// takeRequestedTab: the tab asked for and not shown yet ("" when none).
export function takeRequestedTab(): string {
  const r = requested;
  requested = "";
  return r;
}
