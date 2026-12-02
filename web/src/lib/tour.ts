// The first-visit tours of the user page and admin console: who sees them,
// whether they have seen them, which steps apply, and where the popover goes.
// No DOM access here, so it is testable; components/tour.tsx draws it.
import type { Session } from "../api";
import { language, t } from "./i18n";

export const tourKey = (userId: string) => `db-branch.tour.v1.${userId}`;
export const adminTourKey = (userId: string) => `db-branch.admin-tour.v1.${userId}`;

// showsTour: only a signed-in person who is not an administrator gets the
// automatic first-visit user tour.
export function showsTour(session: Session | null | undefined): session is Session {
  if (!session || session.must_change_password) return false;
  return !session.user.roles.some((r) => r === "admin" || r === "scope:full");
}

// canStartUserTour: any signed-in user (including admins) who finished the
// initial password change can open the user page tour from the account menu.
export function canStartUserTour(session: Session | null | undefined): session is Session {
  return !!session && !session.must_change_password;
}

// showsAdminTour: an administrator who has finished the initial password change.
export function showsAdminTour(session: Session | null | undefined): session is Session {
  if (!session || session.must_change_password) return false;
  return session.user.roles.some((r) => r === "admin" || r === "scope:full");
}

type Store = Pick<Storage, "getItem" | "setItem">;

// createSeenStore remembers, per user, that the tour was seen. When the browser
// refuses storage it falls back to memory: once per page load, never a crash.
export function createSeenStore(storage: () => Store, keyOf: (userId: string) => string = tourKey) {
  const memory = new Set<string>();
  return {
    has(userId: string): boolean {
      if (memory.has(userId)) return true;
      try {
        return storage().getItem(keyOf(userId)) === "1";
      } catch {
        return false;
      }
    },
    mark(userId: string) {
      memory.add(userId);
      try {
        storage().setItem(keyOf(userId), "1");
      } catch {
        /* storage unavailable: remembered until the page reloads */
      }
    },
  };
}

export const seenTour = createSeenStore(() => localStorage, tourKey);
export const seenAdminTour = createSeenStore(() => localStorage, adminTourKey);

export type TourLink = { label: string; href: string };

export type TourStep = {
  id: string;
  // anchors: CSS selectors, tried in order; the first that exists is used.
  anchors: string[];
  title: string;
  body: string;
  interactive?: boolean;
  links?: TourLink[];
};

function docLinks(lang?: string, includeUpgrade = false): TourLink[] {
  const docLang = (lang ?? language()) === "ja" ? "ja" : "en";
  return [
    { label: t("Getting started guide"), href: docLang === "ja" ? "https://db-branch.com/ja/" : "https://db-branch.com/docs/getting-started/" },
    ...(includeUpgrade
      ? [{ label: t("Upgrading a Branch"), href: docLang === "ja" ? "https://db-branch.com/ja/docs/branch-upgrade/" : "https://db-branch.com/docs/branch-upgrade/" }]
      : []),
    { label: t("MCP for AI agents"), href: "https://db-branch.com/docs/mcp/" },
    { label: t("Checkpoints & restore"), href: "https://db-branch.com/docs/checkpoints/" },
  ];
}

export function adminTourSteps({ includeSample, lang }: { includeSample: boolean; lang?: string }): TourStep[] {
  const intro: TourStep = {
    id: "welcome",
    anchors: [],
    title: t("Welcome to db-branch"),
    body: includeSample
      ? t("In a minute you will create a sample Base (shop), clone your first Branch from it, and copy its connection details.")
      : t("Let's create a Branch from an existing Base and copy its connection details."),
  };
  const sample: TourStep[] = includeSample
    ? [
        {
          id: "sample-base",
          anchors: ["[data-tour=sample-base-submit]", "[data-tour=sample-base]"],
          interactive: true,
          title: t("Create a sample Base"),
          body: t("Choose MySQL, MariaDB, or PostgreSQL and press \"Create a sample Base\". If the engine is not installed yet, db-branch downloads it first."),
        },
        {
          id: "wait-base",
          anchors: ["[data-tour=sample-progress]", "[data-tour=base-list]"],
          interactive: true,
          title: t("Wait for the sample Base"),
          body: t("db-branch is preparing the sample Base and taking its first Snapshot. This step advances automatically once it is ready."),
        },
      ]
    : [];
  return [
    intro,
    ...sample,
    {
      id: "create-branch",
      anchors: ["[data-tour=create-branch-submit]", "[data-tour=new-branch]"],
      interactive: true,
      title: t("Create a Branch"),
      body: t("Press \"+ Branch\" (or \"Create a branch\"), enter a short name such as try, and press \"Create\"."),
    },
    {
      id: "copy-dsn",
      anchors: ["[data-tour=copy-dsn]"],
      interactive: true,
      title: t("Copy connection info"),
      body: t("Press \"Copy\" to copy the connection URL, or switch tabs for CLI commands, .env, or DB client files."),
    },
    {
      id: "next-steps",
      anchors: [],
      title: t("Next steps"),
      body: t("Your Branch is ready to query. Explore Checkpoints, the SQL runner, MCP tokens, or the guides below."),
      links: docLinks(lang, true),
    },
  ];
}

