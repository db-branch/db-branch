import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it } from "vitest";
import { setLanguage } from "../lib/i18n";
import { LicenseExpiryBanner } from "./licensebanner";

afterEach(() => {
  setLanguage("en");
});

describe("LicenseExpiryBanner", () => {
  it("状態がなければ何も表示しない", () => {
    expect(renderToStaticMarkup(<LicenseExpiryBanner state={null} onGo={() => {}} />)).toBe("");
  });

  it("残り30日以内のとき警告バナーとLicenseへのリンクを表示する", () => {
    const html = renderToStaticMarkup(
      <LicenseExpiryBanner state={{ kind: "soon", expires: "2026-12-20T00:00:00Z", daysLeft: 14, subscribed: false, autoRenew: false }} onGo={() => {}} />,
    );
    expect(html).toContain("notice-bar");
    expect(html).toContain("License expires soon");
    expect(html).toContain("14 days left");
    expect(html).toMatch(/<a[^>]*href="\/admin\/modules#license"[^>]*>Open the license</);

    setLanguage("ja");
    const ja = renderToStaticMarkup(
      <LicenseExpiryBanner state={{ kind: "soon", expires: "2026-12-20T00:00:00Z", daysLeft: 14, subscribed: true, autoRenew: true }} onGo={() => {}} />,
    );
    expect(ja).toContain("ライセンスの期限が近づいています");
    expect(ja).toContain("残り 14 日");
  });

  it("graceのとき猶予期間と止まる範囲を表示する", () => {
    const html = renderToStaticMarkup(
      <LicenseExpiryBanner state={{ kind: "grace", expires: "2026-12-01T00:00:00Z", graceUntil: "2026-12-15T00:00:00Z", daysLeft: 9, subscribed: false, autoRenew: false }} onGo={() => {}} />,
    );
    expect(html).toContain("License expired (grace period)");
    expect(html).toContain("9 days left");
    expect(html).toContain("databases do not stop");

    setLanguage("ja");
    const ja = renderToStaticMarkup(
      <LicenseExpiryBanner state={{ kind: "grace", expires: "2026-12-01T00:00:00Z", graceUntil: "2026-12-15T00:00:00Z", daysLeft: 9, subscribed: false, autoRenew: false }} onGo={() => {}} />,
    );
    expect(ja).toContain("猶予期間");
    expect(ja).toContain("残り 9 日");
    expect(ja).toContain("データベースは止まりません");
  });

  it("expiredのとき期限切れと有償機能停止・DB継続を表示する", () => {
    const html = renderToStaticMarkup(
      <LicenseExpiryBanner state={{ kind: "expired", expires: "2026-11-15T00:00:00Z", subscribed: false, autoRenew: false }} onGo={() => {}} />,
    );
    expect(html).toContain("notice-bar-bad");
    expect(html).toContain("License expired");
    expect(html).toContain("databases do not stop");

    setLanguage("ja");
    const ja = renderToStaticMarkup(
      <LicenseExpiryBanner state={{ kind: "expired", expires: "2026-11-15T00:00:00Z", subscribed: false, autoRenew: false }} onGo={() => {}} />,
    );
    expect(ja).toContain("ライセンス期限切れ");
    expect(ja).toContain("データベースは止まりません");
  });
});
