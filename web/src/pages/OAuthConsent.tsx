import { useEffect, useState } from "react";
import { api, ApiError, OAuthConsentInfo, Session, ssoReturn } from "../api";
import { Login, Mark, ssoReturnPath } from "../App";
import { Avatar, LanguagePicker } from "../components/account";
import { ErrorLine } from "../components/ui";
import { chooseLanguage, remembered as rememberedLanguage, setLanguage, t } from "../lib/i18n";

export { ssoReturnPath };

export function resolveConsentLanguage(sessionLang: string | undefined, remembered: string, browserLang: string) {
  return chooseLanguage(sessionLang || remembered, browserLang);
}

export async function submitOAuthDecision(
  flow: string,
  decision: "approve" | "deny",
  redirect: (url: string) => void = (u) => location.assign(u),
): Promise<void> {
  const res = await api.oauthDecide(flow, decision);
  redirect(res.redirect_to);
}

export function ConsentCard({
  consent,
  busy,
  error,
  onSwitchAccount,
  onDecide,
}: {
  consent: OAuthConsentInfo;
  busy: boolean;
  error: unknown;
  onSwitchAccount: () => void;
  onDecide: (decision: "approve" | "deny") => void;
}) {
  const displayName = consent.user.name || consent.user.id;
  return (
    <div className="panel oauth-box">
      <div className="oauth-head">
        <div className="wordmark">
          <Mark /> db-branch
        </div>
        <LanguagePicker signedIn />
      </div>

      <div className="oauth-user">
        <Avatar name={displayName} />
        <div className="oauth-user-meta">
          <div className="muted small">{t("Signed in as")}</div>
          <div className="strong">{displayName}</div>
          {consent.user.name && consent.user.name !== consent.user.id && (
            <div className="muted small mono">{consent.user.id}</div>
          )}
        </div>
        <button type="button" className="text-button" onClick={onSwitchAccount} disabled={busy}>
          {t("Switch account")}
        </button>
      </div>

      <h1>Authorize MCP access</h1>

      <div className="oauth-client">
        <div className="oauth-client-row">
          <span className="muted small">Application</span>
          {!consent.client_verified && <span className="warn-badge">{t("Unverified client name")}</span>}
        </div>
        <div className="strong oauth-client-name">{consent.client_name}</div>
        {!consent.client_verified && (
          <p className="muted small">
            {t("This client name was sent by the client itself and is not verified.")}{" "}
            {t("Confirm the return address below matches the MCP client you started.")}
          </p>
        )}
      </div>

      <dl className="kv oauth-target">
        <dt>Return host</dt>
        <dd className="strong mono">{consent.redirect_host}</dd>
        <dt>Redirect URI</dt>
        <dd className="mono small">{consent.redirect_uri}</dd>
        <dt>Resource</dt>
        <dd className="mono small">{consent.resource}</dd>
        <dt>Permissions</dt>
        <dd>
          <span className="plan-badge">{consent.scope}</span>
        </dd>
      </dl>

      <div className="oauth-scope">
        <p className="small">
          {t(
            "This client will act as you in MCP: list bases, inspect branches, create, fork, reset, and delete branches, manage checkpoints, and run queries allowed by your role.",
          )}
        </p>
        <p className="muted small">
          {t("It cannot access cluster administration settings, user accounts, backups, or service tokens.")}
        </p>
      </div>

      <ErrorLine error={error} />

      <div className="form-actions">
        <button type="button" className="primary" disabled={busy} onClick={() => onDecide("approve")}>
          Approve
        </button>
        <button type="button" disabled={busy} onClick={() => onDecide("deny")}>
          Deny
        </button>
      </div>
    </div>
  );
}

