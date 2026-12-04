import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it } from "vitest";
import type { ModuleState } from "../api";
import { setLanguage } from "../lib/i18n";
import { ForgetModuleDialog, isBetaModule, LicenseCard, ModuleRow, visibleModuleNames } from "./Modules";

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
      <ModuleRow name="audit" description="Audit trail" state={mod({ wanted: false })} licensed={false} trial={false} onEnable={noop} onDisable={noop} onForget={noop} />,
    );
    expect(removed).toContain(">Enable</button>");
    expect(removed).toContain(">Forget</button>");

    const enabled = renderToStaticMarkup(
      <ModuleRow name="audit" description="Audit trail" state={mod({ wanted: true })} licensed={false} trial={false} onEnable={noop} onDisable={noop} onForget={noop} />,
    );
    expect(enabled).toContain(">Disable</button>");
    expect(enabled).not.toContain(">Forget</button>");

    const unrecorded = renderToStaticMarkup(
      <ModuleRow name="audit" description="Audit trail" state={undefined} licensed={false} trial={false} onEnable={noop} onDisable={noop} onForget={noop} />,
    );
    expect(unrecorded).toContain(">Enable</button>");
    expect(unrecorded).not.toContain(">Forget</button>");
  });
});

describe("ModuleRow の Paid バッジ", () => {
  const render = (state: ModuleState | undefined, over: { licensed?: boolean; trial?: boolean; licenseAll?: boolean } = {}) =>
    renderToStaticMarkup(
      <ModuleRow name="m" state={state} licensed={over.licensed ?? false} trial={over.trial ?? false} licenseAll={over.licenseAll} onEnable={noop} onDisable={noop} />,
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

  it("試用中は、有償と分かっているモジュールにだけ Paid · trial を付ける", () => {
    expect(render(mod({ wanted: true, requires_license: true }), { licensed: true, trial: true, licenseAll: true })).toContain("Paid · trial");
    expect(render(mod({ wanted: true, requires_license: false }), { licensed: true, trial: true, licenseAll: true })).not.toContain("paid-badge");
  });

  it("renders American spelling license (not licence) in user-facing labels", () => {
    const h = renderToStaticMarkup(<ModuleRow name="audit" description="Audit" state={mod({ wanted: true, requires_license: true })} licensed={false} trial={false} onEnable={noop} onDisable={noop} />);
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
  it("有償モジュールの試用説明文を従来のまま表示する", () => {
    const html = renderToStaticMarkup(<LicenseCard current={{ configured: false }} paid={["audit", "auth", "history"]} onApplied={noop} />);
    expect(html).toContain("Paid modules (audit, auth, history) work for 30 days without a key, then only with a license key that covers them. Free modules need none.");
    expect(html).toContain("No license key. The 30-day trial begins when the first paid module is enabled.");
  });
});

describe("ModuleRow の提供終了", () => {
  it("提供終了のモジュールには バッジを付け、導入済みなら Disable だけ、削除済みなら Enable を出さない", () => {
    const on = renderToStaticMarkup(<ModuleRow name="masking" state={mod({ name: "masking", discontinued: true, wanted: true })} licensed={false} trial={false} onEnable={noop} onDisable={noop} />);
    expect(on).toContain(">Discontinued</span>");
    expect(on).toContain(">Disable</button>");
    expect(on).not.toContain("Beta");
    const removed = renderToStaticMarkup(<ModuleRow name="masking" beta={true} state={mod({ name: "masking", discontinued: true, wanted: false })} licensed={false} trial={false} onEnable={noop} onDisable={noop} />);
    expect(removed).toContain(">Discontinued</span>");
    expect(removed).not.toContain(">Enable</button>");
    expect(removed).not.toContain(">Beta</span>");
    setLanguage("ja");
    const ja = renderToStaticMarkup(<ModuleRow name="masking" state={mod({ name: "masking", discontinued: true, wanted: true })} licensed={false} trial={false} onEnable={noop} onDisable={noop} />);
    expect(ja).toContain(">提供終了</span>");
    setLanguage("en");
  });
});

describe("ModuleRow の Beta バッジ", () => {
  it("beta=true のとき英語で Beta、日本語で ベータ のバッジを表示し、false では表示しない", () => {
    const off = renderToStaticMarkup(<ModuleRow name="audit" state={mod({ wanted: true })} licensed={false} trial={false} onEnable={noop} onDisable={noop} />);
    expect(off).not.toContain("beta-badge");
    expect(off).not.toContain(">Beta<");

    const en = renderToStaticMarkup(<ModuleRow name="diff" beta={true} state={mod({ name: "diff", beta: true, wanted: false })} licensed={false} trial={false} onEnable={noop} onDisable={noop} />);
    expect(en).toContain("beta-badge");
    expect(en).toContain(">Beta</span>");

    setLanguage("ja");
    const ja = renderToStaticMarkup(<ModuleRow name="diff" beta={true} state={undefined} licensed={false} trial={false} onEnable={noop} onDisable={noop} />);
    expect(ja).toContain(">ベータ</span>");
  });

  it("isBetaModule は state.beta と beta_available の両方から判定する", () => {
    expect(isBetaModule("diff", undefined, ["diff"])).toBe(true);
    expect(isBetaModule("diff", mod({ name: "diff", beta: true }), undefined)).toBe(true);
    expect(isBetaModule("audit", mod({ name: "audit" }), ["diff"])).toBe(false);
    expect(isBetaModule("audit", undefined, ["diff"])).toBe(false);
  });
});
