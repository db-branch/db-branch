import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { AuthFallbackBanner } from "./authfallback";

describe("AuthFallbackBanner", () => {
  it("says the auth module is stopped, that the built-in sign-in is in use, and links to the licence", () => {
    const h = renderToStaticMarkup(<AuthFallbackBanner state={{ reason: "licence" }} onGo={() => {}} />);
    expect(h).toContain("The auth module is stopped because the licence is not valid. You are signed in with the built-in login.");
    expect(h).toMatch(/<a[^>]*href="\/admin\/modules"[^>]*>Open the licence</);
    expect(h).toContain('role="status"');
  });
  it("shows the module's own words when it stopped for another reason", () => {
    const h = renderToStaticMarkup(<AuthFallbackBanner state={{ reason: "module", problem: "users cannot sign in: expired" }} onGo={() => {}} />);
    expect(h).toContain("users cannot sign in: expired");
    expect(h).toContain("built-in login");
  });
  it("tells that an invalid key is not in force, why, and that Free applies", () => {
    const h = renderToStaticMarkup(<AuthFallbackBanner state={{ reason: "free", why: "bad signature" }} onGo={() => {}} />);
    expect(h).toContain("The saved licence key is not valid, so db-branch runs as Free (up to 5 people): bad signature");
    expect(h).toMatch(/<a[^>]*href="\/admin\/modules"[^>]*>Open the licence</);
  });
  it("shows nothing without a state", () => {
    expect(renderToStaticMarkup(<AuthFallbackBanner state={null} onGo={() => {}} />)).toBe("");
  });
});
