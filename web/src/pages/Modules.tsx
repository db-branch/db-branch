import { FormEvent, useState } from "react";
import { api, can, isAdmin, LicenseReport, ModuleState, SettingScope } from "../api";
import { ScopeForm } from "../components/scopeform";
import { Dialog, ErrorLine, ErrorText } from "../components/ui";
import { serverError } from "../lib/errors";
import { formatDate, formatDateTime, relative } from "../lib/format";
import { billingLabel, daysLeftText, licenseExpiry, Renewal, renewalHintText, renewalInfo, resultLabel } from "../lib/license";
import { useLive } from "../lib/live";
import { t } from "../lib/i18n";
import { moduleLabel, planLabel } from "../lib/modules";
import { type Seats, seatsLine } from "../lib/seats";

// visibleModuleNames combines the listed repository modules with every module
// already recorded on the cluster (enabled, disabled, or removing).
export function visibleModuleNames(modules?: { items: ModuleState[]; available: Record<string, string> }): string[] {
  const available = modules?.available ?? {};
  return Array.from(new Set([...Object.keys(available), ...(modules?.items ?? []).map((m) => m.name)])).sort();
}

export function isBetaModule(name: string, state?: ModuleState, betaAvailable?: string[]): boolean {
  return Boolean(state?.beta || betaAvailable?.includes(name));
}

export function moduleCovered(rep: LicenseReport | undefined, name: string): boolean {
  if (!rep || !["valid", "grace"].includes(rep.state)) return false;
  if (name === "audit") {
    const plan = rep.license.plan || "business";
    if (plan !== "business" && plan !== "enterprise") return false;
  }
  return rep.all || rep.license.modules.includes(name);
}

// Modules: /admin/modules is the overview (licence, and every module in the
// package repositories with Enable/Disable); /admin/modules/<name> is one
// enabled module's detail with its settings. Its pages are in the sidebar.
export function Modules({ name, onOpen }: { name?: string; onOpen?: (name: string) => void }) {
  const { data: scopes, error } = useLive(api.settings, ["setting", "module"]);
  const { data: modules, error: modError, reload: reloadModules } = useLive(api.modules, ["module", "node", "setting"]);
  const { data: lic, reload: reloadLicense } = useLive(api.license, ["setting", "module"]);
  const [actionError, setActionError] = useState<unknown>(null);
  const [forgetting, setForgetting] = useState<string | null>(null);
  const run = (p: Promise<unknown>) =>
    p.then(
      () => {
        setActionError(null);
        reloadModules();
        reloadLicense();
      },
      (e: unknown) => setActionError(e),
    );

  const covered = (n: string) => moduleCovered(lic?.report, n);
  const available = modules?.available ?? {};
  const names = visibleModuleNames(modules);
  const row = (n: string, detail: boolean) => {
    const state = modules?.items.find((m) => m.name === n);
    return (
      <ModuleRow
        key={n}
        name={n}
        description={available[n]}
        state={state}
        beta={isBetaModule(n, state, modules?.beta_available)}
        licensed={covered(n)}
        licenseAll={!!lic?.report?.all}
        free={!!lic?.report?.free}
        scope={detail && state?.wanted ? scopes?.find((s) => s.scope === n) : undefined}
        onConfigure={!detail && state?.wanted ? () => onOpen?.(n) : undefined}
        onEnable={() => run(api.installModule(n))}
        onDisable={() => run(api.removeModule(n))}
        onForget={() => setForgetting(n)}
      />
    );
  };
  return (
    <section className="page">
      <header className="page-head">
        <h1>{name ? moduleLabel(name) : t("Modules")}</h1>
      </header>
      <ErrorLine error={error ?? modError ?? actionError} />
      {name ? (
        <>
          <div className="modules">{row(name, true)}</div>
          {scopes && !scopes.some((s) => s.scope === name && s.settings.length > 0) && <p className="muted">{t("This module has no settings.")}</p>}
        </>
      ) : (
        <>
          <LicenseCard
            current={lic}
            onApplied={() => {
              reloadLicense();
              reloadModules();
            }}
            paid={(modules?.items ?? []).filter((m) => m.requires_license).map((m) => m.name)}
          />
          {names.length === 0 && <p className="muted">{t("No modules in the configured package repositories.")}</p>}
          <div className="modules">{names.map((n) => row(n, false))}</div>
        </>
      )}
      {forgetting && (
        <ForgetModuleDialog
          name={forgetting}
          onCancel={() => setForgetting(null)}
          onConfirm={() =>
            api.forgetModule(forgetting).then(
              () => {
                setForgetting(null);
                setActionError(null);
                reloadModules();
              },
              (e: unknown) => {
                setForgetting(null);
                setActionError(e);
              },
            )
          }
        />
      )}
    </section>
  );
}

