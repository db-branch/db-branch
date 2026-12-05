import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { SeatsBanner } from "./seatsbanner";

describe("SeatsBanner", () => {
  it("shows people n / limit m, says nobody is locked out, and links to the licence", () => {
    const h = renderToStaticMarkup(<SeatsBanner state={{ kind: "over", used: 7, limit: 5, days: 30 }} onGo={() => {}} />);
    expect(h).toContain("People 7 / 5");
    expect(h).toContain("People who already signed in keep their access");
    expect(h).toMatch(/<a[^>]*href="\/admin\/modules#license"[^>]*>Open the licence</);
    expect(h).toContain('role="status"');
  });
  it("says a new person cannot be added when the seats are exactly used", () => {
    const h = renderToStaticMarkup(<SeatsBanner state={{ kind: "full", used: 5, limit: 5, days: 30 }} onGo={() => {}} />);
    expect(h).toContain("People 5 / 5");
    expect(h).toContain("A new person cannot be added");
  });
  it("shows nothing without a state", () => {
    expect(renderToStaticMarkup(<SeatsBanner state={null} onGo={() => {}} />)).toBe("");
  });
});
