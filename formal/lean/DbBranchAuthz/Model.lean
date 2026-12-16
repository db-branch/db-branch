import DbBranchAuthz.Types

namespace DbBranchAuthz

def Endpoint.isGet : Endpoint → Bool
  | .healthz | .readyz | .tlsPem | .authMethods | .authSession
  | .userList | .userGet
  | .branchList | .branchGet | .branchConfigRead | .branchDSN | .branchCheckpointRead | .branchTunnelConnect
  | .baseList | .baseGet | .basePublic | .baseConfigRead | .baseRefreshRead | .uploadRoom
  | .routeUserRead | .tokenRead | .tunnelList | .accountPreferenceRead | .accountTokenRead
  | .oauthProtectedResource | .oauthProtectedResourceMcp | .oauthAuthServer
  | .oauthAuthorize | .oauthConsentRead
  | .settingRead | .licenseRead | .licenseRenewalRead | .moduleRead | .updateRead
  | .runtimeRead | .runtimeAvailable | .runtimeExtAvailable | .runtimeExtRead | .operationList | .operationGet
  | .eventRead | .capabilityRead | .clusterRead | .nodeMetrics | .nodeStorage | .metricsRead | .usageRead
  | .backupRead | .backupDownload
  | .extPrivateRead | .extPublicRead => true
  | _ => false

def Endpoint.isPreMuxPublic : Endpoint → Bool
  | .healthz | .readyz | .tlsPem | .authMethods
  | .oauthProtectedResource | .oauthProtectedResourceMcp | .oauthAuthServer
  | .oauthRegister | .oauthAuthorize | .oauthToken | .oauthRevoke => true
  | _ => false

def Endpoint.isLogin : Endpoint → Bool
  | .authLogin => true
  | _ => false

def Endpoint.isPublicExt : Endpoint → Bool
  | .extPublicRead | .extPublicWrite => true
  | _ => false

def Endpoint.isSocketOnly : Endpoint → Bool
  | .authReset | .clusterToken | .backupRestore | .moduleRuntimeInstall => true
  | _ => false

