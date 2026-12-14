import { afterEach, describe, expect, it, vi } from "vitest";
import { api, type HistoryRestorePreview, type HistoryStatus, type HistoryTx } from "../api";
import { filterTxs, firstLine, hasForkAt, historyRange, lineChoices, previousTx, toLocalInput, hasHistoryModule, hasRestorePreview, mergeLineEvents, prepareHistoryRestore, rowsLabel, tablesOf, txNumber } from "./history";

describe("hasHistoryModule", () => {
  it("is true only when the history module is loaded", () => {
    expect(hasHistoryModule({ modules: ["proxysql 0.1.0", "history 0.2.0"] })).toBe(true);
    expect(hasHistoryModule({ modules: ["history"] })).toBe(true);
    expect(hasHistoryModule({ modules: ["proxysql 0.1.0", "history-extra 1"] })).toBe(false);
    expect(hasHistoryModule({ modules: [] })).toBe(false);
    expect(hasHistoryModule(undefined)).toBe(false);
  });
});

describe("txNumber", () => {
  it("is the sequence number of the GTID", () => {
    expect(txNumber("bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:42")).toBe("42");
    expect(txNumber("plain")).toBe("plain");
  });
});

describe("rowsLabel", () => {
  it("counts what changed and leaves out what did not", () => {
    expect(rowsLabel({ inserted: 2, updated: 1, deleted: 0, ddl: false })).toBe("+2 ~1");
    expect(rowsLabel({ inserted: 0, updated: 0, deleted: 5, ddl: false })).toBe("-5");
    expect(rowsLabel({ inserted: 0, updated: 0, deleted: 0, ddl: true })).toBe("schema");
    expect(rowsLabel({ inserted: 0, updated: 0, deleted: 0, ddl: false })).toBe("no rows");
  });
});

describe("firstLine", () => {
  it("joins lines and cuts long text", () => {
    expect(firstLine("insert into t\n   values (1)")).toBe("insert into t values (1)");
    expect(firstLine("x".repeat(100), 10)).toBe("xxxxxxxxx…");
  });
});

const mk = (n: number, sql: string, tables: string[], extra: Partial<HistoryTx> = {}): HistoryTx => ({
  gtid: `u:${n}`,
  time: "2026-11-12T10:00:00Z",
  sql,
  truncated: false,
  tables: tables.map((name) => ({ name, inserted: 1, updated: 0, deleted: 0 })),
  inserted: 1,
  updated: 0,
  deleted: 0,
  ddl: false,
  file: "binlog.000001",
  ...extra,
});
const sample = [mk(1, "INSERT INTO shop.orders VALUES (1)", ["shop.orders"]), mk(2, "UPDATE shop.items SET qty = 2", ["shop.items"]), mk(3, "DELETE FROM shop.orders WHERE id = 1", ["shop.orders"]), mk(4, "", ["shop.items"])];

describe("tablesOf", () => {
  it("lists the tables the transactions touched, once each, sorted", () => {
    expect(tablesOf(sample)).toEqual(["shop.items", "shop.orders"]);
    expect(tablesOf([])).toEqual([]);
  });
});

describe("filterTxs", () => {
  it("keeps everything for an empty filter", () => {
    expect(filterTxs(sample, { text: "", table: "" })).toHaveLength(4);
    expect(filterTxs(sample, { text: "  ", table: "" })).toHaveLength(4);
  });
  it("matches the statement without regard to case, and the transaction number", () => {
    expect(filterTxs(sample, { text: "update", table: "" }).map((x) => x.gtid)).toEqual(["u:2"]);
    expect(filterTxs(sample, { text: "#3", table: "" }).map((x) => x.gtid)).toEqual(["u:3"]);
    expect(filterTxs(sample, { text: "3", table: "" }).map((x) => x.gtid)).toEqual(["u:3"]);
  });
  it("narrows by table, and both filters together", () => {
    expect(filterTxs(sample, { text: "", table: "shop.orders" }).map((x) => x.gtid)).toEqual(["u:1", "u:3"]);
    expect(filterTxs(sample, { text: "delete", table: "shop.orders" }).map((x) => x.gtid)).toEqual(["u:3"]);
    expect(filterTxs(sample, { text: "delete", table: "shop.items" })).toEqual([]);
  });
});

describe("mergeLineEvents", () => {
  it("deduplicates newest and older pages and returns oldest-first order", () => {
    const newest = [mk(4, "", []), mk(3, "", [])];
    const older = [mk(3, "", []), mk(2, "", []), mk(1, "", [])];
    expect(mergeLineEvents(newest, older).map((x) => x.gtid)).toEqual(["u:1", "u:2", "u:3", "u:4"]);
  });
});

