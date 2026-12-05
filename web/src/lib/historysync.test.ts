import { describe, expect, it, vi } from "vitest";
import { announceHistoryChange, onHistoryChanged } from "./historysync";

describe("history change announcements", () => {
  it("reaches every listener until it stops, with the branch's name", () => {
    const a = vi.fn();
    const b = vi.fn();
    const stopA = onHistoryChanged(a);
    const stopB = onHistoryChanged(b);
    announceHistoryChange("dev");
    stopA();
    announceHistoryChange("qa");
    stopB();
    announceHistoryChange("qa");
    expect(a.mock.calls).toEqual([["dev"]]);
    expect(b.mock.calls).toEqual([["dev"], ["qa"]]);
  });
});
