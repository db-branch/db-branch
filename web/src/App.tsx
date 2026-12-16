import { FormEvent, useCallback, useEffect, useState } from "react";
import { api, ApiError, can, isAdmin, LoginMethod, managesBases, onUnauthorized, Session, ssoReturn } from "./api";
import { AccountMenu } from "./components/account";
import { AuthFallbackBanner } from "./components/authfallback";
import { LicenseExpiryBanner } from "./components/licensebanner";
import { QuotaBanner } from "./components/quotabanner";
import { SeatsBanner } from "./components/seatsbanner";
import { licenseBanner } from "./lib/license";
import { seatsBanner } from "./lib/seats";
import { FirstPassword } from "./components/firstpassword";
import { SideNav } from "./components/sidenav";
import { Tour } from "./components/tour";
import { ErrorLine, Field } from "./components/ui";
import { authFallback } from "./lib/authfallback";
import { hooks, moduleFrame } from "./lib/hooks";
import { chooseLanguage, language, remembered, setLanguage, t } from "./lib/i18n";
import { GoContext } from "./lib/gocontext";
import { disconnect, useLive } from "./lib/live";
import { activeId, ADMIN, ancestorsOf, buildNav, expandFor, legacyRedirect, loadOpen, reconcileOpen, resolveRoute, saveOpen, usersRedirect } from "./lib/nav";
import { adminTourSteps, seenAdminTour, showsAdminTour } from "./lib/tour";
import { Bases } from "./pages/Bases";
import { BaseDetailPage } from "./pages/BaseDetailPage";
import { BranchDetail } from "./pages/BranchDetail";
import { Branches } from "./pages/Branches";
import { Cluster } from "./pages/Cluster";
import { Modules } from "./pages/Modules";
import { Settings } from "./pages/Settings";
import { Storage } from "./pages/Storage";
import { Tunnels } from "./pages/Tunnels";
import { Usage } from "./pages/Usage";
import { Users } from "./pages/Users";

const pages = { branches: Branches, bases: Bases, storage: Storage, usage: Usage, cluster: Cluster, tunnels: Tunnels, users: Users, settings: Settings } as const;
type Page = keyof typeof pages;

// Who sees each page: maintainers get branches, bases and the cluster;
// settings and users are for admins.
const pageAction: Record<Page, string> = { branches: "branch.read", bases: "base.read", storage: "cluster.read", usage: "usage.read", cluster: "cluster.read", tunnels: "tunnel.read", users: "user.read", settings: "setting.write" };
export const visiblePages = (hideUsers = false) =>
  (Object.keys(pages) as Page[]).filter((p) => !(hideUsers && p === "users") && (isAdmin() || can(pageAction[p])));

// The admin console lives under /admin (see lib/nav.ts); main.tsx imports it from here.
export { ADMIN };

export function nextSessionRoute(s: Session | null): "login" | "first_password" | "in" {
  if (!s) return "login";
  return s.must_change_password ? "first_password" : "in";
}

export function App() {
  const [state, setState] = useState<"loading" | "login" | "first_password" | "in">("loading");
  const [session, setSession] = useState<Session | null>(null);
  const enter = (s: Session) => {
    setLanguage(chooseLanguage(s.language || remembered(), navigator.language));
    setSession(s);
    setState("in");
  };
  const [ssoError, setSsoError] = useState<unknown>();
  useEffect(() => {
    ssoReturn().then(({ session: s, error }) => {
      if (s) {
        setLanguage(chooseLanguage(s.language || remembered(), navigator.language));
        const next = nextSessionRoute(s);
        if (next === "in") return enter(s);
        setState(next);
        return;
      }
      setSsoError(error);
      api.session().then(
        (sess) => {
          setLanguage(chooseLanguage(sess.language || remembered(), navigator.language));
          const next = nextSessionRoute(sess);
          if (next === "in") enter(sess);
          else setState(next);
        },
        () => setState("login"),
      );
    });
  }, []);
  useEffect(() => {
    if (state !== "in" && state !== "first_password") return;
    return onUnauthorized(() => {
      disconnect();
      setSession(null);
      setState("login");
    });
  }, [state]);
  if (state === "loading") return null;
  if (state === "first_password")
    return (
      <main className="login">
        <div className="wordmark">
          <Mark /> db-branch
        </div>
        <FirstPassword onDone={enter} onSignOut={() => api.signOut(() => setState("login"))} />
      </main>
    );
  if (state === "login" || !session)
    return <Login onDone={enter} defaultUser="" hint={t("Forgot the admin password? sudo db-branch admin reset-password")} initialError={ssoError} />;
  if (!managesBases()) return <NotAdmin session={session} onLogout={() => setState("login")} />;
  return (
    <Shell
      session={session}
      onLogout={() => {
        disconnect();
        setState("login");
      }}
    />
  );
}

