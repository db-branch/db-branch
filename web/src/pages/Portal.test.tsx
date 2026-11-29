import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it } from "vitest";
import { api, type Session } from "../api";
import { AccountMenu } from "../components/account";
import { setLanguage } from "../lib/i18n";
import { canStartUserTour, showsTour } from "../lib/tour";
import { portalCreateState, portalTourPermissions } from "./Portal";

const noop = () => {};

const devSession: Session = {
  user: { id: "u-dev", name: "dev", roles: ["developer"] },
  csrf_token: "csrf",
  can: { "branch.read": true, "branch.create": true, "base.create": false },
};

const viewerSession: Session = {
  user: { id: "u-view", name: "viewer", roles: ["viewer"] },
  csrf_token: "csrf",
  can: { "branch.read": true, "branch.create": false, "base.create": false },
};

const adminSession: Session = {
  user: { id: "admin", name: "admin", roles: ["admin"] },
  csrf_token: "csrf",
};

async function setSession(s: Session | null) {
  const origFetch = globalThis.fetch;
  globalThis.fetch = (async () =>
    s ? new Response(JSON.stringify(s), { status: 200 }) : new Response("{}", { status: 401 })) as typeof fetch;
  try {
    await api.session().catch(() => {});
  } finally {
    globalThis.fetch = origFetch;
  }
}

afterEach(async () => {
  setLanguage("en");
  await setSession(null);
});

describe("Portal ツアー表示条件と作成権限", () => {
  it("一般ユーザーは初回自動表示の対象かつメニューから開始可能、admin は自動表示なしだがメニューから開始可能", () => {
    expect(showsTour(devSession)).toBe(true);
    expect(canStartUserTour(devSession)).toBe(true);

    expect(showsTour(viewerSession)).toBe(true);
    expect(canStartUserTour(viewerSession)).toBe(true);

    expect(showsTour(adminSession)).toBe(false);
    expect(canStartUserTour(adminSession)).toBe(true);

    const scopeFull: Session = { ...adminSession, user: { ...adminSession.user, roles: ["scope:full"] } };
    expect(showsTour(scopeFull)).toBe(false);
    expect(canStartUserTour(scopeFull)).toBe(true);
  });

  it("Base 無し・権限無し・作成可能の状態を正しく判定する", () => {
    expect(portalCreateState(devSession, undefined)).toBe("loading");
    expect(portalCreateState(devSession, 0)).toBe("no-base");
    expect(portalCreateState(devSession, 2)).toBe("ready");
    expect(portalCreateState(viewerSession, 2)).toBe("no-create");
    expect(portalCreateState(viewerSession, 0)).toBe("no-create");
    expect(portalCreateState(null, 0)).toBe("no-base");
    expect(portalCreateState(null, 1)).toBe("ready");
  });

  it("部分的な can マップでも checkpoint / reset / connect / extend 権限を誤って true にしない", () => {
    expect(
      portalTourPermissions({
        "branch.create": true,
        "branch.connect": false,
        "branch.extend": false,
        "branch.checkpoint": false,
        "branch.restore": true,
        "branch.reset": false,
      }),
    ).toEqual({
      canCreate: true,
      canConnect: false,
      canExtend: false,
      canCheckpoint: false,
      canReset: false,
    });

    expect(portalTourPermissions(undefined)).toEqual({
      canCreate: true,
      canConnect: true,
      canExtend: true,
      canCheckpoint: true,
      canReset: true,
    });
  });

  it("admin でもユーザー画面の AccountMenu にはツアー開始項目が出る", async () => {
    await setSession(adminSession);
    const html = renderToStaticMarkup(
      <AccountMenu
        session={adminSession}
        where="user"
        onStartTour={canStartUserTour(adminSession) ? noop : undefined}
        onSignOut={noop}
        defaultOpen
      />,
    );
    expect(html).toContain("Take the tour");
  });
});
