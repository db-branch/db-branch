import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { QuotaBanner } from "./quotabanner";

describe("QuotaBanner", () => {
  it("renders nothing when warnings are empty", () => {
    expect(renderToStaticMarkup(<QuotaBanner warnings={[]} />)).toBe("");
  });

  it("renders warning notice at 80% threshold", () => {
    const html = renderToStaticMarkup(
      <QuotaBanner
        warnings={[{ scope: "user", subject: "user:alice@example.com", status: "warning", used_bytes: 8 << 30, limit_bytes: 10 << 30, usage_percent: 80 }]}
        onGo={() => {}}
      />,
    );
    expect(html).toContain("notice-bar");
    expect(html).not.toContain("notice-bar-bad");
    expect(html).toContain("Disk quota warning");
    expect(html).toContain("Inspect usage");
  });

  it("renders bad notice when exceeded", () => {
    const html = renderToStaticMarkup(
      <QuotaBanner
        warnings={[{ scope: "team", subject: "payments", status: "exceeded", used_bytes: 20 << 30, limit_bytes: 20 << 30, usage_percent: 100 }]}
      />,
    );
    expect(html).toContain("notice-bar-bad");
    expect(html).toContain("Disk quota exceeded");
  });
});
