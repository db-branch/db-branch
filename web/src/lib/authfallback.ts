import type { ModuleState } from "../api";
import { parseExpiredInvalid } from "./license";

// When the auth module cannot run (its licence does not verify, or it reports
// a problem), the console is reached with the built-in admin's password alone.
// The administrator is told, and where to repair it.

export type AuthFallback = { reason: "free"; why: string } | { reason: "licence" } | { reason: "module"; problem: string };

/** authFallback decides whether to show the notice: null when the auth module is fine or not in the cluster. */
export function authFallback(lic: { configured: boolean; error?: string; report?: { invalid?: string } } | undefined, mods: ModuleState[] | undefined): AuthFallback | null {
  // A saved key that is invalid (other than expired, which LicenseExpiryBanner reports) is not in force: the cluster runs as Free.
  if (lic?.configured && lic.report?.invalid && !parseExpiredInvalid(lic.report.invalid)) return { reason: "free", why: lic.report.invalid };
  const auth = mods?.find((m) => m.name === "auth" && m.wanted);
  if (!auth) return null;
  if (lic?.configured && lic.error) return { reason: "licence" };
  const problem = auth.nodes.find((n) => n.problem)?.problem;
  return problem ? { reason: "module", problem } : null;
}
