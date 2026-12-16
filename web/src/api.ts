// Thin client for the agent's /v1 API. The session cookie is HttpOnly; the
// CSRF token from login/session is sent on every state-changing request.

export type Branch = {
  name: string;
  status: string;
  status_reason: string | null;
  base: string;
  snapshot: string;
  runtime: string;
  node: string;
  created_at: string;
  expires_at: string | null;
  reset_at: string | null;
  storage: { used: number; referenced: number } | null;
  connection: { host: string; port: number; user: string };
  proxy: { host: string; port: number; user: string } | null;
  operation: { id: string; kind: string } | null;
  owner: string | null;
  owner_name?: string | null;
  id: string;
  access: "private" | "open";
  // record: the branch was created with its changes recorded (history module).
  record?: boolean;
  // checkpoints: the node holding the branch can take checkpoints (own ZFS).
  checkpoints: boolean;
  // base_runtime: the Base's runtime; runtime differs once the Branch is upgraded.
  base_runtime?: string;
  // parent_branch and parent_snapshot are set when the branch was forked from another branch.
  parent_branch?: string | null;
  parent_snapshot?: string | null;
  // stats_updating is true while background optimizer statistics update after a PostgreSQL major upgrade.
  stats_updating?: boolean;
  stats_warning?: string | null;
  // config_warnings holds non-fatal warnings when module options shadow overrides.
  config_warnings?: string[];
  idle_pause?: string | null;
  paused_reason?: string | null;
  last_connected_at?: string | null;
};

// ownerLabel returns the human-readable owner label, falling back to owner id.
export function ownerLabel(b: { owner: string | null; owner_name?: string | null }): string | null {
  return b.owner_name || b.owner;
}

// Checkpoint is a saved state of a branch. line is the line of history it was
// taken on (a restore starts a new one); auto marks those taken before a
// restore; current marks the one the branch's data descends from.
export type Checkpoint = { name: string; created_at: string; size: number; line: number; auto: boolean; current: boolean; warning?: string; runtime?: string };

// Line is a line of a branch's history: a restore starts a new one, branching
// off the checkpoint it restored (from; "reset" is the branch's creation state)
// on line parent. live is the line the branch runs on.
export type Line = { line: number; live: boolean; parent: number | null; from: string };

// CheckpointList is the checkpoints and the structure of their lines; head is
// the checkpoint the branch's data descends from.
export type CheckpointList = { items: Checkpoint[]; lines: Line[]; live: number; head: string | null };

// HistoryTx is one recorded transaction (the paid history module).
export type HistoryTx = {
  gtid: string;
  time: string;
  sql: string;
  truncated: boolean;
  tables: { name: string; inserted: number; updated: number; deleted: number }[];
  inserted: number;
  updated: number;
  deleted: number;
  ddl: boolean;
  file: string;
};
export type HistoryEvents = { line: number; recorded: boolean; items: HistoryTx[]; next_before: string | null; retention: string; from_tx?: string };
export type HistoryStatus = { record_all?: boolean; retention?: string; engines?: string[]; licensed?: boolean; reason?: string; capabilities?: string[] };
export type HistoryRestoreTarget = ({ gtid: string; time?: never } | { time: string; gtid?: never }) & { line?: number };
export type HistoryRestorePreview = {
  dry_run: true;
  line: number;
  base: string;
  base_gtid?: string;
  replay: number;
  gtid: string;
  time: string;
  sql?: string;
};

// SpaceNode and StorageReport: what a node's storage holds (see the API's getNodeStorage).
export type SpaceNode = {
  name: string;
  kind: "filesystem" | "snapshot";
  used: number;
  referenced: number;
  used_by_snapshots?: number;
  origin?: string;
  clones?: string[];
  created: string;
};
export type StorageReport = { node: string; pool: string; pool_size: number; pool_free: number; root: string; nodes: SpaceNode[] };

// QueryResult is what one SQL statement on a branch returned (see the API's queryBranch).
export type QueryResult = { columns?: string[]; rows?: (string | null)[][]; truncated?: boolean; affected?: number; millis: number };

export type Holder = { node: string; state: "held" | "pulling" | "draining" | "skipped"; origin: boolean; reason?: string; distro?: string };

export type Base = {
  name: string;
  runtime: string;
  status: string;
  status_reason: string | null;
  node: string;
  port: number;
  created_at: string;
  latest_snapshot: string | null;
  snapshots: { name: string; created_at: string; public: boolean; mask?: { source: string; source_snapshot: string; masker: string } }[];
  replicas: Record<string, string[]>;
  // replica_nodes: null keeps a copy on every node; a list names the other nodes that do (the base's own node is implied).
  replica_nodes?: string[] | null;
  // state "skipped": wanted but never copied there (PostgreSQL on another OS); reason says why, distro is the node's.
  holders?: Holder[];
  operation: { id: string; kind: string } | null;
  description: string;
  // anonymous: what people without an account may do with the base besides the cluster-wide limits; null inherits those.
  anonymous?: { max_branches: number | null; max_ttl: string | null };
  // config_override is the per-base database configuration override fragment.
  config_override?: string;
  idle_pause?: string | null;
  // can: what the caller may do on this base (per-base rights); absent on older servers.
  can?: Record<string, boolean>;
};