describe("hasRestorePreview and prepareHistoryRestore", () => {
  const origFetch = globalThis.fetch;
  afterEach(() => {
    globalThis.fetch = origFetch;
  });

  it("recognizes restore_dry_run capability only when explicitly present", () => {
    expect(hasRestorePreview({ capabilities: ["restore_dry_run"] })).toBe(true);
    expect(hasRestorePreview({ capabilities: [] })).toBe(false);
    expect(hasRestorePreview({})).toBe(false);
    expect(hasRestorePreview(undefined)).toBe(false);
  });
  it("skips preview API call when module status lacks restore_dry_run (old 0.1.5 module) or errors", async () => {
    const preview = vi.fn<() => Promise<HistoryRestorePreview>>();
    const fetchOld = vi.fn<(node?: string) => Promise<HistoryStatus>>().mockResolvedValue({ record_all: false, licensed: true });
    const oldRes = await prepareHistoryRestore("n2", undefined, fetchOld, preview);
    expect(oldRes).toEqual({ supported: false, known: true, preview: null });
    expect(fetchOld).toHaveBeenCalledWith("n2");
    expect(preview).not.toHaveBeenCalled();

    const errRes = await prepareHistoryRestore("n2", undefined, vi.fn().mockRejectedValue(new Error("404")), preview);
    expect(errRes).toEqual({ supported: false, known: false, preview: null });
    expect(preview).not.toHaveBeenCalled();
  });
  it("calls preview API via api.historyStatus and api.historyRestorePreview when restore_dry_run is present, and guards older node responses", async () => {
    const samplePreview: HistoryRestorePreview = { dry_run: true, line: 0, base: "cp1", replay: 1, gtid: "u:2", time: "2026-11-12T10:00:00Z" };
    const fetchMock = vi.fn(async (input: string | URL | Request) => {
      const url = String(input);
      if (url === "/v1/ext/history/status?node=n1") {
        return new Response(JSON.stringify({ capabilities: ["restore_dry_run"] }), { status: 200 });
      }
      if (url === "/v1/ext/history/status?node=n2") {
        return new Response(JSON.stringify({ engines: ["mysql"], licensed: true }), { status: 200 });
      }
      if (url === "/v1/ext/history/branches/x/restore") {
        return new Response(JSON.stringify(samplePreview), { status: 200 });
      }
      return new Response("{}", { status: 404 });
    });
    vi.stubGlobal("fetch", fetchMock);

    const newRes = await prepareHistoryRestore("n1", undefined, api.historyStatus, () => api.historyRestorePreview("x", { line: 0, gtid: "u:2" }));
    expect(newRes).toEqual({ supported: true, known: true, preview: samplePreview });
    expect(fetchMock).toHaveBeenCalledWith("/v1/ext/history/status?node=n1", expect.objectContaining({ method: "GET" }));
    expect(fetchMock).toHaveBeenCalledWith("/v1/ext/history/branches/x/restore", expect.objectContaining({ method: "POST" }));

    fetchMock.mockClear();
    const oldRes = await prepareHistoryRestore("n2", undefined, api.historyStatus, () => api.historyRestorePreview("x", { line: 0, gtid: "u:2" }));
    expect(oldRes).toEqual({ supported: false, known: true, preview: null });
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock).toHaveBeenCalledWith("/v1/ext/history/status?node=n2", expect.anything());
  });
});

const mkTx = (n: number, time: string): HistoryTx => ({ gtid: `u:${n}`, time, sql: "", truncated: false, tables: [], inserted: 0, updated: 0, deleted: 0, ddl: false, file: "f" });

describe("historyRange", () => {
  it("is the newest and the oldest recorded time when everything is loaded", () => {
    const r = historyRange([mkTx(3, "2026-11-12T10:03:00Z"), mkTx(1, "2026-11-12T10:01:00Z")], false);
    expect(r).toEqual({ newest: "2026-11-12T10:03:00Z", oldest: "2026-11-12T10:01:00Z" });
  });
  it("has no oldest while older transactions are still unread, and nothing when empty", () => {
    expect(historyRange([mkTx(3, "2026-11-12T10:03:00Z")], true)).toEqual({ newest: "2026-11-12T10:03:00Z", oldest: undefined });
    expect(historyRange([], false)).toBeNull();
  });
});

describe("toLocalInput", () => {
  it("writes an instant as the local time a datetime-local field takes", () => {
    expect(toLocalInput(new Date(2026, 10, 12, 9, 8, 7).toISOString())).toBe("2026-11-12T09:08:07");
    expect(toLocalInput("nonsense")).toBe("");
  });
});

describe("previousTx", () => {
  const items = [mkTx(3, "c"), mkTx(2, "b"), mkTx(1, "a")];
  it("is the next older transaction in a newest-first list", () => {
    expect(previousTx(items, "u:3")?.gtid).toBe("u:2");
  });
  it("is undefined for the oldest one or an unknown one", () => {
    expect(previousTx(items, "u:1")).toBeUndefined();
    expect(previousTx(items, "u:9")).toBeUndefined();
  });
});

describe("lineChoices", () => {
  const ls = [
    { line: 0, live: false, parent: null, from: "" },
    { line: 1, live: false, parent: 0, from: "a" },
    { line: 2, live: true, parent: 0, from: "b" },
  ];
  it("offers one choice per lane drawn on the graph, on its newest line, named as the graph names it", () => {
    const lane = new Map([[0, 0], [1, 1], [2, 1]]);
    expect(lineChoices(ls, lane, 2)).toEqual({ choices: [{ line: 0, lane: 0 }, { line: 2, lane: 1 }], line: 2 });
  });
  it("starts on the live line and never picks one the branch does not have", () => {
    const lane = new Map([[0, 0], [1, 1], [2, 2]]);
    expect(lineChoices(ls, lane, null).line).toBe(2);
    expect(lineChoices(ls, lane, 7).line).toBe(2);
    expect(lineChoices(ls, lane, 0).line).toBe(0);
  });
  it("has no choice to make with one lane", () => {
    expect(lineChoices([ls[0]], new Map([[0, 0]]), null).choices).toHaveLength(1);
  });
  it("moves a line that continues another's lane to that lane's newest line", () => {
    const lane = new Map([[0, 0], [1, 1], [2, 1]]);
    expect(lineChoices(ls, lane, 1).line).toBe(2);
  });
});

describe("hasForkAt", () => {
  it("checks the fork_at capability in history status", () => {
    expect(hasForkAt(undefined)).toBe(false);
    expect(hasForkAt({ capabilities: ["restore_dry_run"] })).toBe(false);
    expect(hasForkAt({ capabilities: ["restore_dry_run", "fork_at"] })).toBe(true);
  });
});