/-- Action name as registered in server.go routes() and ext.go (origin/main). -/
def Endpoint.action : Endpoint → String
  | .healthz | .readyz | .tlsPem | .authMethods
  | .oauthProtectedResource | .oauthProtectedResourceMcp | .oauthAuthServer
  | .oauthRegister | .oauthAuthorize | .oauthToken | .oauthRevoke => ""
  | .authLogin => "auth.login"
  | .authSession => "auth.session"
  | .authLogout => "auth.logout"
  | .authPassword => "auth.password"
  | .authReset => "auth.reset"
  | .userList | .userGet => "user.read"
  | .userCreate | .userPatch | .userResetPassword | .userDelete => "user.write"
  | .branchList | .branchGet | .branchConfigRead => "branch.read"
  | .branchDSN => "branch.connect"
  | .branchQuery => "branch.query"
  | .branchTunnelCreate | .branchTunnelConnect => "branch.tunnel"
  | .branchCreate => "branch.create"
  | .branchReset => "branch.reset"
  | .branchDelete => "branch.delete"
  | .branchExtend => "branch.extend"
  | .branchPause => "branch.pause"
  | .branchResume => "branch.resume"
  | .branchCheckpointRead => "branch.checkpoint.read"
  | .branchCheckpointCreate => "branch.checkpoint"
  | .branchCheckpointDelete => "branch.checkpoint.delete"
  | .branchRestore => "branch.restore"
  | .branchUpgrade => "branch.upgrade"
  | .branchFork => "branch.fork"
  | .branchMerge => "branch.merge"
  | .branchRecreate => "branch.recreate"
  | .baseList | .baseGet => "base.read"
  | .basePublic => "base.public"
  | .baseCreate | .baseSample => "base.create"
  | .baseDescribe => "base.describe"
  | .baseReplicas => "base.replicas"
  | .baseConfigRead => "base.config.read"
  | .baseConfigWrite => "base.config"
  | .basePatchAnonymous | .baseSnapshotPatch => "base.publish"
  | .baseDelete => "base.delete"
  | .baseSnapshot => "base.snapshot"
  | .baseMask => "base.mask"
  | .baseStart => "base.start"
  | .baseStop => "base.stop"
  | .baseSQL => "base.sql"
  | .baseLoadPath | .baseLoadUpload => "base.load"
  | .baseRefreshRead => "base.refresh.read"
  | .baseRefreshWrite | .baseRefreshDelete | .baseRefreshRun => "base.refresh"
  | .uploadCreate | .uploadRoom => "base.upload"
  | .baseSnapshotDelete => "base.snapshot.delete"
  | .routeUserRead => "route-user.read"
  | .routeUserWrite => "route-user.write"
  | .routeUserDelete => "route-user.delete"
  | .tokenRead => "token.read"
  | .tokenWrite | .tokenDelete => "token.write"
  | .tunnelList => "tunnel.read"
  | .tunnelRevoke => "tunnel.revoke"
  | .accountPreferenceRead => "account.preference.read"
  | .accountPreferenceWrite => "account.preference.write"
  | .accountTokenRead | .oauthConsentRead => "account.token.read"
  | .accountTokenCreate | .accountTokenDelete | .oauthConsentWrite => "account.token.write"
  | .mcpUse => "mcp.use"
  | .settingRead => "setting.read"
  | .settingWrite => "setting.write"
  | .licenseRead | .licenseRenewalRead => "license.read"
  | .licenseVerify => "license.verify"
  | .licenseWrite | .licenseRenew => "license.write"
  | .moduleRead => "module.read"
  | .moduleInstall | .moduleRuntimeInstall => "module.install"
  | .moduleRemove => "module.remove"
  | .moduleForget => "module.forget"
  | .updateRead => "update.read"
  | .updateCheck => "update.check"
  | .updateApply | .updateCancel => "update.apply"
  | .runtimeRead | .runtimeAvailable | .runtimeExtAvailable | .runtimeExtRead => "runtime.read"
  | .runtimeInstall | .runtimeExtInstall => "runtime.install"
  | .runtimeRemove | .runtimeExtRemove => "runtime.remove"
  | .operationList | .operationGet => "operation.read"
  | .eventRead => "event.read"
  | .capabilityRead => "capability.read"
  | .clusterRead | .nodeMetrics | .nodeStorage => "cluster.read"
  | .metricsRead => "metrics.read"
  | .usageRead => "usage.read"
  | .clusterRemove => "cluster.remove"
  | .clusterToken => "cluster.token"
  | .backupRead => "backup.read"
  | .backupCreate => "backup.create"
  | .backupDownload => "backup.download"
  | .backupRestore => "backup.restore"
  | .extPrivateRead | .extPublicRead => "ext.mod.read"
  | .extPrivateWrite | .extPublicWrite => "ext.mod.write"

/-- HTTP method registered in server.go routes() and outerPatterns. -/
def Endpoint.routeMethod : Endpoint → String
  | .healthz | .readyz | .tlsPem | .authMethods | .authSession
  | .branchList | .branchGet | .branchConfigRead | .branchDSN | .branchCheckpointRead | .branchTunnelConnect
  | .baseList | .baseGet | .basePublic | .baseConfigRead | .baseRefreshRead | .uploadRoom
  | .routeUserRead | .tokenRead | .tunnelList | .accountPreferenceRead | .accountTokenRead
  | .oauthProtectedResource | .oauthProtectedResourceMcp | .oauthAuthServer
  | .oauthAuthorize | .oauthConsentRead
  | .userList | .userGet
  | .settingRead | .licenseRead | .licenseRenewalRead | .moduleRead | .updateRead
  | .runtimeRead | .runtimeAvailable | .runtimeExtAvailable | .runtimeExtRead | .operationList | .operationGet
  | .eventRead | .capabilityRead | .clusterRead | .nodeMetrics | .nodeStorage | .metricsRead | .usageRead
  | .backupRead | .backupDownload
  | .extPrivateRead | .extPublicRead => "GET"
  | .userPatch | .branchExtend | .baseDescribe | .basePatchAnonymous | .baseSnapshotPatch => "PATCH"
  | .authPassword | .baseReplicas | .baseConfigWrite | .baseRefreshWrite
  | .routeUserWrite | .accountPreferenceWrite | .settingWrite | .licenseWrite => "PUT"
  | .branchDelete | .branchCheckpointDelete | .baseDelete | .baseRefreshDelete
  | .baseSnapshotDelete | .routeUserDelete | .userDelete | .tokenDelete | .tunnelRevoke | .accountTokenDelete
  | .moduleRemove | .updateCancel | .runtimeRemove | .runtimeExtRemove | .clusterRemove => "DELETE"
  | _ => "POST"

