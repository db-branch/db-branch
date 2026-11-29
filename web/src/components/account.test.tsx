import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it } from "vitest";
import { api, type Session } from "../api";
import { setLanguage } from "../lib/i18n";
import { AccountMenu } from "./account";

const noop = () => {};

const adminSession: Session = {
  user: { id: "admin", name: "admin", roles: ["admin"] },
  csrf_token: "csrf",
};

const maintainerSession: Session = {
  user: { id: "u-maint", name: "maint", roles: ["maintainer"] },
  csrf_token: "csrf",
  can: { "base.create": true, "branch.read": true, "branch.create": false },
};

const developerSession: Session = {
  user: { id: "u-dev", name: "dev", roles: ["developer"] },
  csrf_token: "csrf",
  can: { "base.create": false, "branch.read": true, "branch.create": true },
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

describe("AccountMenu Take the tour", () => {
  it("renders Take the tour below Account settings on both admin and user consoles when onStartTour is given", async () => {
    await setSession(adminSession);
    const adminHtml = renderToStaticMarkup(
      <AccountMenu session={adminSession} where="admin" onStartTour={noop} onSignOut={noop} defaultOpen />,
    );
    expect(adminHtml).toContain("Take the tour");
    expect(adminHtml.indexOf("Account settings")).toBeLessThan(adminHtml.indexOf("Take the tour"));
    expect(adminHtml.indexOf("Take the tour")).toBeLessThan(adminHtml.indexOf("User page"));

    const userHtml = renderToStaticMarkup(
      <AccountMenu session={adminSession} where="user" onStartTour={noop} onSignOut={noop} defaultOpen />,
    );
    expect(userHtml).toContain("Take the tour");
    expect(userHtml.indexOf("Account settings")).toBeLessThan(userHtml.indexOf("Take the tour"));
    expect(userHtml.indexOf("Take the tour")).toBeLessThan(userHtml.indexOf("Admin console"));
  });

  it("renders ツアーを開始 in Japanese", async () => {
    setLanguage("ja");
    await setSession(developerSession);
    const html = renderToStaticMarkup(
      <AccountMenu session={developerSession} where="user" onStartTour={noop} onSignOut={noop} defaultOpen />,
    );
    expect(html).toContain("ツアーを開始");
    expect(html).not.toContain("Take the tour");
  });

  it("omits Take the tour when onStartTour is not provided (e.g. non-admin maintainer on admin console)", async () => {
    await setSession(maintainerSession);
    const html = renderToStaticMarkup(
      <AccountMenu session={maintainerSession} where="admin" onSignOut={noop} defaultOpen />,
    );
    expect(html).not.toContain("Take the tour");
    expect(html).toContain("Account settings");
    expect(html).toContain("User page");
  });

  it("shows Take the tour on user console for developer and maintainer when onStartTour is given", async () => {
    await setSession(developerSession);
    const devHtml = renderToStaticMarkup(
      <AccountMenu session={developerSession} where="user" onStartTour={noop} onSignOut={noop} defaultOpen />,
    );
    expect(devHtml).toContain("Take the tour");
    expect(devHtml).not.toContain("Admin console");

    await setSession(maintainerSession);
    const maintHtml = renderToStaticMarkup(
      <AccountMenu session={maintainerSession} where="user" onStartTour={noop} onSignOut={noop} defaultOpen />,
    );
    expect(maintHtml).toContain("Take the tour");
    expect(maintHtml).toContain("Manage bases and users");
  });
});