export type ConfigEntry = {
  key: string;
  value: string;
  line: string;
  layer: "fixed" | "profile" | "engine" | "base" | "module" | string;
  line_num?: number;
};

export type ConfigView = {
  engine: string;
  runtime: string;
  engine_override: string;
  base_override: string;
  effective: ConfigEntry[];
  warnings?: string[];
  notice?: string;
};

// PublicBase is a base anyone may branch from, with what may be done now: the limits in force (the stricter of the base's and the cluster's), the anonymous branches it has and how many more fit.
export type PublicBase = {
  name: string;
  runtime: string;
  description: string;
  snapshots: { name: string; created_at: string }[];
  anonymous?: { max_branches: number; max_ttl: string; branches: number; remaining: number };
};

export type BackupFile = { name: string; size: number; taken_at: string };

export type QuotaStatus = "ok" | "warning" | "exceeded";

export type BranchDiskUsage = {
  name: string;
  base: string;
  node: string;
  branch_status: string;
  owner?: string;
  owner_name?: string;
  team?: string;
  written_bytes: number;
  snapshots_bytes: number;
  total_bytes: number;
  limit_bytes: number;
  usage_percent: number;
  status: QuotaStatus;
  created_at: string;
  last_accessed_at: string;
};

export type UserDiskUsage = {
  user: string;
  display_name?: string;
  team?: string;
  branch_count: number;
  written_bytes: number;
  snapshots_bytes: number;
  total_bytes: number;
  limit_bytes: number;
  usage_percent: number;
  status: QuotaStatus;
};

export type TeamDiskUsage = {
  team: string;
  branch_count: number;
  written_bytes: number;
  snapshots_bytes: number;
  total_bytes: number;
  limit_bytes: number;
  usage_percent: number;
  status: QuotaStatus;
};

export type BaseDiskUsage = {
  name: string;
  node_count: number;
  written_bytes: number;
  snapshots_bytes: number;
  total_bytes: number;
  created_at: string;
};

export type QuotaWarning = {
  scope: "branch" | "user" | "team";
  subject: string;
  status: QuotaStatus;
  used_bytes: number;
  limit_bytes: number;
  usage_percent: number;
};

export type CleanupCandidate = {
  name: string;
  base: string;
  node: string;
  owner?: string;
  owner_name?: string;
  team?: string;
  total_bytes: number;
  last_accessed_at: string;
  idle_days: number;
};

export type UsageReport = {
  collected_at: string;
  warn_percent: number;
  hard_limit: boolean;
  by?: string;
  branches: BranchDiskUsage[];
  users: UserDiskUsage[];
  teams: TeamDiskUsage[];
  bases: BaseDiskUsage[];
  warnings: QuotaWarning[];
  cleanup_candidates: CleanupCandidate[];
};

export type Upload = { id: string; name: string; size: number; node: string };

// uploadDump streams a dump file to the node that will use it, reporting
// progress (0..1). fetch() cannot report upload progress, hence XHR.
export function uploadDump(file: File, node: string | undefined, onProgress: (f: number) => void, signal?: AbortSignal, base?: string): Promise<Upload> {
  return new Promise((resolve, reject) => {
    const q = new URLSearchParams({ name: file.name });
    if (node) q.set("node", node);
    if (base) q.set("base", base);
    const xhr = new XMLHttpRequest();
    xhr.open("POST", `/v1/uploads?${q}`);
    xhr.setRequestHeader("Content-Type", "application/octet-stream");
    xhr.setRequestHeader("X-CSRF-Token", csrf);
    xhr.upload.onprogress = (e) => e.lengthComputable && onProgress(e.loaded / e.total);
    xhr.onload = () => {
      let data: { error?: { code?: string; message?: string } } & Partial<Upload> = {};
      try {
        data = JSON.parse(xhr.responseText);
      } catch {
        /* not JSON */
      }
      if (xhr.status === 201) resolve(data as Upload);
      else reject(new ApiError(xhr.status, data.error?.code ?? "error", data.error?.message ?? xhr.statusText));
    };
    xhr.onerror = () => reject(new ApiError(0, "network", "the upload was interrupted"));
    xhr.onabort = () => reject(new ApiError(0, "aborted", "upload cancelled"));
    signal?.addEventListener("abort", () => xhr.abort());
    xhr.send(file);
  });
}

import type { UpgradeResult } from "./lib/upgrade";
import { ApiError, errorText } from "./lib/errors";

export { ApiError };