/-- Route path pattern registered in server.go routes() and outerPatterns. -/
def Endpoint.routePath : Endpoint → String
  | .healthz => "/healthz"
  | .readyz => "/readyz"
  | .tlsPem => "/tls.pem"
  | .authMethods => "/v1/auth/methods"
  | .authLogin => "/v1/auth/login"
  | .authSession => "/v1/auth/session"
  | .authLogout => "/v1/auth/logout"
  | .authPassword => "/v1/auth/password"
  | .authReset => "/v1/auth/reset"
  | .userList | .userCreate => "/v1/users"
  | .userGet | .userPatch | .userDelete => "/v1/users/{id}"
  | .userResetPassword => "/v1/users/{id}/reset-password"
  | .branchList | .branchCreate => "/v1/branches"
  | .branchGet | .branchDelete | .branchExtend => "/v1/branches/{name}"
  | .branchConfigRead => "/v1/branches/{name}/config"
  | .branchDSN => "/v1/branches/{name}/dsn"
  | .branchQuery => "/v1/branches/{name}/query"
  | .branchTunnelCreate => "/v1/branches/{name}/tunnels"
  | .branchTunnelConnect => "/v1/branches/{name}/tunnels/{id}/connect"
  | .branchReset => "/v1/branches/{name}/reset"
  | .branchPause => "/v1/branches/{name}/pause"
  | .branchResume => "/v1/branches/{name}/resume"
  | .branchCheckpointRead | .branchCheckpointCreate => "/v1/branches/{name}/checkpoints"
  | .branchCheckpointDelete => "/v1/branches/{name}/checkpoints/{checkpoint}"
  | .branchRestore => "/v1/branches/{name}/checkpoints/{checkpoint}/restore"
  | .branchUpgrade => "/v1/branches/{name}/upgrade"
  | .branchFork => "/v1/branches/{name}/fork"
  | .branchMerge => "/v1/branches/{name}/merge"
  | .branchRecreate => "/v1/branches/{name}/recreate"
  | .baseList | .baseCreate => "/v1/bases"
  | .baseSample => "/v1/bases/sample"
  | .baseGet | .baseDescribe | .baseDelete => "/v1/bases/{name}"
  | .basePublic => "/v1/public/bases"
  | .baseReplicas => "/v1/bases/{name}/replicas"
  | .baseConfigRead | .baseConfigWrite => "/v1/bases/{name}/config"
  | .basePatchAnonymous => "/v1/bases/{name}/anonymous"
  | .baseSnapshot => "/v1/bases/{name}/snapshots"
  | .baseMask => "/v1/bases/{name}/mask"
  | .baseStart => "/v1/bases/{name}/start"
  | .baseStop => "/v1/bases/{name}/stop"
  | .baseSQL => "/v1/bases/{name}/sql"
  | .baseLoadPath | .baseLoadUpload => "/v1/bases/{name}/load"
  | .baseRefreshRead | .baseRefreshWrite | .baseRefreshDelete => "/v1/bases/{name}/refresh"
  | .baseRefreshRun => "/v1/bases/{name}/refresh/run"
  | .uploadCreate => "/v1/uploads"
  | .uploadRoom => "/v1/uploads/room"
  | .baseSnapshotPatch | .baseSnapshotDelete => "/v1/bases/{name}/snapshots/{snapshot}"
  | .routeUserRead => "/v1/route-users"
  | .routeUserWrite | .routeUserDelete => "/v1/route-users/{name}"
  | .tokenRead | .tokenWrite => "/v1/tokens"
  | .tokenDelete => "/v1/tokens/{id}"
  | .tunnelList => "/v1/tunnels"
  | .tunnelRevoke => "/v1/tunnels/{id}"
  | .accountPreferenceRead | .accountPreferenceWrite => "/v1/account/preferences"
  | .accountTokenRead | .accountTokenCreate => "/v1/account/tokens"
  | .accountTokenDelete => "/v1/account/tokens/{id}"
  | .oauthProtectedResource => "/.well-known/oauth-protected-resource"
  | .oauthProtectedResourceMcp => "/.well-known/oauth-protected-resource/v1/mcp"
  | .oauthAuthServer => "/.well-known/oauth-authorization-server"
  | .oauthRegister => "/oauth/register"
  | .oauthAuthorize => "/oauth/authorize"
  | .oauthToken => "/oauth/token"
  | .oauthRevoke => "/oauth/revoke"
  | .oauthConsentRead | .oauthConsentWrite => "/v1/oauth/consent"
  | .mcpUse => "/v1/mcp"
  | .settingRead => "/v1/settings"
  | .settingWrite => "/v1/settings/{scope}"
  | .licenseRead | .licenseWrite => "/v1/license"
  | .licenseVerify => "/v1/license/verify"
  | .licenseRenewalRead => "/v1/license/renewal"
  | .licenseRenew => "/v1/license/renew"
  | .moduleRead | .moduleInstall => "/v1/modules"
  | .moduleRuntimeInstall => "/v1/modules/runtime"
  | .moduleRemove => "/v1/modules/{name}"
  | .moduleForget => "/v1/modules/{name}/forget"
  | .updateRead | .updateApply | .updateCancel => "/v1/updates"
  | .updateCheck => "/v1/updates/check"
  | .runtimeRead | .runtimeInstall => "/v1/runtimes"
  | .runtimeAvailable => "/v1/runtimes/available"
  | .runtimeRemove => "/v1/runtimes/{engine}/{version}"
  | .runtimeExtAvailable => "/v1/runtimes/{engine}/{version}/extensions/available"
  | .runtimeExtRead | .runtimeExtInstall => "/v1/runtimes/{engine}/{version}/extensions"
  | .runtimeExtRemove => "/v1/runtimes/{engine}/{version}/extensions/{extension}"
  | .operationList => "/v1/operations"
  | .operationGet => "/v1/operations/{id}"
  | .eventRead => "/v1/events"
  | .capabilityRead => "/v1/capabilities"
  | .clusterRead => "/v1/cluster"
  | .nodeMetrics => "/v1/nodes/{name}/metrics"
  | .nodeStorage => "/v1/nodes/{name}/storage"
  | .metricsRead => "/v1/metrics"
  | .usageRead => "/v1/usage"
  | .clusterRemove => "/v1/cluster/nodes/{name}"
  | .clusterToken => "/v1/cluster/token"
  | .backupRead | .backupCreate => "/v1/backups"
  | .backupDownload => "/v1/backups/{file}"
  | .backupRestore => "/v1/backups/restore"
  | .extPrivateRead | .extPrivateWrite | .extPublicRead | .extPublicWrite => "/v1/ext/{name}/{path...}"