export function ForgetModuleDialog({ name, onCancel, onConfirm }: { name: string; onCancel: () => void; onConfirm: () => void }) {
  return (
    <Dialog title={t("Forget {name}?", { name })} onClose={onCancel}>
      <p>{t("Remove the cluster record of this module so it is no longer listed. You can install it again later.")}</p>
      <div className="form-actions">
        <button onClick={onCancel}>{t("Cancel")}</button>
        <button className="danger-button" onClick={onConfirm}>
          {t("Forget")}
        </button>
      </div>
    </Dialog>
  );
}

export function ModuleRow({
  name,
  description,
  beta,
  licensed,
  licenseAll,
  free,
  state,
  scope,
  onConfigure,
  onEnable,
  onDisable,
  onForget,
}: {
  name: string;
  description?: string;
  beta?: boolean;
  licensed: boolean;
  // licenseAll: the licence covers every module (a wildcard), so "covered" says nothing about this one being paid.
  licenseAll?: boolean;
  // free: no key is saved; the paid modules work for up to five people.
  free?: boolean;
  state?: ModuleState;
  scope?: SettingScope;
  onConfigure?: () => void;
  onEnable: () => void;
  onDisable: () => void;
  onForget?: () => void;
}) {
  const on = !!state?.wanted;
  const removed = !!state && !state.wanted;
  const nodes = state?.nodes ?? [];
  const done = nodes.filter((n) => n.current).length;
  return (
    <article className={`module ${on ? "" : "module-off"}`}>
      <header className="module-head">
        <span className="mono strong">{name}</span>
        {state?.kind === "runtime" && <span className="badge">{t("Runtime")}</span>}
        {beta && !state?.discontinued && <span className="beta-badge">{t("Beta")}</span>}
        {state?.discontinued && (
          <span className="beta-badge" title={t("No longer offered. It keeps working where it is installed; Disable removes it, and it cannot be enabled again.")}>
            {t("Discontinued")}
          </span>
        )}
        {state?.source === "github" && state.repo && (
          <span className="mono muted small">
            {state.repo}
            {state.tag ? `@${state.tag}` : ""}
          </span>
        )}
        {(state?.requires_license || (licensed && !free && !licenseAll)) && (
          <a
            href="/admin/modules#license"
            className={`paid-badge ${licensed ? "ok" : "need"}`}
            title={
              licensed
                ? free
                  ? t("Works without a key for up to {n} people", { n: 5 })
                  : t("Your license covers this module")
                : t("This module works only with a license key that covers it")
            }
          >
            {licensed ? (free ? t("Paid · free") : t("Paid · licensed")) : t("Paid · needs license")}
          </a>
        )}
        {on && <span className="mono muted">{state!.version}</span>}
        {description && <span className="muted module-desc">{t(description)}</span>}
        {on && (
          <span className="holders" title={nodes.map((n) => `${n.node}: ${n.current ? t("running") : n.loaded ? t("running {version}", { version: n.loaded }) : t("installing")}`).join("\n")}>
            {nodes.map((n) => (
              <span key={n.node} className={n.current ? "held" : ""} />
            ))}
          </span>
        )}
        {on && done < nodes.length && (
          <span
            className="warn mono"
            title={nodes
              .filter((n) => !n.current)
              .map((n) => (n.loaded ? t("{node} runs {loaded}, not {version}", { node: n.node, loaded: n.loaded, version: state!.version }) : t("{node}: not installed yet", { node: n.node })))
              .join("\n")}
          >
            {nodes.some((n) => !n.current && n.loaded) ? t("other version on {m}/{n}", { m: nodes.length - done, n: nodes.length }) : t("installing {done}/{total}", { done, total: nodes.length })}
          </span>
        )}
        {on && nodes.some((n) => n.problem) && (
          <span className="warn" title={nodes.filter((n) => n.problem).map((n) => `${n.node}: ${n.problem}`).join("\n")}>
            <ErrorText error={serverError(nodes.find((n) => n.problem)!.problem!)} />
          </span>
        )}
        <span className="spacer" />
        {onConfigure && (
          <button className="text-button" onClick={onConfigure}>
            {t("Configure ›")}
          </button>
        )}
        {removed && onForget && (
          <button className="text-button danger" onClick={onForget}>
            {t("Forget")}
          </button>
        )}
        {on ? <button onClick={onDisable}>{t("Disable")}</button> : !state?.discontinued && <button onClick={onEnable}>{t("Enable")}</button>}
      </header>
      {scope && scope.settings.length > 0 && <ScopeForm scope={scope} bare />}
    </article>
  );
}


