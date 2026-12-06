import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it } from "vitest";
import type { ModuleState } from "../api";
import { formatDate } from "../lib/format";
import { setLanguage } from "../lib/i18n";
import { ForgetModuleDialog, isBetaModule, LicenseCard, moduleCovered, ModuleRow, visibleModuleNames } from "./Modules";

afterEach(() => {
  setLanguage("en");
});

const noop = () => {};

const mod = (over: Partial<ModuleState> = {}): ModuleState => ({
  name: "audit",
  version: "0.2.0",
  wanted: false,
  nodes: [{ node: "node1", loaded: "", current: false }],
  requires_license: false,
  ...over,
});

describe("ModuleRow", () => {
  it("削除済みのモジュール行にだけ Forget ボタンを Enable と並べて表示する", () => {
    const removed = renderToStaticMarkup(
      <ModuleRow name="audit" description="Audit trail" state={mod({ wanted: false })} licensed={false} onEnable={noop} onDisable={noop} onForget={noop} />,
    );
    expect(removed).toContain(">Enable</button>");
    expect(removed).toContain(">Forget</button>");

    const enabled = renderToStaticMarkup(
      <ModuleRow name="audit" description="Audit trail" state={mod({ wanted: true })} licensed={false} onEnable={noop} onDisable={noop} onForget={noop} />,
    );
    expect(enabled).toContain(">Disable</button>");
    expect(enabled).not.toContain(">Forget</button>");

    const unrecorded = renderToStaticMarkup(
      <ModuleRow name="audit" description="Audit trail" state={undefined} licensed={false} onEnable={noop} onDisable={noop} onForget={noop} />,
    );
    expect(unrecorded).toContain(">Enable</button>");
    expect(unrecorded).not.toContain(">Forget</button>");
  });
});

describe("ModuleRow の Paid バッジ", () => {
  const render = (state: ModuleState | undefined, over: { licensed?: boolean; free?: boolean; licenseAll?: boolean } = {}) =>
    renderToStaticMarkup(
      <ModuleRow name="m" state={state} licensed={over.licensed ?? false} free={over.free ?? false} licenseAll={over.licenseAll} onEnable={noop} onDisable={noop} />,
    );

  it("ライセンスが全モジュールを含んでいても、有償でないモジュールには Paid バッジを付けない", () => {
    const html = render(mod({ wanted: true, requires_license: false }), { licensed: true, licenseAll: true });
    expect(html).not.toContain("paid-badge");
  });

  it("ライセンスが全モジュールを含んでいても、削除済みで有償でない記録には Paid バッジを付けない", () => {
    const html = render(mod({ wanted: false, requires_license: false }), { licensed: true, licenseAll: true });
    expect(html).not.toContain("paid-badge");
  });

  it("有償のモジュールには、ライセンスが全モジュールを含んでいても Paid · licensed を付ける", () => {
    const html = render(mod({ wanted: true, requires_license: true }), { licensed: true, licenseAll: true });
    expect(html).toContain("Paid · licensed");
  });

  it("ライセンスがモジュール名を列挙しているときは、まだ入れていないモジュールにも Paid · licensed を付ける", () => {
    const html = render(undefined, { licensed: true, licenseAll: false });
    expect(html).toContain("Paid · licensed");
  });

  it("Free の間は、有償と分かっているモジュールにだけ Paid · free を付ける", () => {
    const row = (state: ModuleState) => renderToStaticMarkup(<ModuleRow name="m" state={state} licensed={true} free={true} licenseAll={true} onEnable={noop} onDisable={noop} />);
    expect(row(mod({ wanted: true, requires_license: true }))).toContain("Paid · free");
    expect(row(mod({ wanted: true, requires_license: false }))).not.toContain("paid-badge");
  });

  it("renders American spelling license (not licence) in user-facing labels", () => {
    const h = renderToStaticMarkup(<ModuleRow name="audit" description="Audit" state={mod({ wanted: true, requires_license: true })} licensed={false} onEnable={noop} onDisable={noop} />);
    expect(h).toContain("license");
    expect(h.toLowerCase()).not.toContain("licence");
  });
});