export type Runtime = {
  runtime: string;
  engine: string;
  version: string;
  builtin?: boolean;
  compatible?: boolean;
  reason_code?: string;
  reason?: string;
  nodes?: string[];
};

export type UpstreamError = { engine: string; code: string; message: string };

export type AvailableRuntimes = {
  items: Runtime[];
  warnings?: string[];
  upstream_errors?: UpstreamError[];
};

export type CompatIssue = {
  kind: "glibc" | "glibcxx" | "cxxabi" | "missing_library" | "missing_symbol" | "wrong_arch";
  binary?: string;
  library?: string;
  required?: string;
  host?: string;
  hint?: string;
};

export type InstalledExtension = {
  name: string;
  version?: string;
  sql_names?: string[];
  preload?: string[];
  restart_required?: boolean;
  affected_instances?: string[];
};

export type AvailableExtension = {
  name: string;
  runtime?: string;
  version?: string;
  description?: string;
  license?: string;
  preload?: boolean;
  installed?: boolean;
  compatible: boolean;
  reason_code?: string;
  reason?: string;
  nodes?: string[];
};

export type AvailableExtensionsReport = {
  items: AvailableExtension[];
  warnings?: string[];
  upstream_errors?: UpstreamError[];
};

export type NodeInstallFailure = {
  node: string;
  distro?: string;
  code: string;
  error: string;
  issues?: CompatIssue[];
  suggestion?: string;
};

export type RuntimeInstallResult = {
  runtime: string;
  extension?: string;
  status: "installed" | "already_installed" | "failed";
  code?: string;
  error?: string;
  issues?: CompatIssue[];
  nodes?: NodeInstallFailure[];
  suggestion?: string;
  preload?: string[];
  restart_required?: string[];
};

export type Operation<R = UpgradeResult> = {
  id: string;
  kind: string;
  target: { resource: string; name: string };
  state: "running" | "succeeded" | "failed";
  node?: string;
  phase?: string;
  error?: string;
  // result: what a branch.upgrade (or a branch.create with a runtime) reports, also when it failed.
  // runtime.install operations also attach RuntimeInstallResult here (see RuntimeInstallOperation).
  result?: R | null;
};

export type RuntimeInstallOperation = Operation<RuntimeInstallResult>;

export type MergeTableSummary = {
  database: string;
  table: string;
  inserted: number;
  updated: number;
  deleted: number;
  ddl?: string;
};

export type MergeConflict = {
  type: string;
  database: string;
  table: string;
  constraint?: string;
  key?: Record<string, unknown>;
  conflicting_target_key?: Record<string, unknown>;
  columns?: string[];
  ancestor_values?: Record<string, unknown>;
  source_values?: Record<string, unknown>;
  target_values?: Record<string, unknown>;
  message?: string;
};

export type MergeResult = {
  branch: string;
  source_line: number;
  source_checkpoint?: string;
  target_line: number;
  ancestor?: string;
  checkpoint?: string;
  dry_run?: boolean;
  status: "dry_run" | "merged" | "conflicted" | "rolled_back" | "failed";
  code?: string;
  inserted: number;
  updated: number;
  deleted: number;
  ddl?: number;
  tables?: MergeTableSummary[];
  total_conflicts?: number;
  truncated?: boolean;
  conflicts?: MergeConflict[];
  error?: string;
};

export type MergeOperation = Omit<Operation, "result"> & { result?: MergeResult | null };

export type BaseRefresh = {
  base: string;
  engine: string;
  source: { host: string; port: number; user: string; password_set: boolean; databases: string[] };
  every: string;
  updated_at: string;
  last_run: { started_at: string; finished_at: string; ok: boolean; error: string | null } | null;
  next_run: string;
  operation: { id: string; kind: string } | null;
};

export type BaseRefreshInput = {
  source: { host: string; port: number; user: string; password: string; databases: string[] };
  every: string;
};

export type ClusterNode = {
  name: string;
  host: string;
  version: string;
  leader: boolean;
  voter: boolean;
  down: boolean;
  last_seen: string | null;
  pool_size: number;
  pool_free: number;
  arc_max_mb: number;
  arc_problem?: string;
  runtimes: string[];
  extensions?: Record<string, InstalledExtension[]>;
  modules?: string[];
  runtime_modules?: string[];
  protocol: number;
  metrics: Metrics | null;
  /** OS facts of the node; "unknown" for what an older node does not report. */
  system?: NodeSystem;
  /** The node's local db-branch uid/gid, and how they differ from the cluster's (absent: they match). */
  service_ids?: ServiceIds;
  id_problem?: string;
};

export type ServiceIds = { uid: number; gid: number };

export type NodeSystem = { arch?: string; distro: string; os: string; kernel: string; zfs: string };

export type Metrics = { time: string; cpu: number; load1: number; mem_total: number; mem_used: number; net_rx: number; net_tx: number; arc: number };