/-- Resource kind extracted by strings.Cut(action, "."). -/
def Endpoint.resourceKind : Endpoint → String
  | .healthz | .readyz | .tlsPem | .authMethods
  | .oauthProtectedResource | .oauthProtectedResourceMcp | .oauthAuthServer
  | .oauthRegister | .oauthAuthorize | .oauthToken | .oauthRevoke => ""
  | .authLogin | .authSession | .authLogout | .authPassword | .authReset => "auth"
  | .userList | .userCreate | .userGet | .userPatch | .userResetPassword | .userDelete => "user"
  | .branchList | .branchGet | .branchConfigRead | .branchDSN | .branchQuery | .branchTunnelCreate | .branchTunnelConnect | .branchCreate
  | .branchReset | .branchDelete | .branchExtend | .branchPause | .branchResume
  | .branchCheckpointRead | .branchCheckpointCreate | .branchCheckpointDelete
  | .branchRestore | .branchUpgrade | .branchFork | .branchMerge | .branchRecreate => "branch"
  | .baseList | .baseGet | .basePublic | .baseCreate | .baseSample | .baseDescribe | .baseReplicas
  | .basePatchAnonymous | .baseConfigRead | .baseConfigWrite | .baseDelete | .baseSnapshot | .baseMask | .baseStart | .baseStop
  | .baseSQL | .baseLoadPath | .baseLoadUpload | .baseRefreshRead | .baseRefreshWrite
  | .baseRefreshDelete | .baseRefreshRun | .uploadCreate | .uploadRoom
  | .baseSnapshotPatch | .baseSnapshotDelete => "base"
  | .routeUserRead | .routeUserWrite | .routeUserDelete => "route-user"
  | .tokenRead | .tokenWrite | .tokenDelete => "token"
  | .tunnelList | .tunnelRevoke => "tunnel"
  | .accountPreferenceRead | .accountPreferenceWrite
  | .accountTokenRead | .accountTokenCreate | .accountTokenDelete
  | .oauthConsentRead | .oauthConsentWrite => "account"
  | .mcpUse => "mcp"
  | .settingRead | .settingWrite => "setting"
  | .licenseRead | .licenseVerify | .licenseWrite | .licenseRenewalRead | .licenseRenew => "license"
  | .moduleRead | .moduleInstall | .moduleRuntimeInstall | .moduleRemove | .moduleForget => "module"
  | .updateRead | .updateCheck | .updateApply | .updateCancel => "update"
  | .runtimeRead | .runtimeAvailable | .runtimeInstall | .runtimeRemove
  | .runtimeExtAvailable | .runtimeExtRead | .runtimeExtInstall | .runtimeExtRemove => "runtime"
  | .operationList | .operationGet => "operation"
  | .eventRead => "event"
  | .capabilityRead => "capability"
  | .clusterRead | .nodeMetrics | .nodeStorage | .clusterRemove | .clusterToken => "cluster"
  | .metricsRead => "metrics"
  | .usageRead => "usage"
  | .backupRead | .backupCreate | .backupDownload | .backupRestore => "backup"
  | .extPrivateRead | .extPrivateWrite | .extPublicRead | .extPublicWrite => "ext"

