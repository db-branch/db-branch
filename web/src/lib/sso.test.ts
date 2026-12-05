import { describe, expect, it } from "vitest";
import { finishSignOut, rememberSSO, signedInWithSSO, SSO_LOGOUT_URL } from "./sso";

const memory = () => {
  const m = new Map<string, string>();
  return { getItem: (k: string) => m.get(k) ?? null, setItem: (k: string, v: string) => void m.set(k, v), removeItem: (k: string) => void m.delete(k) };
};

describe("signed in with SSO", () => {
  it("remembers an SSO sign-in and forgets it after a password sign-in", () => {
    const s = memory();
    expect(signedInWithSSO(s)).toBe(false);
    rememberSSO(true, s);
    expect(signedInWithSSO(s)).toBe(true);
    rememberSSO(false, s);
    expect(signedInWithSSO(s)).toBe(false);
  });
  it("works without storage", () => {
    expect(signedInWithSSO(undefined)).toBe(false);
    rememberSSO(true, undefined);
    const broken = {
      getItem: () => {
        throw new Error("blocked");
      },
      setItem: () => {
        throw new Error("blocked");
      },
      removeItem: () => {
        throw new Error("blocked");
      },
    };
    expect(signedInWithSSO(broken)).toBe(false);
    expect(() => rememberSSO(true, broken)).not.toThrow();
  });
});

describe("finishSignOut", () => {
  it("sends an SSO user to the provider's sign-out, once", () => {
    const s = memory();
    rememberSSO(true, s);
    const go: string[] = [];
    let done = 0;
    finishSignOut(() => done++, (u) => go.push(u), s);
    expect(go).toEqual([SSO_LOGOUT_URL]);
    expect(done).toBe(0);
    expect(signedInWithSSO(s)).toBe(false);
    finishSignOut(() => done++, (u) => go.push(u), s);
    expect(go).toHaveLength(1);
    expect(done).toBe(1);
  });
  it("leaves a password user as before", () => {
    const go: string[] = [];
    let done = 0;
    finishSignOut(() => done++, (u) => go.push(u), memory());
    expect(go).toEqual([]);
    expect(done).toBe(1);
  });
  it("points at the module's logout, which returns to the site root", () => {
    expect(SSO_LOGOUT_URL).toBe("/v1/ext/auth/sso/logout");
  });
});