// NotAdmin is shown to people without the admin role who open /admin.
function NotAdmin({ session, onLogout }: { session: Session; onLogout: () => void }) {
  return (
    <main className="login">
      <div className="login-box">
        <div className="wordmark">
          <Mark /> db-branch
        </div>
        <p>
          {t("Signed in as")} <span className="mono">{session.user.name}</span>
          {t(", who is not an administrator or maintainer.")}
        </p>
        <a className="button primary wide" href="/">
          {t("Go to my branches")}
        </a>
        <button className="text-button" onClick={() => api.signOut(onLogout)}>
          {t("Sign in as someone else")}
        </button>
      </div>
    </main>
  );
}

export function Login({
  onDone,
  defaultUser = "",
  hint,
  onCancel,
  initialError,
}: {
  onDone: (s: Session) => void;
  defaultUser?: string;
  hint?: string;
  onCancel?: () => void;
  initialError?: unknown;
}) {
  const [username, setUsername] = useState(defaultUser);
  const [password, setPassword] = useState("");
  const [error, setError] = useState<unknown>(initialError ?? null);
  const [methods, setMethods] = useState<LoginMethod[]>([]);
  const [first, setFirst] = useState(false); // signed in with an initial password
  useEffect(() => {
    api.loginMethods().then(setMethods, () => {});
  }, []);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    try {
      const s = await api.login(username.trim() || "admin", password);
      if (s.must_change_password) return setFirst(true);
      onDone(s);
    } catch (err) {
      setError(err instanceof ApiError && err.code === "invalid_credentials" ? t("Wrong password.") : err);
    }
  };
  if (first)
    return (
      <main className="login">
        <div className="wordmark">
          <Mark /> db-branch
        </div>
        <FirstPassword current={password} onDone={onDone} />
      </main>
    );
  return (
    <main className="login">
      <form className="login-box" onSubmit={submit}>
        <div className="wordmark">
          <Mark /> db-branch
        </div>
        <Field label={t("Email or user name")}>
          <input value={username} onChange={(e) => setUsername(e.target.value)} autoComplete="username" placeholder="you@example.com" />
        </Field>
        <Field label={t("Password")} hint={hint ?? hooks.loginHint?.()}>
          <input type="password" value={password} onChange={(e) => setPassword(e.target.value)} autoFocus autoComplete="current-password" />
        </Field>
        <ErrorLine error={error} />
        <button className="primary wide" disabled={!password}>
          {t("Sign in")}
        </button>
        {methods.length > 0 && <div className="login-or">{t("or")}</div>}
        {methods.map((m) => (
          <a key={m.url} className="button wide" href={`${m.url}?return=${encodeURIComponent(ssoReturnPath(location))}`}>
            {t(m.label)}
          </a>
        ))}
        {onCancel && (
          <button type="button" className="text-button" onClick={onCancel}>
            {t("Continue without signing in")}
          </button>
        )}
      </form>
    </main>
  );
}

// ssoReturnPath returns the URL path + query string to restore after SSO sign-in.
export function ssoReturnPath(loc: Pick<Location, "pathname" | "search"> = location): string {
  return loc.pathname + (loc.search ?? "");
}

// The mark: a trunk with one branch, drawn with the same hairline as the UI.
export function Mark() {
  return (
    <svg className="mark" width="18" height="18" viewBox="0 0 18 18" aria-hidden="true">
      <path d="M5 2v14M5 11c0-3 3-4 6-4h2" />
      <circle cx="13" cy="7" r="2" />
    </svg>
  );
}