def Endpoint.hasBranchName : Endpoint → Bool
  | .branchGet | .branchConfigRead | .branchDSN | .branchQuery | .branchTunnelCreate | .branchTunnelConnect
  | .branchReset | .branchDelete | .branchExtend | .branchPause | .branchResume
  | .branchCheckpointRead | .branchCheckpointCreate | .branchCheckpointDelete
  | .branchRestore | .branchUpgrade | .branchFork | .branchMerge | .branchRecreate => true
  | _ => false

/-- anonymousAllowed in ownership.go:24-32 and 44-51. -/
def Endpoint.anonymousAllowed : Endpoint → Bool
  | .branchCreate | .branchGet | .branchDSN | .operationGet | .basePublic => true
  | _ => false

/-- allowedBeforePasswordChange in server.go:473-479. -/
def Endpoint.allowedBeforePasswordChange : Endpoint → Bool
  | .authSession | .authLogout | .authPassword => true
  | _ => false

def isAdmin (r : Role) : Bool :=
  r == .localPrincipal || r == .admin || r == .ssoAdmin || r == .scopeFull

def isBranchAction (action : String) : Bool :=
  action == "branch.read" || action == "branch.create" || action == "branch.extend" ||
  action == "branch.delete" || action == "branch.reset" || action == "branch.update" ||
  action == "branch.pause" || action == "branch.resume" ||
  action == "branch.fork" || action == "branch.recreate" ||
  action == "branch.checkpoint.read" || action == "branch.checkpoint" ||
  action == "branch.checkpoint.delete" || action == "branch.checkpoint_delete" ||
  action == "branch.restore" || action == "branch.upgrade" || action == "branch.merge" ||
  action == "branch.connect" || action == "branch.tunnel" || action == "branch.query"

def isDotReadAction (action : String) : Bool :=
  action == "branch.read" || action == "branch.checkpoint.read" ||
  action == "base.read" || action == "base.config.read" || action == "base.refresh.read" ||
  action == "route-user.read" || action == "user.read" || action == "token.read" ||
  action == "tunnel.read" ||
  action == "account.token.read" || action == "account.preference.read" ||
  action == "setting.read" || action == "license.read" ||
  action == "module.read" || action == "update.read" ||
  action == "runtime.read" || action == "operation.read" ||
  action == "event.read" || action == "capability.read" ||
  action == "cluster.read" || action == "metrics.read" || action == "usage.read" ||
  action == "backup.read" || action == "ext.mod.read"

/-- Decision 13 canonicalization: maps legacy aliases to new dot-separated action names. -/
def canonicalAction : String → String
  | "branch.checkpoint_delete" => "branch.checkpoint.delete"
  | "base.snapshot_delete"     => "base.snapshot.delete"
  | a                          => a

