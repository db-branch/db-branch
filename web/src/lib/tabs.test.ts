import { afterEach, describe, expect, it, vi } from "vitest";
import { savedTab, saveTab, showTab, shownTab, tabAfterKey, takeRequestedTab } from "./tabs";

describe("remembered tab", () => {
  afterEach(() => vi.unstubAllGlobals());
  it("is kept for each branch", () => {
    const store = new Map<string, string>();
    vi.stubGlobal("localStorage", { getItem: (k: string) => store.get(k) ?? null, setItem: (k: string, v: string) => void store.set(k, v) });
    saveTab("a", "checkpoints");
    saveTab("b", "sql");
    expect(savedTab("a")).toBe("checkpoints");
    expect(savedTab("b")).toBe("sql");
    expect(savedTab("c")).toBe("");
  });
  it("works without storage", () => {
    vi.stubGlobal("localStorage", {
      getItem: () => {
        throw new Error("blocked");
      },
      setItem: () => {
        throw new Error("blocked");
      },
    });
    expect(savedTab("a")).toBe("");
    expect(() => saveTab("a", "sql")).not.toThrow();
  });
});

describe("shownTab", () => {
  it("is the wanted tab when it is offered, else the first", () => {
    expect(shownTab(["sql", "checkpoints"], "checkpoints")).toBe("checkpoints");
    expect(shownTab(["sql", "checkpoints"], "transactions")).toBe("sql");
    expect(shownTab(["sql"], "")).toBe("sql");
    expect(shownTab([], "sql")).toBe("");
  });
});

describe("tabAfterKey", () => {
  const ids = ["sql", "checkpoints", "transactions"];
  it("moves with the arrows and wraps around", () => {
    expect(tabAfterKey(ids, "sql", "ArrowRight")).toBe("checkpoints");
    expect(tabAfterKey(ids, "transactions", "ArrowRight")).toBe("sql");
    expect(tabAfterKey(ids, "sql", "ArrowLeft")).toBe("transactions");
  });
  it("jumps with Home and End and ignores other keys", () => {
    expect(tabAfterKey(ids, "checkpoints", "Home")).toBe("sql");
    expect(tabAfterKey(ids, "checkpoints", "End")).toBe("transactions");
    expect(tabAfterKey(ids, "checkpoints", "a")).toBeUndefined();
    expect(tabAfterKey(ids, "nope", "ArrowRight")).toBeUndefined();
  });
});

describe("a requested tab", () => {
  it("is kept until a page takes it, once", () => {
    showTab("checkpoints");
    expect(takeRequestedTab()).toBe("checkpoints");
    expect(takeRequestedTab()).toBe("");
  });
});