export type ClusterStatus = { mode: "single" | "cluster"; leader: string; protocol: number; service_ids?: ServiceIds; nodes: ClusterNode[] };

export type UpdateCandidate = { version: string; kind: "minor" | "major" | "major0"; requires?: string };
export type NodeUpdate = { state: "pending" | "updating" | "done" | "failed"; from?: string; started_at?: string; finished_at?: string; error?: string };
export type Rollout = {
  id: string;
  target: string;
  modules?: Record<string, string>;
  notes?: string[];
  order: string[];
  nodes: Record<string, NodeUpdate>;
  status: "running" | "done" | "failed" | "canceled";
  error?: string;
  started_at: string;
  finished_at?: string;
};
export type UpdateView = {
  checked_at: string;
  checked_by: string;
  nodes: { name: string; leader: boolean; down: boolean; version: string; modules: Record<string, string>; update?: NodeUpdate }[];
  packages: { name: string; installed: string; mixed?: boolean; available: UpdateCandidate[] }[];
  latest_minor: string;
  rollout: Rollout | null;
};

export type Setting = {
  key: string;
  label: string;
  help?: string;
  type: "string" | "text" | "secret" | "int" | "bool" | "duration";
  default: string;
  // value: empty for a secret, which is write-only; secret_set says whether one is stored.
  value: string;
  secret_set?: boolean;
  // translations: a module's own label and help in other languages.
  translations?: Record<string, { label?: string; help?: string }>;
};
export type SettingScope = { scope: string; title: string; settings: Setting[]; notice?: string; warnings?: string[] };
import type { Renewal } from "./lib/license";
import { finishSignOut, rememberSSO } from "./lib/sso";
import type { Seats } from "./lib/seats";
export type LicenseReport = {
  license: { id: string; customer: string; modules: string[]; max_nodes: number; max_users?: number; expires: string; grace_days: number; plan?: string; billing?: "monthly" | "yearly"; subscription?: string; renew_url?: string };
  state: "valid" | "grace" | "expired" | "over_nodes";
  // free: no key is saved; every paid module works for up to five people, with no end.
  free?: boolean;
  all: boolean;
  modules: string[];
  unavailable: string[];
  offline?: boolean;
  enabled: string[];
  // invalid: why the saved key is not in force (it does not verify, or it is expired past its grace period); the report is then Free.
  invalid?: string;
};
export type ModuleState = {
  requires_license?: boolean;
  beta?: boolean;
  // discontinued: no longer offered; an existing install keeps working and can be disabled.
  discontinued?: boolean;
  kind?: string;
  source?: string;
  repo?: string;
  tag?: string;
  key_id?: string;
  name: string;
  version: string;
  wanted: boolean;
  nodes: { node: string; loaded: string; current: boolean; problem?: string }[];
};

export type APIToken = { id: string; name: string; scope: string; created_at: string; expires_at: string | null; token?: string };

export type CoreUser = {
  id: string;
  email: string;
  name: string;
  kind: "admin" | "user";
  disabled: boolean;
  must_change_password: boolean;
  created_at: string;
  updated_at: string;
};

export type ModulePage = { module: string; path: string; title: string };
export type EngineCap = {
  display_name: string;
  collation_bound?: boolean;
  protocols?: { name: string; primary?: boolean }[];
  features: Record<string, boolean>;
};
export type Capabilities = {
  version: string;
  node: string;
  modules: string[];
  pages: ModulePage[];
  record?: boolean;
  tunnel?: boolean;
  direct_db_access?: boolean;
  engines?: Record<string, EngineCap>;
  warnings?: string[];
};

export type TunnelInfo = {
  id: string;
  branch: string;
  node: string;
  owner_id: string;
  client_ip?: string;
  jit_user?: string;
  state: "pending" | "connected";
  created_at: string;
  connected_at?: string;
  expires_at: string;
  bytes_tx: number;
  bytes_rx: number;
};

let csrf = "";

type UnauthorizedListener = () => void;
const unauthorizedListeners = new Set<UnauthorizedListener>();

// onUnauthorized subscribes to session expiration (401) notifications and
// returns an unsubscribe function.
export function onUnauthorized(fn: UnauthorizedListener): () => void {
  unauthorizedListeners.add(fn);
  return () => void unauthorizedListeners.delete(fn);
}

// notifyUnauthorized clears the cached session state and prompts re-login.
export function notifyUnauthorized(): void {
  current = null;
  csrf = "";
  for (const fn of unauthorizedListeners) fn();
}

export const hasSession = (): boolean => current !== null;

async function call<T>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const headers: Record<string, string> = {};
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (method !== "GET") headers["X-CSRF-Token"] = csrf;
  const res = await fetch(path, { method, headers, body: body === undefined ? undefined : JSON.stringify(body), credentials: "same-origin", signal });
  if (res.status === 204) return undefined as T;
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    if (res.status === 401 && path !== "/v1/auth/login" && current !== null) {
      notifyUnauthorized();
    }
    const e = (data as { error?: { code?: string; message?: string } }).error ?? {};
    throw new ApiError(res.status, e.code ?? "error", e.message ?? res.statusText);
  }
  return data as T;
}

