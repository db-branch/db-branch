import { describe, expect, it } from "vitest";
import type { ModuleState } from "../api";
import { authFallback } from "./authfallback";

const auth = (over: Partial<ModuleState> = {}): ModuleState => ({
  name: "auth",
  version: "0.1.6",
  wanted: true,
  requires_license: true,
  nodes: [{ node: "n1", loaded: "0.1.6", current: true }],
  ...over,
});

describe("authFallback", () => {
  it("is off when the licence verifies and the auth module reports no problem", () => {
    expect(authFallback({ configured: true }, [auth()])).toBeNull();
  });
  it("is on when the saved licence does not verify while the auth module is wanted", () => {
    expect(authFallback({ configured: true, error: "bad signature" }, [auth()])).toEqual({ reason: "licence" });
  });
  it("is on when a node's auth module reports a problem", () => {
    const mods = [auth({ nodes: [{ node: "n1", loaded: "0.1.6", current: true, problem: "users cannot sign in: expired" }] })];
    expect(authFallback({ configured: true }, mods)).toEqual({ reason: "module", problem: "users cannot sign in: expired" });
  });
  it("says the key is not in force and the cluster runs as Free, with the reason, before anything else", () => {
    const lic = { configured: true, report: { invalid: "issuer certificate: invalid licence: bad signature" } };
    expect(authFallback(lic, [auth()])).toEqual({ reason: "free", why: "issuer certificate: invalid licence: bad signature" });
    expect(authFallback(lic, [])).toEqual({ reason: "free", why: "issuer certificate: invalid licence: bad signature" });
    expect(authFallback(lic, undefined)).toEqual({ reason: "free", why: "issuer certificate: invalid licence: bad signature" });
  });
  it("defers expired-key Free fallback to the license expiry banner when auth has no problem", () => {
    const lic = { configured: true, report: { invalid: "licence E1 expired on 2026-12-01" } };
    expect(authFallback(lic, [auth()])).toBeNull();
  });
  it("is off when the auth module is not part of the cluster", () => {
    expect(authFallback({ configured: true, error: "bad signature" }, [auth({ wanted: false })])).toBeNull();
    expect(authFallback({ configured: true, error: "bad signature" }, [])).toBeNull();
  });
  it("is off before the facts are known", () => {
    expect(authFallback(undefined, undefined)).toBeNull();
    expect(authFallback({ configured: false }, [auth()])).toBeNull();
  });
});