export function OAuthConsent({
  flow: flowProp,
  redirect = (u) => location.assign(u),
}: {
  flow?: string;
  redirect?: (url: string) => void;
}) {
  const flow = flowProp ?? new URLSearchParams(location.search).get("flow") ?? "";
  const [checked, setChecked] = useState(false);
  const [session, setSession] = useState<Session | null>(null);
  const [authError, setAuthError] = useState<unknown>(null);
  const [consent, setConsent] = useState<OAuthConsentInfo | null>(null);
  const [loadError, setLoadError] = useState<unknown>(null);
  const [submitError, setSubmitError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);

  const applyLang = (s: Session) => {
    setLanguage(resolveConsentLanguage(s.language, rememberedLanguage(), navigator.language));
  };

  useEffect(() => {
    let active = true;
    (async () => {
      const sso = await ssoReturn();
      if (!active) return;
      if (sso.error) {
        setAuthError(sso.error);
        setChecked(true);
        return;
      }
      if (sso.session) {
        applyLang(sso.session);
        setSession(sso.session);
        setChecked(true);
        return;
      }
      try {
        const s = await api.session();
        if (!active) return;
        applyLang(s);
        setSession(s);
      } catch (err) {
        if (!active) return;
        if (!(err instanceof ApiError && err.status === 401)) {
          setAuthError(err);
        }
      } finally {
        if (active) setChecked(true);
      }
    })();
    return () => {
      active = false;
    };
  }, []);

  useEffect(() => {
    if (!checked || !session || session.must_change_password) return;
    if (!flow) {
      setConsent(null);
      setLoadError(new ApiError(400, "invalid_request", t("Authorization request is missing. Start again from your MCP client.")));
      return;
    }
    let active = true;
    setLoadError(null);
    setConsent(null);
    api.oauthConsent(flow).then(
      (c) => {
        if (active) setConsent(c);
      },
      (err) => {
        if (active) setLoadError(err);
      },
    );
    return () => {
      active = false;
    };
  }, [checked, session, flow]);

  const switchAccount = async () => {
    setBusy(true);
    setSubmitError(null);
    try {
      await api.logout();
      setSession(null);
      setConsent(null);
      setLoadError(null);
    } catch (err) {
      setSubmitError(err);
    } finally {
      setBusy(false);
    }
  };

  const decide = async (decision: "approve" | "deny") => {
    setBusy(true);
    setSubmitError(null);
    try {
      await submitOAuthDecision(flow, decision, redirect);
    } catch (err) {
      setSubmitError(err);
      setBusy(false);
    }
  };

  if (!checked) {
    return (
      <main className="oauth-consent">
        <div className="panel oauth-box">
          <div className="wordmark">
            <Mark /> db-branch
          </div>
          <p className="muted">{t("Loading...")}</p>
        </div>
      </main>
    );
  }

  if (!session) {
    return (
      <Login
        initialError={authError}
        hint={t("Sign in to choose whether to authorize this MCP client.")}
        onDone={(s) => {
          applyLang(s);
          setSession(s);
          setAuthError(null);
        }}
      />
    );
  }

  if (session.must_change_password) {
    return (
      <main className="oauth-consent">
        <div className="panel oauth-box">
          <div className="wordmark">
            <Mark /> db-branch
          </div>
          <h1>Password update</h1>
          <p>{t("Change your initial password in the console before authorizing MCP clients.")}</p>
          <div className="form-actions">
            <a className="button primary" href="/">
              Console
            </a>
          </div>
        </div>
      </main>
    );
  }

  if (loadError) {
    return (
      <main className="oauth-consent">
        <div className="panel oauth-box">
          <div className="oauth-head">
            <div className="wordmark">
              <Mark /> db-branch
            </div>
            <LanguagePicker signedIn />
          </div>
          <h1>Authorize MCP access</h1>
          <ErrorLine error={loadError} />
          <p className="muted small">{t("Start the authorization again from your MCP client.")}</p>
          <div className="form-actions">
            <a className="button" href="/">
              Console
            </a>
            <button type="button" className="text-button" onClick={switchAccount} disabled={busy}>
              {t("Switch account")}
            </button>
          </div>
        </div>
      </main>
    );
  }

  if (!consent) {
    return (
      <main className="oauth-consent">
        <div className="panel oauth-box">
          <div className="wordmark">
            <Mark /> db-branch
          </div>
          <p className="muted">{t("Loading...")}</p>
        </div>
      </main>
    );
  }

  return (
    <main className="oauth-consent">
      <ConsentCard consent={consent} busy={busy} error={submitError} onSwitchAccount={switchAccount} onDecide={decide} />
    </main>
  );
}