export type UserTourOptions = {
  prefix?: string;
  hasBases?: boolean;
  canCreate?: boolean;
  canManageBases?: boolean;
  hasBranches?: boolean;
  canConnect?: boolean;
  canExtend?: boolean;
  canCheckpoint?: boolean;
  canReset?: boolean;
  lang?: string;
};

function userBranchDetailSteps(opts: Required<Pick<UserTourOptions, "canConnect" | "canExtend" | "canCheckpoint" | "canReset">>): TourStep[] {
  const out: TourStep[] = [];
  if (opts.canConnect) {
    out.push({
      id: "copy-dsn",
      anchors: ["[data-tour=copy-dsn]"],
      interactive: true,
      title: t("Copy connection info"),
      body: t("Press \"Copy\" to copy the connection URL, or switch tabs for CLI commands, .env, or DB client files."),
    });
  }
  if (opts.canExtend) {
    out.push({
      id: "extend",
      anchors: ["[data-tour=branch-ttl]", "[data-tour=extend-4h]", "[data-tour=ttl-line]"],
      interactive: true,
      title: t("Extend the lifetime"),
      body: t("See the remaining TTL here and extend it with \"Keep for\" or \"Extend +4h\" before the Branch expires."),
    });
  }
  if (opts.canCheckpoint) {
    out.push({
      id: "checkpoints",
      anchors: ["[data-tour=checkpoints]"],
      interactive: true,
      title: t("Save a Checkpoint"),
      body: t("Save a Checkpoint before risky changes so you can restore back to it anytime, or Fork a new Branch from it."),
    });
  }
  if (opts.canReset) {
    out.push({
      id: "reset",
      anchors: ["[data-tour=branch-reset]", "[data-tour=branch-danger]"],
      title: t("Reset or Delete"),
      body: t("Use \"Reset\" to return the Branch to its initial Snapshot data while keeping Checkpoints, or \"Delete\" when you are done."),
    });
  }
  return out;
}

export function tourSteps(prefixOrOpts?: string | UserTourOptions): TourStep[] {
  const opts: UserTourOptions = typeof prefixOrOpts === "string" || prefixOrOpts === undefined ? { prefix: prefixOrOpts } : prefixOrOpts;
  const prefix = opts.prefix;
  const hasBases = opts.hasBases ?? true;
  const canCreate = opts.canCreate ?? true;
  const canManageBases = opts.canManageBases ?? false;
  const hasBranches = opts.hasBranches ?? true;
  const detailSteps = userBranchDetailSteps({
    canConnect: opts.canConnect ?? true,
    canExtend: opts.canExtend ?? true,
    canCheckpoint: opts.canCheckpoint ?? true,
    canReset: opts.canReset ?? true,
  });
  const links = docLinks(opts.lang, false);

  if (!canCreate) {
    return [
      {
        id: "welcome",
        anchors: [],
        title: t("Welcome to db-branch"),
        body: t("Here you can browse Branches shared with you and use the features your role allows."),
      },
      {
        id: "no-create",
        anchors: ["[data-tour=no-create]", "[data-tour=portal-get]"],
        title: t("Branch creation is restricted"),
        body: t("Your role cannot create Branches. Ask an administrator if you need permission to create one."),
      },
      {
        id: "branches",
        anchors: ["[data-tour=branch]", "[data-tour=mine]"],
        title: t("Your branches"),
        body: t("Available Branches appear here. Open one to see its status and run any actions your role permits."),
      },
      ...(hasBranches ? detailSteps : []),
      {
        id: "next-steps",
        anchors: [],
        title: t("Next steps"),
        body: t("Explore the guides below or manage your language and MCP tokens in Account settings."),
        links,
      },
    ];
  }

  if (!hasBases) {
    return [
      {
        id: "welcome",
        anchors: [],
        title: t("Welcome to db-branch"),
        body: t("Here you can create personal Branches from a Base, copy connection details, extend lifetimes, and save Checkpoints or Reset."),
      },
      {
        id: "no-base",
        anchors: ["[data-tour=no-base]", "[data-tour=portal-get]"],
        title: t("No Base available yet"),
        body: canManageBases
          ? t("No Base with a Snapshot is ready yet. Open the Admin console from your account menu to create a Base (or a sample Base) and take a Snapshot.")
          : t("No Base is available to you yet. Ask an administrator to create a Base, take a Snapshot of it, and give you access."),
      },
      {
        id: "branches",
        anchors: ["[data-tour=branch]", "[data-tour=mine]"],
        title: t("Your branches"),
        body: t("Once a Base is ready and you create a Branch, it appears here. Open a Branch to copy its connection details, extend its TTL, or manage Checkpoints."),
      },
      ...(hasBranches ? detailSteps : []),
      {
        id: "next-steps",
        anchors: [],
        title: t("Next steps"),
        body: t("Explore the guides below or manage your language and MCP tokens in Account settings."),
        links,
      },
    ];
  }

  return [
    {
      id: "welcome",
      anchors: [],
      title: t("Welcome to db-branch"),
      body: t("Here you can create personal Branches from a Base, copy connection details, extend lifetimes, and save Checkpoints or Reset."),
    },
    {
      id: "base",
      anchors: ["[data-tour=base]"],
      interactive: true,
      title: t("Choose a Base"),
      body: t("Pick the Base to copy. A Branch is cloned from a Snapshot of it, so you get the data as it was when the latest Snapshot was taken."),
    },
    {
      id: "name",
      anchors: ["[data-tour=name]"],
      interactive: true,
      title: t("Name your Branch"),
      body: prefix
        ? t("Every name starts with {prefix}, which is fixed for your account. The full name is also the database user name you connect with.", { prefix })
        : t("Pick a short name. The full name is also the database user name you connect with."),
    },
    {
      id: "ttl",
      anchors: ["[data-tour=ttl]"],
      interactive: true,
      title: t("Set the lifetime"),
      body: t("Choose how long the Branch lives. When its TTL runs out it is deleted; you can extend it before then."),
    },
    {
      id: "create",
      anchors: ["[data-tour=create]"],
      interactive: true,
      title: t("Create it"),
      body: t("Press \"Create branch\". Your Branch is ready in a few seconds and opens automatically."),
    },
    ...(hasBranches
      ? detailSteps
      : [
          {
            id: "branches",
            anchors: ["[data-tour=branch]", "[data-tour=mine]"],
            title: t("Your branches"),
            body: t("Branches you create appear here. Open a Branch to copy its connection details, extend its TTL, or manage Checkpoints."),
          },
        ]),
    {
      id: "next-steps",
      anchors: [],
      title: t("Next steps"),
      body: t("You are ready to use your Branch. You can also run queries in the SQL runner or create MCP tokens in Account settings."),
      links,
    },
  ];
}

