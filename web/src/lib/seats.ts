// People who use the paid modules: those who signed in during the last
// window_days days, against what the licence allows (GET /v1/license, "seats").

export type Seats = { enabled?: boolean; used: number; limit: number; window_days: number; over: boolean };

/** seatsLine is "n / m" ("n / unlimited" without a limit); "" when nobody is counted. */
export function seatsLine(s?: Seats): string {
  if (!s) return "";
  return `${s.used} / ${s.limit > 0 ? s.limit : "unlimited"}`;
}

export type SeatsBannerState = { kind: "full" | "over"; used: number; limit: number; days: number };

/** seatsBanner decides whether to warn: null while there is room or no limit. */
export function seatsBanner(s?: Seats): SeatsBannerState | null {
  if (!s || s.limit <= 0 || s.used < s.limit) return null;
  return { kind: s.used > s.limit ? "over" : "full", used: s.used, limit: s.limit, days: s.window_days };
}
