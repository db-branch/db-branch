// Single sign-on's sign-out. A person who signed in with SSO is sent on to the
// provider's end_session (RP-initiated logout) after the console's own sign-out,
// so the provider's session ends too; the module adds id_token_hint, so the
// provider does not ask to confirm. A password user signs out as before.

/** The auth module's logout; it returns to the site root (the provider's post-logout URI). */
export const SSO_LOGOUT_URL = "/v1/ext/auth/sso/logout";

const KEY = "dbb.signed_in_with_sso";

type KV = Pick<Storage, "getItem" | "setItem" | "removeItem">;

function browserStore(): KV | undefined {
  try {
    return localStorage;
  } catch {
    return undefined; // private window, blocked storage, or no browser
  }
}

/** rememberSSO notes how the person signed in (the console keeps no such fact on the server). */
export function rememberSSO(on: boolean, store: KV | undefined = browserStore()): void {
  try {
    if (on) store?.setItem(KEY, "1");
    else store?.removeItem(KEY);
  } catch {
    // storage is only a convenience: without it sign-out is the console's own
  }
}

export function signedInWithSSO(store: KV | undefined = browserStore()): boolean {
  try {
    return store?.getItem(KEY) === "1";
  } catch {
    return false;
  }
}

/** finishSignOut runs after the console's sign-out: on to the provider for an SSO user, else done. */
export function finishSignOut(done: () => void, assign: (url: string) => void = (u) => location.assign(u), store: KV | undefined = browserStore()): void {
  if (signedInWithSSO(store)) {
    rememberSSO(false, store);
    assign(SSO_LOGOUT_URL);
    return;
  }
  done();
}