describe("ForgetModuleDialog", () => {
  it("モジュール名と確認メッセージと操作ボタンを表示する", () => {
    const html = renderToStaticMarkup(<ForgetModuleDialog name="audit" onCancel={noop} onConfirm={noop} />);
    expect(html).toContain("Forget audit?");
    expect(html).toContain("Remove the cluster record of this module so it is no longer listed.");
    expect(html).toContain(">Cancel</button>");
    expect(html).toContain(">Forget</button>");
  });
});

describe("visibleModuleNames", () => {
  it("API が返した available と記録済みの items（有効・削除済み）を合わせて昇順で返す", () => {
    const names = visibleModuleNames({
      available: {
        audit: "Audit trail",
        auth: "Auth",
        history: "History",
        proxysql: "ProxySQL",
      },
      items: [
        mod({ name: "diff", wanted: true }),
        mod({ name: "masking", wanted: false }),
        mod({ name: "audit", wanted: true }),
      ],
    });
    expect(names).toEqual(["audit", "auth", "diff", "history", "masking", "proxysql"]);
  });
});

describe("LicenseCard", () => {
  it("キーがなければ Free として auth/fsx/history が 5 人まで使え audit は Business 専用と説明する（試用の期限はない）", () => {
    const html = renderToStaticMarkup(<LicenseCard current={{ configured: false }} paid={["audit", "auth", "history"]} onApplied={noop} />);
    expect(html).toContain("Paid modules except audit (auth, history) work without a key for up to 5 people.");
    expect(html).toContain("No license key. auth, history work for up to 5 people (audit requires Business).");
    expect(html).not.toContain("Every paid module works");
    expect(html).not.toContain("30-day");
  });
  it("Free の報告と人数 n / 上限 m を出し、超えていれば警告にする", () => {
    const report = { license: { id: "free", customer: "", modules: ["*"], max_nodes: 0, expires: "9999-12-31T00:00:00Z", grace_days: 0, plan: "free" }, state: "valid" as const, free: true, all: true, modules: [], unavailable: [], enabled: [] };
    const ok = renderToStaticMarkup(<LicenseCard current={{ configured: false, report, seats: { enabled: true, used: 3, limit: 5, window_days: 30, over: false } }} paid={[]} onApplied={noop} />);
    expect(ok).toContain("auth, fsx, history work without a key for up to 5 people.");
    expect(ok).toContain("People 3 / 5");
    expect(ok).not.toContain('class="warn" title');
    const over = renderToStaticMarkup(<LicenseCard current={{ configured: false, report, seats: { enabled: true, used: 7, limit: 5, window_days: 30, over: true } }} paid={[]} onApplied={noop} />);
    expect(over).toContain("People 7 / 5");
    expect(over).toContain('class="warn"');
  });
  it("audit は Free や Team では covered=false、Business でのみ covered=true になる", () => {
    const mk = (plan: string, free = false) => ({
      license: { id: "L", customer: "Acme", modules: ["*"], max_nodes: 0, expires: "2027-12-01T00:00:00Z", grace_days: 14, plan },
      state: "valid" as const,
      free,
      all: true,
      modules: [],
      unavailable: [],
      enabled: [],
    });
    expect(moduleCovered(mk("free", true), "audit")).toBe(false);
    expect(moduleCovered(mk("free", true), "auth")).toBe(true);
    expect(moduleCovered(mk("team"), "audit")).toBe(false);
    expect(moduleCovered(mk("team"), "history")).toBe(true);
    expect(moduleCovered(mk("business"), "audit")).toBe(true);
  });
  it("上限のないキーでは unlimited と出す", () => {
    const report = { license: { id: "L", customer: "Acme", modules: ["*"], max_nodes: 0, expires: "2027-12-01T00:00:00Z", grace_days: 14, plan: "business" }, state: "valid" as const, all: true, modules: [], unavailable: [], enabled: [] };
    const html = renderToStaticMarkup(<LicenseCard current={{ configured: true, report, seats: { enabled: true, used: 42, limit: 0, window_days: 30, over: false } }} paid={[]} onApplied={noop} />);
    expect(html).toContain("People 42 / unlimited");
    expect(html).toContain("Business · unlimited people");
    expect(html).not.toMatch(/up to \d+ nodes/);
  });

  it("Free(9999年)・valid・残り30日以内・grace・expiredの5状態の有効期限と案内を表示する", () => {
    const now = Date.parse("2026-12-06T00:00:00Z");

    // 1. Free (9999-12-31)
    const freeReport = { license: { id: "free", customer: "", modules: ["*"], max_nodes: 0, expires: "9999-12-31T00:00:00Z", grace_days: 0, plan: "free" }, state: "valid" as const, free: true, all: true, modules: [], unavailable: [], enabled: [] };
    const freeHtml = renderToStaticMarkup(<LicenseCard current={{ configured: false, report: freeReport }} paid={[]} now={now} onApplied={noop} />);
    expect(freeHtml).toContain("Expires: No expiry");

    // 2. Valid (> 30 days left)
    const validReport = { license: { id: "L1", customer: "Acme", modules: ["*"], max_nodes: 0, expires: "2027-06-01T00:00:00Z", grace_days: 14, plan: "team" }, state: "valid" as const, all: true, modules: [], unavailable: [], enabled: [] };
    const validHtml = renderToStaticMarkup(<LicenseCard current={{ configured: true, report: validReport }} paid={[]} now={now} onApplied={noop} />);
    expect(validHtml).toContain(`Expires: ${formatDate("2027-06-01T00:00:00Z")} (177 days left)`);
    expect(validHtml).not.toContain("chip-soon");

    // 3. Valid (<= 30 days left)
    const soonReport = { license: { id: "L2", customer: "Acme", modules: ["*"], max_nodes: 0, expires: "2026-12-20T00:00:00Z", grace_days: 14, plan: "team" }, state: "valid" as const, all: true, modules: [], unavailable: [], enabled: [] };
    const soonHtml = renderToStaticMarkup(<LicenseCard current={{ configured: true, report: soonReport }} paid={[]} now={now} onApplied={noop} />);
    expect(soonHtml).toContain("chip-soon");
    expect(soonHtml).toContain("Expires soon");
    expect(soonHtml).toContain(`Expires: ${formatDate("2026-12-20T00:00:00Z")} (14 days left)`);

    // 4. Grace
    const graceReport = { license: { id: "L3", customer: "Acme", modules: ["*"], max_nodes: 0, expires: "2026-12-01T00:00:00Z", grace_days: 14, plan: "business" }, state: "grace" as const, all: true, modules: [], unavailable: [], enabled: [] };
    const graceHtml = renderToStaticMarkup(<LicenseCard current={{ configured: true, report: graceReport }} paid={[]} now={now} onApplied={noop} />);
    expect(graceHtml).toContain("state-badge warn");
    expect(graceHtml).toContain("Grace period");
    expect(graceHtml).toContain(formatDate("2026-12-15T00:00:00.000Z"));
    expect(graceHtml).toContain("9 days left");
    expect(graceHtml).toContain("databases do not stop");

    // 5. Expired (both direct state=expired and Free fallback with expired invalid reason)
    const expiredReport = { license: { id: "L4", customer: "Acme", modules: ["*"], max_nodes: 0, expires: "2026-11-01T00:00:00Z", grace_days: 14, plan: "team" }, state: "expired" as const, all: true, modules: [], unavailable: [], enabled: [] };
    const expiredHtml = renderToStaticMarkup(<LicenseCard current={{ configured: true, report: expiredReport }} paid={[]} now={now} onApplied={noop} />);
    expect(expiredHtml).toContain("chip-expired");
    expect(expiredHtml).toContain("Expired");
    expect(expiredHtml).toContain("databases do not stop");

    const fallbackExpired = { license: { id: "free", customer: "", modules: ["*"], max_nodes: 0, expires: "9999-12-31T00:00:00Z", grace_days: 0, plan: "free" }, state: "valid" as const, free: true, invalid: "licence L4 expired on 2026-11-01", all: true, modules: [], unavailable: [], enabled: [] };
    const fallbackHtml = renderToStaticMarkup(<LicenseCard current={{ configured: true, report: fallbackExpired }} paid={[]} now={now} onApplied={noop} />);
    expect(fallbackHtml).toContain("chip-expired");
    expect(fallbackHtml).toContain(formatDate("2026-11-01"));
    expect(fallbackHtml).toContain("databases do not stop");

    // Subscription with auto-renew off still shows renewal hint when expiring soon
    const manualSubHtml = renderToStaticMarkup(
      <LicenseCard current={{ configured: true, report: { ...soonReport, license: { ...soonReport.license, subscription: "sub_1" } }, renewal: { enabled: false } }} paid={[]} now={now} onApplied={noop} />,
    );
    expect(manualSubHtml).toContain("Obtain a renewed key");

    // Japanese labels
    setLanguage("ja");
    const jaSoon = renderToStaticMarkup(<LicenseCard current={{ configured: true, report: soonReport }} paid={[]} now={now} onApplied={noop} />);
    expect(jaSoon).toContain("まもなく期限切れ");
    expect(jaSoon).toContain("残り 14 日");
    const jaGrace = renderToStaticMarkup(<LicenseCard current={{ configured: true, report: graceReport }} paid={[]} now={now} onApplied={noop} />);
    expect(jaGrace).toContain("猶予期間");
    expect(jaGrace).toContain("データベースは止まりません");
    const jaExpired = renderToStaticMarkup(<LicenseCard current={{ configured: true, report: expiredReport }} paid={[]} now={now} onApplied={noop} />);
    expect(jaExpired).toContain("期限切れ：");
    expect(jaExpired).toContain("データベースは止まりません");
    const jaFallbackExpired = renderToStaticMarkup(<LicenseCard current={{ configured: true, report: fallbackExpired }} paid={[]} now={now} onApplied={noop} />);
    expect(jaFallbackExpired).toContain("期限切れ：2026/11/01");
    expect(jaFallbackExpired).toContain("データベースは止まりません");
    const jaFree = renderToStaticMarkup(<LicenseCard current={{ configured: false, report: freeReport }} paid={[]} now={now} onApplied={noop} />);
    expect(jaFree).toContain("有効期限：期限なし");
  });
});

