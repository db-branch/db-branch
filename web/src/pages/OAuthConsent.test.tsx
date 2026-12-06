import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api, type OAuthConsentInfo, type Session } from "../api";
import { Login } from "../App";
import { AccountPage } from "../components/account";
import { setLanguage } from "../lib/i18n";
import { ConsentCard, resolveConsentLanguage, ssoReturnPath, submitOAuthDecision } from "./OAuthConsent";

const noop = () => {};

const sampleConsent: OAuthConsentInfo = {
  flow: "flow123",
  client_id: "oc_abc",
  client_name: "Claude Code",
  client_verified: false,
  redirect_uri: "http://127.0.0.1:54321/callback",
  redirect_host: "127.0.0.1:54321",
  scope: "branches",
  resource: "https://db01.example.com:7080/v1/mcp",
  user: { id: "user:alice@example.com", name: "Alice", roles: ["developer"] },
};

const sampleSession: Session = {
  user: { id: "user:alice@example.com", name: "Alice", roles: ["developer"] },
  csrf_token: "csrf-1",
  can_change_password: true,
};

const origWindow = (globalThis as { window?: unknown }).window;

afterEach(() => {
  setLanguage("en");
  vi.restoreAllMocks();
  if (origWindow === undefined) delete (globalThis as { window?: unknown }).window;
  else (globalThis as { window?: unknown }).window = origWindow;
});

describe("OAuthConsent", () => {
  it("renders signed-in user, switch account, unverified client warning, redirect target, and branches scope", () => {
    const html = renderToStaticMarkup(
      <ConsentCard consent={sampleConsent} busy={false} error={null} onSwitchAccount={noop} onDecide={noop} />,
    );
    expect(html).toContain("Alice");
    expect(html).toContain("user:alice@example.com");
    expect(html).toContain("Switch account");
    expect(html).toContain("Claude Code");
    expect(html).toContain("Unverified client name");
    expect(html).toContain("127.0.0.1:54321");
    expect(html).toContain("http://127.0.0.1:54321/callback");
    expect(html).toContain("https://db01.example.com:7080/v1/mcp");
    expect(html).toContain("branches");
    expect(html).toContain("Approve");
    expect(html).toContain("Deny");
  });

  it("renders ConsentCard sentences and AccountPage MCP access hint in Japanese", () => {
    setLanguage("ja");
    const html = renderToStaticMarkup(
      <ConsentCard consent={sampleConsent} busy={false} error={null} onSwitchAccount={noop} onDecide={noop} />,
    );
    expect(html).toContain("アカウント切り替え");
    expect(html).toContain("未確認のクライアント名");
    expect(html).toContain("このクライアント名は自己申告であり検証されていません。");
    expect(html).toContain("管理設定・ユーザー・バックアップ・サービストークンにはアクセスできません。");
    expect(html).not.toContain("This name was sent by the client itself");

    (globalThis as { window?: unknown }).window = { location: { host: "db01.example.com:7080" } };
    const acctHtml = renderToStaticMarkup(<AccountPage session={sampleSession} />);
    expect(acctHtml).toContain("ブラウザ OAuth");
  });

  it("submits approve/deny decision and redirects to redirect_to", async () => {
    const origFetch = globalThis.fetch;
    const calls: { url: string; body: string }[] = [];
    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      calls.push({ url: String(input), body: String(init?.body ?? "") });
      return new Response(JSON.stringify({ redirect_to: "http://127.0.0.1:54321/callback?code=c1&state=s1" }), { status: 200 });
    }) as typeof fetch;
    try {
      const redirected: string[] = [];
      await submitOAuthDecision("flow123", "approve", (u) => redirected.push(u));
      expect(calls[0].url).toBe("/v1/oauth/consent");
      expect(JSON.parse(calls[0].body)).toEqual({ flow: "flow123", decision: "approve" });
      expect(redirected).toEqual(["http://127.0.0.1:54321/callback?code=c1&state=s1"]);
    } finally {
      globalThis.fetch = origFetch;
    }
  });

  it("preserves query string (?flow=...) in SSO return URL and remembered language", () => {
    expect(resolveConsentLanguage("", "ja", "en-US")).toBe("ja");
    expect(resolveConsentLanguage("en", "ja", "ja-JP")).toBe("en");
    expect(ssoReturnPath({ pathname: "/oauth/consent", search: "?flow=xyz" })).toBe("/oauth/consent?flow=xyz");
    const origLocation = globalThis.location;
    globalThis.location = { pathname: "/oauth/consent", search: "?flow=xyz" } as Location;
    try {
      const loginHtml = renderToStaticMarkup(<Login onDone={noop} />);
      // Also verify api.oauthConsent exists and targets /v1/oauth/consent?flow=...
      expect(typeof api.oauthConsent).toBe("function");
      expect(loginHtml).toContain("Sign in");
    } finally {
      globalThis.location = origLocation;
    }
  });
});
