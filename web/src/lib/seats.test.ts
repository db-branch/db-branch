import { describe, expect, it } from "vitest";
import { seatsBanner, seatsLine } from "./seats";

describe("seatsLine", () => {
  it("shows people used against the limit, or unlimited", () => {
    expect(seatsLine({ enabled: true, used: 4, limit: 5, window_days: 30, over: false })).toBe("4 / 5");
    expect(seatsLine({ enabled: true, used: 12, limit: 0, window_days: 30, over: false })).toBe("12 / unlimited");
    expect(seatsLine(undefined)).toBe("");
  });
});

describe("seatsBanner", () => {
  const s = (used: number, limit: number) => ({ enabled: true, used, limit, window_days: 30, over: used > limit && limit > 0 });
  it("says nothing while there is room, with no limit, or with nothing counted", () => {
    expect(seatsBanner(s(4, 5))).toBeNull();
    expect(seatsBanner(s(40, 0))).toBeNull();
    expect(seatsBanner(undefined)).toBeNull();
  });
  it("warns that new people are refused when all seats are used", () => {
    expect(seatsBanner(s(5, 5))).toEqual({ kind: "full", used: 5, limit: 5, days: 30 });
  });
  it("warns when more people are counted than the licence allows", () => {
    expect(seatsBanner(s(7, 5))).toEqual({ kind: "over", used: 7, limit: 5, days: 30 });
  });
});