// userTourRoute returns the Portal route ("/" or a branch page) that a step
// needs when the user moves to it, or null when no navigation is required.
export function userTourRoute(
  stepId: string,
  currentPath: string,
  branches: readonly { name: string; status: string }[],
): string | null {
  if (["welcome", "base", "name", "ttl", "create", "no-base", "no-create", "branches"].includes(stepId)) {
    return currentPath === "/" ? null : "/";
  }
  if (["copy-dsn", "extend", "checkpoints", "reset"].includes(stepId) && !currentPath.startsWith("/branch/")) {
    const target = branches.find((b) => b.status === "ready") ?? branches[0];
    return target ? `/branch/${encodeURIComponent(target.name)}` : null;
  }
  return null;
}

// nextStepAfterEvent returns the next step index when a tour action event fires.
export function nextStepAfterEvent(
  steps: readonly TourStep[],
  currentIndex: number,
  event: "branch-ready" | "dsn-copied" | "branch-extended" | "checkpoint-saved",
): number | null {
  const current = steps[currentIndex];
  if (!current) return null;
  const candidates: readonly string[] | null =
    event === "branch-ready" && ["base", "name", "ttl", "create"].includes(current.id)
      ? ["copy-dsn", "extend", "checkpoints", "reset", "next-steps"]
      : event === "dsn-copied" && current.id === "copy-dsn"
        ? ["extend", "checkpoints", "reset", "next-steps"]
        : event === "branch-extended" && current.id === "extend"
          ? ["checkpoints", "reset", "next-steps"]
          : event === "checkpoint-saved" && current.id === "checkpoints"
            ? ["reset", "next-steps"]
            : null;
  if (!candidates) return null;
  for (const id of candidates) {
    const idx = steps.findIndex((s) => s.id === id);
    if (idx >= 0) return idx;
  }
  return null;
}

export type ResolvedStep = TourStep & { anchor: string };

// resolveSteps keeps the steps whose target exists now, each with the selector to use.
export function resolveSteps(steps: TourStep[], exists: (selector: string) => boolean): ResolvedStep[] {
  const out: ResolvedStep[] = [];
  for (const s of steps) {
    const anchor = s.anchors.find(exists);
    if (anchor) out.push({ ...s, anchor });
  }
  return out;
}

type Box = { top: number; left: number; bottom: number; right: number };
type Size = { width: number; height: number };

const GAP = 12;
const MARGIN = 8;
const PHONE = 480;

// placePopover: below the target if it fits, else above, else pinned to the
// bottom edge; always inside the viewport. No target: centred.
export function placePopover(target: Box | null, size: Size, vp: Size): { top: number; left: number } {
  const clampLeft = (x: number) => Math.max(MARGIN, Math.min(x, vp.width - size.width - MARGIN));
  if (!target) return { top: Math.round((vp.height - size.height) / 2), left: Math.round((vp.width - size.width) / 2) };
  // A phone is too narrow to follow the target sideways: centre the card.
  const left = vp.width <= PHONE ? Math.round((vp.width - size.width) / 2) : clampLeft(target.left);
  if (target.bottom + GAP + size.height <= vp.height - MARGIN) return { top: target.bottom + GAP, left };
  if (target.top - GAP - size.height >= MARGIN) return { top: target.top - GAP - size.height, left };
  return { top: vp.height - size.height - MARGIN, left };
}
