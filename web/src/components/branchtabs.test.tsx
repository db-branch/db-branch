import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { BranchTabs, type BranchTab } from "./branchtabs";

const tabs: BranchTab[] = [
  { id: "sql", label: "SQL", body: <p>SQL BODY</p> },
  { id: "checkpoints", label: "Checkpoints", body: <p>CP BODY</p> },
  { id: "transactions", label: "Transactions", body: <p>TX BODY</p> },
];
const view = (t = tabs) => renderToStaticMarkup(<BranchTabs branch="x" tabs={t} />);

describe("BranchTabs", () => {
  it("is a tab list in the order given, with the first one selected", () => {
    const h = view();
    expect(h).toContain('role="tablist"');
    expect(h.match(/role="tab"/g)).toHaveLength(3);
    expect(h.indexOf(">SQL<")).toBeLessThan(h.indexOf(">Checkpoints<"));
    expect(h.indexOf(">Checkpoints<")).toBeLessThan(h.indexOf(">Transactions<"));
    expect(h).toMatch(/role="tab"[^>]*aria-selected="true"[^>]*tabindex="0"[^>]*class="on"[^>]*>SQL</);
    expect(h.match(/aria-selected="false"/g)).toHaveLength(2);
  });
  it("keeps every panel in the page and hides the ones not shown, so nothing typed or being confirmed is lost", () => {
    const h = view();
    expect(h).toContain("SQL BODY");
    expect(h).toContain("CP BODY");
    expect(h).toContain("TX BODY");
    expect(h.match(/role="tabpanel"/g)).toHaveLength(3);
    expect(h.match(/ hidden=""/g)).toHaveLength(2);
    expect(h).toMatch(/aria-controls="([^"]+)"/);
  });
  it("ties each tab to its panel", () => {
    const h = view();
    const ctl = /id="([^"]+-tab-checkpoints)" aria-selected="false" aria-controls="([^"]+)"/.exec(h)!;
    expect(h).toContain(`id="${ctl[2]}" aria-labelledby="${ctl[1]}"`);
  });
  it("says in a line what the shown tab is for", () => {
    const h = view([{ ...tabs[0], hint: "Run queries against this Branch." }, tabs[1]]);
    expect(h).toContain("Run queries against this Branch.");
  });
  it("says what a lone section is for as well", () => {
    expect(view([{ ...tabs[0], hint: "Run queries against this Branch." }])).toContain("Run queries against this Branch.");
  });
  it("has no tabs when there is only one section: just the section with its heading", () => {
    const h = view([tabs[1]]);
    expect(h).not.toContain("tablist");
    expect(h).toContain("<h2>Checkpoints</h2>");
    expect(h).not.toContain('role="tabpanel"');
    expect(h).toContain("CP BODY");
  });
  it("is a plain div, not a second section, when it sits in a section already", () => {
    const h = renderToStaticMarkup(<BranchTabs bare branch="x" tabs={tabs} />);
    expect(h).toMatch(/^<div class="branch-tabs"/);
  });
  it("shows nothing without sections", () => {
    expect(view([])).toBe("");
  });
});