describe("ModuleRow の提供終了", () => {
  it("提供終了のモジュールには バッジを付け、導入済みなら Disable だけ、削除済みなら Enable を出さない", () => {
    const on = renderToStaticMarkup(<ModuleRow name="masking" state={mod({ name: "masking", discontinued: true, wanted: true })} licensed={false} onEnable={noop} onDisable={noop} />);
    expect(on).toContain(">Discontinued</span>");
    expect(on).toContain(">Disable</button>");
    expect(on).not.toContain("Beta");
    const removed = renderToStaticMarkup(<ModuleRow name="masking" beta={true} state={mod({ name: "masking", discontinued: true, wanted: false })} licensed={false} onEnable={noop} onDisable={noop} />);
    expect(removed).toContain(">Discontinued</span>");
    expect(removed).not.toContain(">Enable</button>");
    expect(removed).not.toContain(">Beta</span>");
    setLanguage("ja");
    const ja = renderToStaticMarkup(<ModuleRow name="masking" state={mod({ name: "masking", discontinued: true, wanted: true })} licensed={false} onEnable={noop} onDisable={noop} />);
    expect(ja).toContain(">提供終了</span>");
    setLanguage("en");
  });
});

describe("ModuleRow の Beta バッジ", () => {
  it("beta=true のとき英語で Beta、日本語で ベータ のバッジを表示し、false では表示しない", () => {
    const off = renderToStaticMarkup(<ModuleRow name="audit" state={mod({ wanted: true })} licensed={false} onEnable={noop} onDisable={noop} />);
    expect(off).not.toContain("beta-badge");
    expect(off).not.toContain(">Beta<");

    const en = renderToStaticMarkup(<ModuleRow name="diff" beta={true} state={mod({ name: "diff", beta: true, wanted: false })} licensed={false} onEnable={noop} onDisable={noop} />);
    expect(en).toContain("beta-badge");
    expect(en).toContain(">Beta</span>");

    setLanguage("ja");
    const ja = renderToStaticMarkup(<ModuleRow name="diff" beta={true} state={undefined} licensed={false} onEnable={noop} onDisable={noop} />);
    expect(ja).toContain(">ベータ</span>");
  });

  it("isBetaModule は state.beta と beta_available の両方から判定する", () => {
    expect(isBetaModule("diff", undefined, ["diff"])).toBe(true);
    expect(isBetaModule("diff", mod({ name: "diff", beta: true }), undefined)).toBe(true);
    expect(isBetaModule("audit", mod({ name: "audit" }), ["diff"])).toBe(false);
    expect(isBetaModule("audit", undefined, ["diff"])).toBe(false);
  });
});