/-- branchesAllowed in internal/usecase/token/token.go:286-316 (post-R-02 whitelist). -/
def branchesAllowedList : List String :=
  [ "branch.read", "branch.create", "branch.extend", "branch.delete",
    "branch.reset", "branch.pause", "branch.resume", "branch.update",
    "branch.fork", "branch.recreate", "branch.checkpoint.read",
    "branch.checkpoint", "branch.restore", "branch.checkpoint.delete",
    "branch.checkpoint_delete", "branch.upgrade", "branch.merge",
    "branch.connect", "branch.tunnel", "branch.query",
    "tunnel.read", "tunnel.revoke",
    "base.read", "base.public", "runtime.read", "operation.read",
    "event.read", "capability.read", "metrics.read", "usage.read",
    "account.preference.read", "account.token.read", "mcp.use" ]

/-- token.Scoped.Authorize in internal/usecase/token/token.go:318-329 (post-R-02). -/
def tokenScopedAuthorize (r : Role) (action : String) : Bool :=
  if r != .scopeBranches then
    true
  else
    branchesAllowedList.contains action

/-- Kernel-reducible check for `"scope:"` prefix matching `strings.HasPrefix(r, "scope:")`. -/
def isScopeRole (r : String) : Bool :=
  r.toList.take 6 == ['s', 'c', 'o', 'p', 'e', ':']

/-- personalRoles in internal/usecase/token/token.go:77-88:
    keeps non-admin, non-scope, non-empty owner roles (deduplicated). -/
def personalRoles (roles : List String) : List String :=
  roles.foldl (fun acc r =>
    if r == "" || r == "admin" || isScopeRole r || acc.contains r then
      acc
    else
      acc ++ [r]) []

def scopeRoleName : String → String
  | "branches" => "scope:branches"
  | "full"     => "scope:full"
  | s          => "scope:" ++ s

/-- Roles restored by token.Service.Authenticate for a personal token (token.go:234). -/
def personalTokenRoles (scope : String) (ownerRoles : List String) : List String :=
  scopeRoleName scope :: personalRoles ownerRoles

/-- ownsBranch in internal/interface/httpapi/ownership.go:108-110 (post-F-09):
    only immutable ID match is accepted; unmigrated display-name branches are admin-only. -/
def ownsBranch (_isTokenID : Bool) (rel : OwnerRel) : Bool :=
  match rel with
  | .ownByID => true
  | _ => false

/-- canManageBranch in internal/interface/httpapi/ownership.go:92-103. -/
def canManageBranch (r : Role) (isTokenID : Bool) (rel : OwnerRel) : Bool :=
  if isAdmin r then
    true
  else if r == .anonymous || rel == .noOwner || rel == .unknownBranch || rel == .openBranch then
    false
  else if ownsBranch isTokenID rel then
    true
  else
    rel == .shared

/-- canReadBranch in internal/interface/httpapi/ownership.go:156-158. -/
def canReadBranch (r : Role) (isTokenID : Bool) (rel : OwnerRel) : Bool :=
  rel == .openBranch || canManageBranch r isTokenID rel

/-- ownership.Authorize in internal/interface/httpapi/ownership.go:160-193.
    Returns `(authorized, branchNotFoundInHandler)`. -/
def ownershipAuthorize (r : Role) (isTokenID : Bool) (ep : Endpoint) (rel : OwnerRel) : Bool × Bool :=
  let act := canonicalAction ep.action
  if r == .anonymous then
    match act with
    | "branch.create" | "operation.read" | "base.public" => (true, false)
    | "branch.read" | "branch.connect" =>
      if ep.hasBranchName && rel == .openBranch then (true, false) else (false, false)
    | _ => (false, false)
  else if isAdmin r || ep.resourceKind != "branch" || !ep.hasBranchName || act == "branch.create" then
    (true, ep.hasBranchName && rel == .unknownBranch)
  else if rel == .unknownBranch then
    (true, true)
  else
    match act with
    | "branch.read" | "branch.connect" | "branch.query" =>
      (canReadBranch r isTokenID rel, false)
    | _ =>
      (canManageBranch r isTokenID rel, false)

