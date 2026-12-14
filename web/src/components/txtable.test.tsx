import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { HistoryTx } from "../api";
import { TxTableView } from "./txtable";

const mk = (n: number, sql: string, table = "shop.orders", extra: Partial<HistoryTx> = {}): HistoryTx => ({
  gtid: `u:${n}`,
  time: "2026-11-12T10:00:00Z",
  sql,
  truncated: false,
  tables: [{ name: table, inserted: 1, updated: 0, deleted: 0 }],
  inserted: 1,
  updated: 0,
  deleted: 0,
  ddl: false,
  file: "f",
  ...extra,
});
const noop = () => {};
const view = (items: HistoryTx[], props: Record<string, unknown> = {}) =>
  renderToStaticMarkup(<TxTableView items={items} filter={{ text: "", table: "" }} onFilter={noop} more={false} loading={false} onMore={noop} {...props} />);

describe("TxTableView", () => {
  it("lists the transactions newest first as a table with time, number, rows, tables and statement", () => {
    const h = view([mk(2, "UPDATE a SET b = 1"), mk(1, "INSERT INTO a VALUES (1)")]);
    expect(h).toMatch(/<table/);
    for (const c of ["Time", "Rows", "Tables", "Statement"]) expect(h).toContain(c);
    expect(h.indexOf("UPDATE a")).toBeLessThan(h.indexOf("INSERT INTO a"));
    expect(h).toContain("#2");
    expect(h).toContain("shop.orders");
  });
  it("shows the whole statement when it is opened, and marks one that was cut", () => {
    const h = view([mk(1, "INSERT INTO a VALUES (1)\nSELECT 2", "t", { truncated: true })]);
    expect(h).toContain("<details");
    expect(h).toContain("INSERT INTO a VALUES (1)");
    expect(h).toContain("Cut");
  });
  it("filters the rows it is given by the text and the table", () => {
    const items = [mk(1, "INSERT one"), mk(2, "INSERT two", "shop.items")];
    expect(view(items, { filter: { text: "two", table: "" } })).not.toContain("INSERT one");
    expect(view(items, { filter: { text: "", table: "shop.items" } })).not.toContain("INSERT one");
    const h = view(items, { filter: { text: "zzz", table: "" } });
    expect(h).toContain("No match");
  });
  it("offers the tables to choose from, and loading older ones only when there are more", () => {
    const items = [mk(1, "x"), mk(2, "y", "shop.items")];
    const h = view(items);
    expect(h).toContain("<option");
    expect(h).toContain("shop.items");
    expect(h).not.toContain("Load older");
    expect(view(items, { more: true })).toContain("Load older");
    expect(view(items, { more: true, loading: true })).toMatch(/<button[^>]*disabled[^>]*>Load older/);
  });
  it("says so when nothing is recorded yet", () => {
    expect(view([])).toContain("No transactions recorded yet.");
  });
  it("does not describe itself: the Transactions tab says what the list is", () => {
    expect(view([mk(1, "INSERT one")])).not.toContain("newest first");
  });
  describe("restoring from a row", () => {
    const items = [mk(3, "C"), mk(2, "B"), mk(1, "A")];
    const restore = { why: undefined as string | undefined, busy: false, picked: null as { gtid: string; when: "before" | "after" } | null, onPick: noop, onClose: noop, panel: null as unknown };
    it("has one quiet button on each row, not a pair", () => {
      const h = view(items, { restore });
      expect(h.match(/>Restore here…</g)).toHaveLength(3);
      expect(h).not.toContain("just before");
    });
    it("offers nothing without a restore, and disables the button with the reason when not allowed", () => {
      expect(view(items)).not.toContain("Restore here");
      const h = view(items, { restore: { ...restore, why: "Your role cannot do this." } });
      expect(h).toMatch(/<button[^>]*disabled=""[^>]*title="Your role cannot do this\."[^>]*>Restore here…</);
    });
    it("opens the choice of before or after under the picked row, with what to confirm", () => {
      const h = view(items, { restore: { ...restore, picked: { gtid: "u:2", when: "after" }, panel: <p>CONFIRM-HERE</p> } });
      expect(h).toContain("Go back to");
      expect(h).toMatch(/<input type="radio"[^>]*checked=""[^>]*\/> just after #2/);
      expect(h).toContain("just before #2");
      expect(h).toContain("CONFIRM-HERE");
      expect(h).toContain('aria-expanded="true"');
      expect(h.match(/aria-expanded="false"/g)).toHaveLength(2);
      expect(h.indexOf("CONFIRM-HERE")).toBeGreaterThan(h.indexOf("#2"));
      expect(h.indexOf("CONFIRM-HERE")).toBeLessThan(h.indexOf("#1"));
    });
    it("cannot choose before the oldest row it has", () => {
      const h = view(items, { restore: { ...restore, picked: { gtid: "u:1", when: "after" }, panel: null } });
      expect(h).toMatch(/<input type="radio"[^>]*disabled=""[^>]*\/> just before #1/);
    });
    it("shows Open as new branch… next to Restore here… when forkAt is given, and disables with reason", () => {
      const h = view(items, { restore, forkAt: { busy: false, onPick: noop } });
      expect(h.match(/>Restore here…</g)).toHaveLength(3);
      expect(h.match(/>Open as new branch…</g)).toHaveLength(3);
      const disabled = view(items, { forkAt: { why: "Available once it is ready.", busy: false, onPick: noop } });
      expect(disabled).toMatch(/<button[^>]*disabled=""[^>]*title="Available once it is ready\."[^>]*>Open as new branch…</);
    });
  });
  it("explains the empty list and has no search or restore to offer", () => {
    const h = view([], { restore: { busy: false, onRestore: noop } });
    expect(h).toContain("No transactions recorded yet. Once changes to this Branch are recorded, they are listed here and you can go back to any point.");
    expect(h).not.toContain('type="search"');
  });
});