// LicenseCard is where paid modules are unlocked: paste the key, Verify;
// a good key is saved and the modules it covers are enabled on every node.
export function LicenseCard({
  current,
  paid,
  now = Date.now(),
  onApplied,
}: {
  current?: { configured: boolean; report?: LicenseReport; error?: string; renewal?: Renewal; seats?: Seats };
  paid: string[];
  now?: number;
  onApplied: () => void;
}) {
  const [key, setKey] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [result, setResult] = useState<LicenseReport | null>(null);
  const [checking, setChecking] = useState(false);
  const [checkError, setCheckError] = useState<unknown>(null);
  const checkNow = async () => {
    setChecking(true);
    setCheckError(null);
    try {
      await api.checkLicenseNow();
    } catch (err) {
      setCheckError(err);
    } finally {
      setChecking(false);
      onApplied();
    }
  };
  const verify = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    setResult(null);
    try {
      setResult(await api.applyLicense(key));
      setKey("");
      onApplied();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  };
  const free = current?.report?.free ? current.report : undefined;
  const rep = free ? undefined : current?.report;
  const usable = rep && (rep.state === "valid" || rep.state === "grace");
  const expiry = licenseExpiry(current?.report, now) ?? (current && !current.configured && !current.report && !current.error ? { kind: "none" as const } : null);
  const renewal = rep ? renewalInfo(rep.license, current?.renewal, isAdmin() || can("license.write")) : undefined;
  const people = seatsLine(current?.seats);
  const freePaid = paid.filter((n) => n !== "audit");
  const freePaidLabel = (freePaid.length > 0 ? freePaid : ["auth", "fsx", "history"]).join(", ");
  const peopleTitle = t("People who signed in to the console during the last {days} days. The built-in admin, API tokens and database connections are not counted.", { days: current?.seats?.window_days ?? 30 });
  const expiryChip =
    expiry?.kind === "none" ? (
      <span className="muted">{t("Expires: {value}", { value: t("No expiry") })}</span>
    ) : expiry?.kind === "valid" && expiry.soon ? (
      <span className="chip chip-soon" title={formatDateTime(expiry.expires)}>
        <strong>{t("Expires soon")} · </strong>
        {t("Expires: {date} ({left})", { date: formatDate(expiry.expires), left: daysLeftText(expiry.daysLeft) })}
      </span>
    ) : expiry?.kind === "valid" ? (
      <span className="muted" title={formatDateTime(expiry.expires)}>
        {t("Expires: {date} ({left})", { date: formatDate(expiry.expires), left: daysLeftText(expiry.daysLeft) })}
      </span>
    ) : expiry?.kind === "grace" ? (
      <span className="chip chip-soon" title={formatDateTime(expiry.graceUntil)}>
        <strong>{t("Grace period")} · </strong>
        {t("Expires: {date}", { date: formatDate(expiry.expires) })}
      </span>
    ) : expiry?.kind === "expired" ? (
      <span className="chip chip-expired" title={expiry.expires && expiry.expires.includes("T") ? formatDateTime(expiry.expires) : undefined}>
        <strong>{expiry.expires ? t("Expired: {date}", { date: formatDate(expiry.expires) }) : t("License expired")}</strong>
      </span>
    ) : null;
  return (
    <form id="license" className="license-card" onSubmit={verify}>
      <div className="license-head">
        <h3>{t("License")}</h3>
        <span className="muted small">
          {t("Paid modules except audit{list} work without a key for up to {n} people. A license key adds people: Team 20, Business no limit (and adds audit). There is no limit on nodes.", { list: freePaid.length > 0 ? ` (${freePaid.join(", ")})` : "", n: 5 })}
        </span>
      </div>
      <div className="license-status">
        {!current?.configured && !free && (
          <>
            <span className="muted">{t("No license key. {list} work for up to 5 people (audit requires Business).", { list: freePaidLabel })}</span>
            {expiryChip}
          </>
        )}
        {free && (
          <>
            <span className="state-badge ok">Free</span>
            <span>{t("{list} work without a key for up to {n} people.", { list: freePaidLabel, n: free.license.max_users || 5 })}</span>
            {expiryChip}
            {free.invalid && expiry?.kind !== "expired" && (
              <span className="warn" role="alert">
                {t("The saved key is not valid, so db-branch runs as Free:")} <ErrorText error={serverError(free.invalid)} />
              </span>
            )}
          </>
        )}
        {people && (
          <span className={current?.seats?.over ? "warn" : "muted"} title={peopleTitle}>
            {t("People {used} / {limit}", { used: current!.seats!.used, limit: current!.seats!.limit > 0 ? current!.seats!.limit : t("unlimited") })}
          </span>
        )}
        {current?.configured && current.error && (
          <span className="warn">
            {t("The saved key cannot be verified:")} <ErrorText error={serverError(current.error)} />
          </span>
        )}
        {rep && (
          <>
            <span className={`state-badge ${rep.state === "grace" ? "warn" : usable ? "ok" : "bad"}`}>{rep.state.replace("_", " ")}</span>
            <span>{rep.license.customer || rep.license.id}</span>
            <span className="plan-badge">{planLabel(rep.license.plan, rep.license.max_users)}</span>
            {billingLabel(rep.license.billing) && <span className="plan-badge">{billingLabel(rep.license.billing)}</span>}
            {expiryChip}
            <span className="muted">{t("covers {what}", { what: rep.all ? t("every module") : rep.license.modules.join(", ") })}</span>
          </>
        )}
      </div>
      {expiry?.kind === "grace" && (
        <p className="warn license-note" role="alert">
          {t("Expired.")}{" "}
          {t("Grace period until {date} ({left}). After that, paid features beyond Free stop (databases do not stop).", {
            date: formatDate(expiry.graceUntil),
            left: daysLeftText(expiry.daysLeft),
          })}
        </p>
      )}
      {expiry?.kind === "expired" && (
        <p className="warn license-note" role="alert">
          {t("Expired.")} {t("Paid features beyond Free have stopped and the cluster runs as Free (databases do not stop).")}
        </p>
      )}
      {(expiry?.kind === "expired" || expiry?.kind === "grace" || (expiry?.kind === "valid" && expiry.soon)) && (
        <p className="muted small license-note">{renewalHintText(expiry?.kind !== "expired" && !!renewal?.auto)}</p>
      )}
      {renewal?.subscribed && (
        <div className="license-status license-renewal">
          {renewal.auto ? (
            <>
              <span className="ok-line">{t("Renews automatically")}</span>
              {renewal.next && <span className="muted">{t("next check {when}", { when: relative(renewal.next) })}</span>}
              {renewal.result && (
                <span className={renewal.warn ? "warn" : "muted"}>
                  {t("last check: {result}", { result: t(resultLabel(renewal.result)) })}
                  {renewal.last && renewal.result !== "unknown" ? ` (${relative(renewal.last)})` : ""}
                </span>
              )}
              {renewal.warn && renewal.message && (
                <span className="warn">
                  <ErrorText error={serverError(renewal.message)} />
                </span>
              )}
              {renewal.canCheck && (
                <button type="button" disabled={checking} onClick={checkNow}>
                  {checking ? t("Checking…") : t("Check now")}
                </button>
              )}
            </>
          ) : (
            <span className="warn">{t("Automatic renewal is off. Paste the new key before {date}.", { date: formatDate(rep!.license.expires) })}</span>
          )}
          <a className="link-action" href="/admin/settings">
            {t("Auto-renew setting")}
          </a>
        </div>
      )}
      <ErrorLine error={checkError} />
      <div className="license-input">
        <span className="secret">
          <input className="mono" type="password" value={key} onChange={(e) => setKey(e.target.value)} placeholder={current?.configured ? t("Paste a new key to replace it") : t("Paste the license key (dbbl1.…)")} autoComplete="off" spellCheck={false} />
        </span>
        <button className="primary" disabled={busy || !key.trim()}>
          {busy ? t("Verifying…") : t("Verify")}
        </button>
      </div>
      <ErrorLine error={error} note={error ? t("The key was not saved.") : undefined} />
      {result && (
        <p className="ok-line">
          {result.license.customer ? t("Verified for {who} and saved.", { who: result.license.customer }) : t("Verified and saved.")}{" "}
          {result.enabled.length > 0 ? t("Enabling {list} on every node.", { list: result.enabled.join(", ") }) : result.all ? t("Enable the modules you want below.") : t("Its modules are already on.")}
          {result.offline && ` ${t("Package repositories could not be reached; module availability could not be checked.")}`}
          {!result.offline && result.unavailable.length > 0 && ` ${t("Not in the package repositories: {list}.", { list: result.unavailable.join(", ") })}`}
        </p>
      )}
      {!result && rep?.offline && (
        <p className="muted small">{t("Package repositories could not be reached; module availability could not be checked.")}</p>
      )}
    </form>
  );
}