/-- Full OSS guard + handler authorization (assuming authentication succeeded with validID). -/
def evalGuarded (localFlag : Bool) (isLocalPrincipal : Bool) (isBuiltInAdmin : Bool)
    (validID : Bool) (hasSessionCtx : Bool) (r : Role) (isTokenID : Bool)
    (ep : Endpoint) (rel : OwnerRel) : Decision :=
  if !validID then
    Decision.deny .forbidden
  else if !tokenScopedAuthorize r ep.action then
    Decision.deny .forbidden
  else
    let (ownOK, notFound) := ownershipAuthorize r isTokenID ep rel
    if !ownOK then
      Decision.deny .forbidden
    else if (ep == .authSession || ep == .authPassword) && !hasSessionCtx then
      -- misc.go:358, 388: requires console session cookie (s.current(r))
      Decision.deny .unauthenticated
    else if (ep == .oauthConsentRead || ep == .oauthConsentWrite) && (r == .scopeFull || r == .scopeBranches) then
      -- oauth.go:491 rejects any principal carrying a "scope:*" role with 403
      Decision.deny .forbidden
    else if (ep == .oauthConsentRead || ep == .oauthConsentWrite) && !hasSessionCtx then
      -- oauth.go:495 requires console session cookie (s.current(r))
      Decision.deny .unauthenticated
    else if ep == .authPassword && !isBuiltInAdmin then
      -- misc.go:283-292, 394: checks sess.User == "admin" (not Role!), OSS without PasswordChanger denies
      Decision.deny .managedElsewhere
    else if ep == .accountTokenCreate && (r == .scopeFull || r == .scopeBranches) then
      -- tokens.go:184 rejects any principal carrying a "scope:*" role with 403
      Decision.deny .forbidden
    else if ep == .accountTokenCreate && (isLocalPrincipal || r == .anonymous || isTokenID) then
      -- token.go:65 CreatePersonal rejects "local", "anonymous", and "token:*" with ErrInvalid (400)
      Decision.deny .invalidRequest
    else if ep == .baseLoadPath && !isLocalPrincipal then
      -- uploads.go:87 resolveDump rejects non-upload paths unless principalOf(r).ID == LocalPrincipal.ID
      Decision.deny .invalidRequest
    else if ep.isSocketOnly && !localFlag then
      Decision.deny .socketOnly
    else if notFound then
      Decision.deny .notFound
    else
      Decision.allow