// Shell is the signed-in console: the sidebar tree and the page the URL names.
// A module page is shown in a frame: /admin/m/<module><path>.
function Shell({ session, onLogout }: { session: Session; onLogout: () => void }) {
  const canSettings = isAdmin() || can(pageAction.settings);
  // Old module URLs under Settings moved to /admin/modules; fix the address before reading it.
  const sync = () => {
    const to = legacyRedirect(location.pathname);
    if (to) history.replaceState(null, "", to + location.search + location.hash);
    return location.pathname;
  };
  const [path, setPath] = useState(sync);
  const { data: caps } = useLive(api.capabilities, ["module"]);
  const { data: mods } = useLive(() => (canSettings ? api.modules() : Promise.resolve(undefined)), ["module"]);
  const { data: lic } = useLive(() => (canSettings ? api.license() : Promise.resolve(undefined)), ["setting", "module"]);
  const { data: bases } = useLive(api.bases, ["base", "operation"]);
  const { data: branches } = useLive(api.branches, ["branch", "operation"]);
  const canUsage = isAdmin() || can(pageAction.usage);
  const { data: usageRep } = useLive(() => (canUsage ? api.usage() : Promise.resolve(undefined)), ["branch", "setting"]);
  // A module's pages for those allowed its API (e.g. maintainers: auth's Users).
  const modPages = caps && (caps.pages ?? []).filter((p) => isAdmin() || can(`ext.${p.module}.read`));
  const authPage = modPages?.find((p) => p.module === "auth");
  const enabled = canSettings ? mods?.items.filter((m) => m.wanted).map((m) => m.name) : [];
  const ctx = { pages: visiblePages(!!authPage), canSettings, enabled, modPages };
  const authRedirect = usersRedirect(path, modPages);
  useEffect(() => {
    if (!authRedirect) return;
    history.replaceState(null, "", authRedirect);
    setPath(authRedirect);
  }, [authRedirect]);
  const route = resolveRoute(authRedirect ?? path, ctx);
  const nav = buildNav(ctx);

  const [open, setOpen] = useState(() => expandFor(loadOpen(), ancestorsOf(route)));
  // Navigating (or going back) opens the groups that hold the page.
  const trail = ancestorsOf(route).join(" ");
  useEffect(() => {
    const mobile = typeof window !== "undefined" && Boolean(window.matchMedia?.("(max-width: 760px)").matches);
    setOpen((o) => {
      const next = reconcileOpen(o, trail ? trail.split(" ") : [], mobile);
      if (next !== o) saveOpen(next);
      return next;
    });
  }, [trail]);
  const toggle = useCallback((id: string) => {
    setOpen((o) => {
      const next = { ...o, [id]: !o[id] };
      saveOpen(next);
      return next;
    });
  }, []);

  useEffect(() => {
    const onPop = () => setPath(sync());
    window.addEventListener("popstate", onPop);
    return () => window.removeEventListener("popstate", onPop);
  }, []);
  const go = useCallback((href: string) => {
    history.pushState(null, "", href);
    setPath(location.pathname);
  }, []);

  const canTour = showsAdminTour(session);
  const hasReadyBase = (bases ?? []).some((b) => b.status === "ready" && !!b.latest_snapshot);
  const [tourOpen, setTourOpen] = useState(false);
  const [tourIncludeSample, setTourIncludeSample] = useState(true);
  const [tourStep, setTourStep] = useState(0);
  const [tourChecked, setTourChecked] = useState(false);
  const tourSteps = adminTourSteps({ includeSample: tourIncludeSample, lang: language() });
  const currentStep = tourOpen ? tourSteps[tourStep] : undefined;

  useEffect(() => {
    if (!canTour || bases === undefined || tourChecked) return;
    setTourChecked(true);
    if (!session.admin_tour_seen && !seenAdminTour.has(session.user.id)) {
      setTourIncludeSample(!hasReadyBase);
      setTourStep(0);
      setTourOpen(true);
      seenAdminTour.mark(session.user.id);
      api.setPreferences({ admin_tour_seen: true }).catch(() => {});
    }
  }, [canTour, bases, hasReadyBase, session.admin_tour_seen, session.user.id, tourChecked]);

  const startTour = () => {
    setTourIncludeSample(!hasReadyBase);
    setTourStep(0);
    setTourOpen(true);
    seenAdminTour.mark(session.user.id);
    api.setPreferences({ admin_tour_seen: true }).catch(() => {});
  };

  const goToStep = useCallback(
    (idx: number) => {
      const s = tourSteps[idx];
      setTourStep(idx);
      if (!s) return;
      if ((s.id === "sample-base" || s.id === "wait-base") && path !== `${ADMIN}/bases`) {
        go(`${ADMIN}/bases`);
      } else if (s.id === "create-branch" && path !== `${ADMIN}/branches`) {
        go(`${ADMIN}/branches`);
      } else if (s.id === "copy-dsn" && !path.startsWith(`${ADMIN}/branches/`)) {
        const targetBranch = (branches ?? []).find((b) => b.status === "ready") ?? branches?.[0];
        if (targetBranch) go(`${ADMIN}/branches/${encodeURIComponent(targetBranch.name)}`);
      }
    },
    [tourSteps, path, branches, go],
  );

  useEffect(() => {
    if (!tourOpen || !currentStep) return;
    if (currentStep.id === "sample-base") {
      const onStart = () => {
        const idx = tourSteps.findIndex((s) => s.id === "wait-base");
        if (idx >= 0) setTourStep(idx);
      };
      window.addEventListener("dbb:tour-sample-started", onStart);
      return () => window.removeEventListener("dbb:tour-sample-started", onStart);
    }
    if (currentStep.id === "wait-base" && hasReadyBase) {
      const idx = tourSteps.findIndex((s) => s.id === "create-branch");
      if (idx >= 0) goToStep(idx);
    }
    if (currentStep.id === "create-branch") {
      const onCreated = (e: Event) => {
        const name = (e as CustomEvent<{ name?: string }>).detail?.name;
        if (name) go(`${ADMIN}/branches/${encodeURIComponent(name)}`);
        const idx = tourSteps.findIndex((s) => s.id === "copy-dsn");
        if (idx >= 0) setTourStep(idx);
      };
      window.addEventListener("dbb:tour-branch-created", onCreated);
      return () => window.removeEventListener("dbb:tour-branch-created", onCreated);
    }
    if (currentStep.id === "copy-dsn") {
      const onCopied = () => {
        const idx = tourSteps.findIndex((s) => s.id === "next-steps");
        if (idx >= 0) setTourStep(idx);
      };
      window.addEventListener("dbb:tour-dsn-copied", onCopied);
      return () => window.removeEventListener("dbb:tour-dsn-copied", onCopied);
    }
  }, [tourOpen, currentStep, hasReadyBase, tourSteps, go, goToStep]);

  const frame = route.kind === "modpage" ? modPages?.find((p) => p.module === route.module && p.path === route.path) : undefined;
  const Current = route.kind === "page" ? pages[route.page as Page] : undefined;
  return (
    <GoContext.Provider value={go}>
    <div className="shell">
      <nav className="nav">
        <div className="wordmark">
          <Mark /> db-branch
        </div>
        <SideNav items={nav} active={activeId(route)} open={open} onToggle={toggle} onGo={go} />
        <span className="spacer" />
        <AccountMenu session={session} where="admin" onStartTour={canTour ? startTour : undefined} onSignOut={onLogout} />
        <span className="nav-foot" title={t("db-branch is open source under the Apache License 2.0")}>
          © 2026 DB Branch
        </span>
      </nav>
      <main className="main">
        <AuthFallbackBanner state={authFallback(lic, mods?.items)} onGo={go} />
        <SeatsBanner state={seatsBanner(lic?.seats)} onGo={go} />
        <LicenseExpiryBanner state={licenseBanner(lic, canSettings)} onGo={go} />
        <QuotaBanner warnings={usageRep?.warnings} onGo={go} />
        {frame ? (
          <iframe className="module-frame" title={frame.title} {...moduleFrame(frame.module, frame.path, language())} />
        ) : route.kind === "overview" ? (
          <Modules onOpen={(n) => go(`${ADMIN}/modules/${encodeURIComponent(n)}`)} />
        ) : route.kind === "module" ? (
          <Modules key={route.name} name={route.name} />
        ) : route.kind === "base" ? (
          <BaseDetailPage key={route.name} name={route.name} />
        ) : route.kind === "branch" ? (
          <BranchDetail key={route.name} name={route.name} />
        ) : (
          Current && <Current />
        )}
      </main>
    </div>
    {tourOpen && canTour && (
      <Tour
        steps={tourSteps}
        stepIndex={tourStep}
        onStepChange={goToStep}
        dynamic
        onClose={() => setTourOpen(false)}
      />
    )}
    </GoContext.Provider>
  );
}