export type Session = {
  user: { id: string; name: string; roles: string[] };
  csrf_token: string;
  can_change_password?: boolean;
  // must_change_password: signed in with an initial password; set a new one first.
  must_change_password?: boolean;
  language?: string;
  admin_tour_seen?: boolean;
  tour_seen?: boolean;
  // branch_prefix is put in front of the branch names this user types on the
  // user page ("" for admins). The server adds it; the page only shows it.
  branch_prefix?: string;
  // can: which console actions the user may do (from the server's authorizer).
  can?: Record<string, boolean>;
};

let current: Session | null = null;

export const currentSession = (): Session | null => current;

// isAdmin tells whether the signed-in user may act for others (owner field,
// everyone's branches).
export const isAdmin = () => !!current?.user.roles.some((r) => r === "admin" || r === "scope:full");

// can tells whether the signed-in user may do action (an older server
// without the list: admins may do everything).
export const can = (action: string) => (current?.can ? !!current.can[action] : isAdmin());

// managesBases: may use the admin console to manage bases (admins and
// maintainers).
// canBase tells whether the caller may do a base action on this base: the
// base's own rights, else the global ones.
export const canBase = (base: { can?: Record<string, boolean> }, action: string) => (base.can && action in base.can ? base.can[action] : can(action));

export const managesBases = () => isAdmin() || can("base.create");

// ssoReturn signs in with the one-time ticket single sign-on leaves in the
// URL (?sso_ticket=), and removes it; it returns the error the provider
// reported (?sso_error=), if any.
export async function ssoReturn(): Promise<{ session?: Session; error?: unknown }> {
  const q = new URLSearchParams(location.search);
  const ticket = q.get("sso_ticket");
  const error = q.get("sso_error");
  if (!ticket && !error) return {};
  q.delete("sso_ticket");
  q.delete("sso_error");
  history.replaceState(null, "", location.pathname + (q.toString() ? `?${q}` : ""));
  if (error) return { error: new ApiError(0, "unknown", error) };
  try {
    return { session: await api.login("sso", ticket!, true) };
  } catch (e) {
    return { error: e };
  }
}

export type LoginMethod = { module: string; label: string; url: string };

export type OAuthConsentInfo = {
  flow: string;
  client_id: string;
  client_name: string;
  client_verified: boolean;
  redirect_uri: string;
  redirect_host: string;
  scope: string;
  resource: string;
  user: { id: string; name: string; roles: string[] };
};