/-- Complete request evaluation modeling Server.Handler(local) + nodeapi.forwardedAPI on origin/main (post-R-05, post-W-22). -/
def evalRequest (req : AuthRequest) : Decision :=
  let ep := req.endpoint
  match req.channel with
  | .socket =>
    -- Handler(true) without forwarding headers: local = true, forwardedIn = false, p = LocalPrincipal ("local", admin)
    -- W-22 (server.go:226, 317): POST /v1/bases/{name}/mask is unrouted unless forwardedFromNode -> 404
    if ep == .baseMask then
      Decision.deny .notFound
    else if ep.isPreMuxPublic || ep.isLogin || ep.isPublicExt then
      Decision.allow
    else
      evalGuarded true true false true false .localPrincipal false ep req.ownerRel
  | .nodeForward =>
    -- nodeapi.forwardedAPI runs OUTSIDE s.API (Handler(true)):
    -- 1. missing/empty/duplicate forwarding headers -> 403 forbidden
    -- 2. socketOnlyRoutes -> 403 socket_only (R-05, even before s.API)
    -- 3. internalMaskTarget routes POST /v1/bases/{name}/mask to guard("base.mask") (W-22)
    match req.authKind with
    | .missingForwardHeaders =>
      Decision.deny .forbidden
    | .malformedForward =>
      if ep.isSocketOnly then
        Decision.deny .socketOnly
      else if ep.isPreMuxPublic || ep.isLogin || ep.isPublicExt then
        Decision.allow
      else
        -- localPrincipal sets p = ext.Principal{} (ID == "") -> AllowAuthenticated denies
        evalGuarded false false false false false .emptyRole false ep req.ownerRel
    | _ =>
      if ep.isSocketOnly then
        Decision.deny .socketOnly
      else if ep.isPreMuxPublic || ep.isLogin || ep.isPublicExt then
        Decision.allow
      else
        let isLoc := req.role == .localPrincipal
        evalGuarded false isLoc false true false req.role req.isTokenID ep req.ownerRel
  | .publicHTTP =>
    -- Handler(false): local = false, wrapped in requireSession (after pre-mux healthz/readyz/tls.pem/authMethods)
    if ep.isPreMuxPublic || ep.isLogin then
      Decision.allow
    else
      match req.authKind with
      | .missingForwardHeaders | .malformedForward =>
        -- Impossible on publicHTTP (forwarding headers stripped)
        Decision.deny .unauthenticated
      | .bearerToken =>
        -- server.go:399: requireSession rejects p.ID == LocalPrincipal.ID ("local") with 401!
        -- ext.go:125: publicExt skips s.guard for valid non-local Bearer callers.
        if req.role == .localPrincipal then
          Decision.deny .unauthenticated
        else if ep == .baseMask then
          -- W-22: POST /v1/bases/{name}/mask is not registered in mux -> 404
          Decision.deny .notFound
        else if ep.isPublicExt then
          Decision.allow
        else
          evalGuarded false false false true false req.role req.isTokenID ep req.ownerRel
      | .none =>
        if ep.isPublicExt then
          Decision.allow
        else if ep.anonymousAllowed then
          evalGuarded false false false true false .anonymous false ep req.ownerRel
        else
          Decision.deny .unauthenticated
      | .sessionCookie =>
        let isBuiltIn := req.role == .admin
        if ep == .branchTunnelConnect then
          -- server.go / tunnels.go: tunnel WebSocket /connect forbids Cookie auth.
          Decision.deny .unauthenticated
        else if ep.isPublicExt then
          match req.sessState with
          | .expired | .revoked | .wrongGen =>
            -- server.go:417: if Auth.Session fails on publicExt, falls back to Anonymous
            Decision.allow
          | .localUserSession =>
            Decision.deny .unauthenticated
          | .csrfBad =>
            if ep.isGet then Decision.allow else Decision.deny .csrfFailed
          | .mustChange =>
            if ep.allowedBeforePasswordChange then Decision.allow else Decision.deny .passwordChangeRequired
          | .valid =>
            Decision.allow
        else
          match req.sessState with
          | .expired | .revoked | .wrongGen | .localUserSession =>
            Decision.deny .unauthenticated
          | .csrfBad =>
            if ep.isGet then
              if ep == .baseMask then Decision.deny .notFound
              else evalGuarded false false isBuiltIn true true req.role req.isTokenID ep req.ownerRel
            else
              Decision.deny .csrfFailed
          | .mustChange =>
            if ep.allowedBeforePasswordChange then
              evalGuarded false false isBuiltIn true true req.role req.isTokenID ep req.ownerRel
            else
              Decision.deny .passwordChangeRequired
          | .valid =>
            if ep == .baseMask then
              Decision.deny .notFound
            else
              evalGuarded false false isBuiltIn true true req.role req.isTokenID ep req.ownerRel

/-- legacyActionAliases + legacyActionAuthorizer in internal/interface/httpapi/access.go:122-143 (W-22). -/
def legacyAliases : String → List String
  | "branch.pause"             => ["branch.update"]
  | "branch.resume"            => ["branch.update"]
  | "branch.update"            => ["branch.pause", "branch.resume"]
  | "branch.checkpoint.delete" => ["branch.checkpoint_delete"]
  | "branch.checkpoint_delete" => ["branch.checkpoint.delete"]
  | "base.snapshot.delete"     => ["base.snapshot_delete"]
  | "base.snapshot_delete"     => ["base.snapshot.delete"]
  | "usage.read"               => ["branch.create"]
  | _                          => []

def legacyActionAuthorize (baseAllow : String → Bool) (action : String) : Bool :=
  baseAllow action || (legacyAliases action).any baseAllow

/-- Parameterized action-level evaluator (used to prove Decision-13 alias equivalence). -/
def evalActionWithWhitelist (r : Role) (isTok : Bool) (action : String) (rel : OwnerRel) : Bool :=
  let act := canonicalAction action
  let scopedOK := tokenScopedAuthorize r act
  let ownOK :=
    if r == .anonymous then
      act == "branch.create" || act == "operation.read" || act == "base.public" ||
      ((act == "branch.read" || act == "branch.connect") && rel == .openBranch)
    else if isAdmin r || !isBranchAction act || act == "branch.create" then
      true
    else if rel == .unknownBranch then
      true
    else if act == "branch.read" || act == "branch.connect" || act == "branch.query" then
      canReadBranch r isTok rel
    else
      canManageBranch r isTok rel
  scopedOK && ownOK

end DbBranchAuthz