export const api = {
  async session(): Promise<Session> {
    const s = await call<Session>("GET", "/v1/auth/session");
    csrf = s.csrf_token;
    current = s;
    return s;
  },
  async login(username: string, password: string, viaSSO = false): Promise<Session> {
    const s = await call<Session>("POST", "/v1/auth/login", { username, password });
    csrf = s.csrf_token;
    current = s;
    rememberSSO(viaSSO);
    return s;
  },
  loginMethods: () => call<{ items: LoginMethod[] }>("GET", "/v1/auth/methods").then((r) => r.items),
  logout: () => call<void>("POST", "/v1/auth/logout"),
  // signOut ends the session, then calls done. If the server could not record
  // the logout (503) the session is still open, so stay signed in and say why.
  // An SSO user then goes on to the provider's sign-out (see lib/sso).
  signOut: (done: () => void) =>
    call<void>("POST", "/v1/auth/logout").then(
      () => finishSignOut(done),
      (err: unknown) => {
        if (err instanceof ApiError && err.status !== 503) finishSignOut(done);
        else window.alert(errorText(err));
      },
    ),
  changePassword: (current_password: string, new_password: string) =>
    call<void>("PUT", "/v1/auth/password", { current_password, new_password }),

  cluster: () => call<ClusterStatus>("GET", "/v1/cluster"),
  nodeMetrics: (node: string) => call<{ items: Metrics[] }>("GET", `/v1/nodes/${node}/metrics`).then((r) => r.items),
  tokens: () => call<{ items: APIToken[] }>("GET", "/v1/tokens").then((r) => r.items),
  createToken: (t: { name: string; scope: string; ttl?: string }) => call<APIToken>("POST", "/v1/tokens", t),
  revokeToken: (id: string) => call<void>("DELETE", `/v1/tokens/${id}`),
  backups: (node?: string) => call<{ node: string; items: BackupFile[] }>("GET", `/v1/backups${node ? `?node=${encodeURIComponent(node)}` : ""}`),
  takeBackup: (node?: string) => call<BackupFile>("POST", `/v1/backups${node ? `?node=${encodeURIComponent(node)}` : ""}`),
  preferences: () => call<{ language: string; languages: string[]; admin_tour_seen?: boolean; tour_seen?: boolean }>("GET", "/v1/account/preferences"),
  setLanguage: (language: string) => call<{ language: string }>("PUT", "/v1/account/preferences", { language }),
  setPreferences: (p: { language?: string; admin_tour_seen?: boolean; tour_seen?: boolean }) =>
    call<{ language?: string; admin_tour_seen?: boolean; tour_seen?: boolean }>("PUT", "/v1/account/preferences", p),
  myTokens: () => call<{ items: APIToken[] }>("GET", "/v1/account/tokens").then((r) => r.items),
  createMyToken: (t: { name: string; ttl?: string }) => call<APIToken>("POST", "/v1/account/tokens", t),
  revokeMyToken: (id: string) => call<void>("DELETE", `/v1/account/tokens/${id}`),
  users: () => call<{ items: CoreUser[] }>("GET", "/v1/users").then((r) => r.items),
  createUser: (u: { email: string; name?: string; password?: string; must_change_password?: boolean }) =>
    call<{ user: CoreUser; initial_password?: string }>("POST", "/v1/users", u),
  updateUser: (id: string, u: { name?: string; disabled?: boolean; password?: string; must_change_password?: boolean }) =>
    call<CoreUser>("PATCH", `/v1/users/${encodeURIComponent(id)}`, u),
  resetUserPassword: (id: string, must_change_password = true) =>
    call<{ user: CoreUser; password: string }>("POST", `/v1/users/${encodeURIComponent(id)}/reset-password`, { must_change_password }),
  deleteUser: (id: string) => call<void>("DELETE", `/v1/users/${encodeURIComponent(id)}`),
  settings: () => call<{ items: SettingScope[] }>("GET", "/v1/settings").then((r) => r.items),
  putSettings: (scope: string, values: Record<string, string>, clear: string[] = []) =>
    call<SettingScope>("PUT", `/v1/settings/${scope}`, clear.length > 0 ? { values, clear } : { values }),
  license: () => call<{ configured: boolean; report?: LicenseReport; error?: string; renewal?: Renewal; seats?: Seats }>("GET", "/v1/license"),
  checkLicenseNow: () => call<Renewal>("POST", "/v1/license/renew"),
  verifyLicense: (key: string) => call<LicenseReport>("POST", "/v1/license/verify", { key }),
  applyLicense: (key: string) => call<LicenseReport>("PUT", "/v1/license", { key }),
  updates: () => call<UpdateView>("GET", "/v1/updates"),
  checkUpdates: () => call<UpdateView>("POST", "/v1/updates/check"),
  startUpdate: (target: string) => call<Rollout>("POST", "/v1/updates", { target }),
  cancelUpdate: () => call<void>("DELETE", "/v1/updates"),
  modules: () => call<{ items: ModuleState[]; available: Record<string, string>; beta_available?: string[] }>("GET", "/v1/modules"),
  installModule: (name: string) => call<ModuleState>("POST", "/v1/modules", { name }),
  removeModule: (name: string) => call<void>("DELETE", `/v1/modules/${name}`),
  forgetModule: (name: string) => call<void>("POST", `/v1/modules/${encodeURIComponent(name)}/forget`),
  capabilities: () => call<Capabilities>("GET", "/v1/capabilities"),
  branch: (name: string) => call<Branch>("GET", `/v1/branches/${name}`),
  operation: (id: string) => call<Operation>("GET", `/v1/operations/${id}`),
  mergeOperation: (id: string) => call<MergeOperation>("GET", `/v1/operations/${id}`),
  publicBases: () => call<{ items: PublicBase[]; anonymous: { max_ttl: string; max_branches: number; branches?: number; rate_per_hour?: number } }>("GET", "/v1/public/bases"),
  branches: () => call<{ items: Branch[] }>("GET", "/v1/branches").then((r) => r.items),
  upgradeBranch: (name: string, body: { runtime: string; check_only?: boolean; no_rollback?: boolean; force?: boolean }) => call<Operation>("POST", `/v1/branches/${name}/upgrade`, body),
  mergeBranch: (
    name: string,
    body: { source_line?: number; checkpoint?: string; dry_run?: boolean; tables?: string[]; allow_ddl?: boolean; ignore_triggers?: boolean },
  ) => call<MergeOperation>("POST", `/v1/branches/${encodeURIComponent(name)}/merge`, body),
  createBranch: (b: { name: string; base: string; ttl?: string; init_sql?: string; owner?: string; access?: string; record?: boolean; runtime?: string; idle_pause?: string | null }) => call<Operation>("POST", "/v1/branches", b),
  forkBranch: (source: string, b: { name: string; checkpoint?: string; at?: string; gtid?: string; before?: boolean; line?: number; clean?: boolean; init_sql?: string; ttl?: string; owner?: string; access?: string; record?: boolean; idle_pause?: string | null }) =>
    call<Operation>("POST", `/v1/branches/${encodeURIComponent(source)}/fork`, b),
  forkBranchPreview: (source: string, b: { at?: string; gtid?: string; before?: boolean; line?: number }) =>
    call<HistoryRestorePreview>("POST", `/v1/branches/${encodeURIComponent(source)}/fork`, { ...b, dry_run: true }),
  recreateBranch: (name: string) => call<Operation>("POST", `/v1/branches/${name}/recreate`),
  resetBranch: (name: string) => call<Operation>("POST", `/v1/branches/${name}/reset`),
  query: (name: string, sql: string, maxRows?: number, database?: string, signal?: AbortSignal) =>
    call<QueryResult>("POST", `/v1/branches/${name}/query`, database ? { sql, max_rows: maxRows, database } : { sql, max_rows: maxRows }, signal),
  pauseBranch: (name: string) => call<Operation>("POST", `/v1/branches/${name}/pause`),
  resumeBranch: (name: string) => call<Operation>("POST", `/v1/branches/${name}/resume`),
  deleteBranch: (name: string) => call<Operation>("DELETE", `/v1/branches/${name}`),
  checkpoints: (name: string) => call<{ items: Checkpoint[] }>("GET", `/v1/branches/${name}/checkpoints`).then((r) => r.items),
  checkpointGraph: (name: string) => call<CheckpointList>("GET", `/v1/branches/${name}/checkpoints`),
  historyStatus: (node?: string) => call<HistoryStatus>("GET", `/v1/ext/history/status${node ? `?node=${encodeURIComponent(node)}` : ""}`),
  historyEvents: (name: string, line: number, limit = 200, before?: string) =>
    call<HistoryEvents>("GET", `/v1/ext/history/branches/${name}/events?line=${line}&limit=${limit}${before ? `&before=${encodeURIComponent(before)}` : ""}`),
  historyRestorePreview: (name: string, to: HistoryRestoreTarget) =>
    call<HistoryRestorePreview>("POST", `/v1/ext/history/branches/${name}/restore`, { ...to, dry_run: true }),
  historyRestore: (name: string, to: HistoryRestoreTarget) => call<Operation>("POST", `/v1/ext/history/branches/${name}/restore`, to),
  createCheckpoint: (name: string, checkpoint?: string) => call<Checkpoint>("POST", `/v1/branches/${name}/checkpoints`, { name: checkpoint ?? "" }),
  restoreCheckpoint: (name: string, checkpoint: string) => call<Operation>("POST", `/v1/branches/${name}/checkpoints/${checkpoint}/restore`),
  deleteCheckpoint: (name: string, checkpoint: string) => call<void>("DELETE", `/v1/branches/${name}/checkpoints/${checkpoint}`),
  extendBranch: (name: string, ttl: string) => call<Branch>("PATCH", `/v1/branches/${name}`, { ttl }),
  setBranchIdlePause: (name: string, idle_pause: string | null) => call<Branch>("PATCH", `/v1/branches/${encodeURIComponent(name)}`, { idle_pause }),
  dsn: (name: string, via?: "proxy") => call<{ dsn: string }>("GET", `/v1/branches/${name}/dsn${via ? "?via=proxy" : ""}`).then((r) => r.dsn),

  bases: () => call<{ items: Base[] }>("GET", "/v1/bases").then((r) => r.items),
  createBase: (b: { name: string; runtime: string; dump?: string; node?: string; description?: string; replica_nodes?: string[] | null }) => call<Operation>("POST", "/v1/bases", b),
  createSampleBase: (b: { engine?: string; runtime?: string; name?: string; node?: string; replica_nodes?: string[] | null }) => call<Operation>("POST", "/v1/bases/sample", b),
  deleteBase: (name: string) => call<Operation>("DELETE", `/v1/bases/${name}`),
  snapshotBase: (name: string) => call<Operation>("POST", `/v1/bases/${name}/snapshots`),
  describeBase: (name: string, description: string) => call<Base>("PATCH", `/v1/bases/${name}`, { description }),
  setBaseIdlePause: (name: string, idle_pause: string | null) => call<Base>("PATCH", `/v1/bases/${encodeURIComponent(name)}`, { idle_pause }),
  loadBase: (name: string, dump: string, snapshot: boolean) => call<Operation>("POST", `/v1/bases/${name}/load`, { dump, snapshot }),
  uploadRoom: (node?: string, base?: string) => {
    const q = new URLSearchParams();
    if (node) q.set("node", node);
    if (base) q.set("base", base);
    const qs = q.toString();
    return call<{ node: string; max_bytes: number; reason: "limit" | "pool" }>("GET", `/v1/uploads/room${qs ? `?${qs}` : ""}`);
  },
  baseSQL: (name: string, sql: string) => call<void>("POST", `/v1/bases/${name}/sql`, { sql }),
  // setBaseAnonymous changes only the keys given; null inherits the cluster-wide setting.
  setBaseAnonymous: (name: string, b: { max_branches?: number | null; max_ttl?: string | null }) => call<Base>("PATCH", `/v1/bases/${name}/anonymous`, b),
  setSnapshotPublic: (name: string, snapshot: string, pub: boolean) => call<Base>("PATCH", `/v1/bases/${name}/snapshots/${snapshot}`, { public: pub }),
  // baseRefresh is the base's refresh schedule, or null when it has none.
  baseRefresh: (name: string) =>
    call<BaseRefresh>("GET", `/v1/bases/${name}/refresh`).catch((e: unknown) => {
      if (e instanceof ApiError && e.status === 404) return null;
      throw e;
    }),
  setBaseRefresh: (name: string, input: BaseRefreshInput) => call<BaseRefresh>("PUT", `/v1/bases/${name}/refresh`, input),
  clearBaseRefresh: (name: string) => call<void>("DELETE", `/v1/bases/${name}/refresh`),
  runBaseRefresh: (name: string) => call<Operation>("POST", `/v1/bases/${name}/refresh/run`),
  setBaseReplicas: (name: string, replicaNodes: string[] | null) => call<Base>("PUT", `/v1/bases/${name}/replicas`, { replica_nodes: replicaNodes }),
  getBaseConfig: (name: string) => call<ConfigView>("GET", `/v1/bases/${encodeURIComponent(name)}/config`),
  putBaseConfig: (name: string, config_override: string) => call<ConfigView>("PUT", `/v1/bases/${encodeURIComponent(name)}/config`, { config_override }),
  getBranchConfig: (name: string) => call<ConfigView>("GET", `/v1/branches/${encodeURIComponent(name)}/config`),
  deleteSnapshot: (name: string, snapshot: string) => call<void>("DELETE", `/v1/bases/${name}/snapshots/${snapshot}`),

  runtimes: () => call<{ items: Runtime[] }>("GET", "/v1/runtimes").then((r) => r.items),
  usage: (params?: { by?: string; sort?: string; order?: string; stale_days?: number }) => {
    const q = new URLSearchParams();
    if (params?.by) q.set("by", params.by);
    if (params?.sort) q.set("sort", params.sort);
    if (params?.order) q.set("order", params.order);
    if (params?.stale_days) q.set("stale_days", String(params.stale_days));
    const qs = q.toString();
    return call<UsageReport>("GET", `/v1/usage${qs ? `?${qs}` : ""}`);
  },
  nodeStorage: (node: string) => call<StorageReport>("GET", `/v1/nodes/${encodeURIComponent(node)}/storage`),
  availableRuntimesReport: (params?: { engine?: string; series?: string }) => {
    const q = new URLSearchParams();
    if (params?.engine) q.set("engine", params.engine);
    if (params?.series) q.set("series", params.series);
    const qs = q.toString();
    return call<AvailableRuntimes>("GET", `/v1/runtimes/available${qs ? `?${qs}` : ""}`);
  },
  availableRuntimes: () => api.availableRuntimesReport().then((r) => r.items),
  installRuntime: (runtime: string) => call<Operation>("POST", "/v1/runtimes", { runtime }),
  removeRuntime: (runtime: string) => call<void>("DELETE", `/v1/runtimes/${runtime.replace("@", "/")}`),
  runtimeExtensions: (runtime: string) =>
    call<{ items: InstalledExtension[] }>("GET", `/v1/runtimes/${runtime.replace("@", "/")}/extensions`).then((r) => r.items),
  availableRuntimeExtensions: (runtime: string) =>
    call<AvailableExtensionsReport>("GET", `/v1/runtimes/${runtime.replace("@", "/")}/extensions/available`),
  installRuntimeExtension: (runtime: string, extension: string) =>
    call<Operation>("POST", `/v1/runtimes/${runtime.replace("@", "/")}/extensions`, { extension }),
  removeRuntimeExtension: (runtime: string, extension: string) =>
    call<void>("DELETE", `/v1/runtimes/${runtime.replace("@", "/")}/extensions/${encodeURIComponent(extension)}`),
  operations: () => call<{ items: Operation[] }>("GET", "/v1/operations").then((r) => r.items),
  oauthConsent: (flow: string) => call<OAuthConsentInfo>("GET", `/v1/oauth/consent?flow=${encodeURIComponent(flow)}`),
  oauthDecide: (flow: string, decision: "approve" | "deny") =>
    call<{ redirect_to: string }>("POST", "/v1/oauth/consent", { flow, decision }),
  tunnels: (branch?: string) =>
    call<{ items: TunnelInfo[] }>("GET", `/v1/tunnels${branch ? `?branch=${encodeURIComponent(branch)}` : ""}`).then((r) => r.items),
  revokeTunnel: (id: string) => call<{ revoked: boolean }>("DELETE", `/v1/tunnels/${encodeURIComponent(id)}`),
};
