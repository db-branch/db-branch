// How a subscription licence and its automatic renewal read in the console.
import { t } from "./i18n";

/** The leader's view of renewing the saved key (GET /v1/license, "renewal"). */
export type Renewal = {
  enabled: boolean;
  last_attempt?: string;
  last_result?: "renewed" | "not_yet" | "inactive" | "error" | "unknown";
  message?: string;
  next_attempt?: string;
};

/** billingLabel: "Monthly" / "Yearly"; "" for a key bought once. */
export function billingLabel(billing?: string): string {
  return billing === "monthly" ? "Monthly" : billing === "yearly" ? "Yearly" : "";
}

/** resultLabel is the English text (translated by the caller) for a renewal result. */
export function resultLabel(result?: string): string {
  switch (result) {
    case "renewed":
      return "Renewed";
    case "not_yet":
      return "No newer key yet";
    case "inactive":
      return "Subscription not active";
    case "error":
      return "Failed";
    case "unknown":
      return "Unknown";
    default:
      return "";
  }
}

export type RenewalInfo = {
  /** The key can be renewed online (it carries a subscription). */
  subscribed: boolean;
  /** license.auto_renew is on for such a key. */
  auto: boolean;
  /** Show "Check now". */
  canCheck: boolean;
  next?: string;
  last?: string;
  result?: string;
  message?: string;
  /** The last attempt failed or the subscription is not active. */
  warn: boolean;
};

/**
 * renewalInfo decides what the License card shows. mayCheck: the user may
 * change the licence (the console hides the button otherwise).
 */
export function renewalInfo(license: { subscription?: string }, renewal: Renewal | undefined, mayCheck: boolean): RenewalInfo {
  const subscribed = !!license.subscription;
  const auto = subscribed && (renewal?.enabled ?? true);
  const result = renewal?.last_result || undefined;
  return {
    subscribed,
    auto,
    canCheck: auto && mayCheck,
    next: auto ? renewal?.next_attempt : undefined,
    last: renewal?.last_attempt,
    result,
    message: renewal?.message,
    warn: result === "inactive" || result === "error",
  };
}

const DAY_MS = 24 * 60 * 60 * 1000;
export const EXPIRY_WARN_DAYS = 30;

export type LicenseExpiryInput = {
  license: { expires: string; grace_days: number; subscription?: string };
  state: string;
  free?: boolean;
  invalid?: string;
};

export type LicenseExpiryInfo =
  | { kind: "none" }
  | { kind: "valid"; expires: string; daysLeft: number; soon: boolean }
  | { kind: "grace"; expires: string; graceUntil: string; daysLeft: number }
  | { kind: "expired"; expires?: string; reason?: string };

export type LicenseBannerState =
  | { kind: "soon"; expires: string; daysLeft: number; subscribed: boolean; autoRenew: boolean }
  | { kind: "grace"; expires: string; graceUntil: string; daysLeft: number; subscribed: boolean; autoRenew: boolean }
  | { kind: "expired"; expires?: string; subscribed: boolean; autoRenew: boolean };

/** parseExpiredInvalid detects an expired-key reason emitted by GET /v1/license. */
export function parseExpiredInvalid(invalid?: string): { expires?: string } | null {
  if (!invalid) return null;
  const m = invalid.match(/^licen[cs]e\b.*\bexpired(?:\s+on\s+(\d{4}-\d{2}-\d{2}))?/i);
  if (!m) return null;
  return { expires: m[1] || undefined };
}

function daysRemaining(targetMs: number, now: number): number {
  const left = targetMs - now;
  return left > 0 ? Math.ceil(left / DAY_MS) : 0;
}

/** licenseExpiry computes the expiry state, date, and remaining days for a LicenseReport. */
export function licenseExpiry(report: LicenseExpiryInput | undefined, now = Date.now()): LicenseExpiryInfo | null {
  if (!report) return null;
  const expiredInvalid = report.free ? parseExpiredInvalid(report.invalid) : null;
  if (expiredInvalid) {
    return { kind: "expired", expires: expiredInvalid.expires, reason: report.invalid };
  }
  if (report.state === "expired") {
    return { kind: "expired", expires: report.license.expires || undefined };
  }
  if (report.free) {
    return { kind: "none" };
  }
  const expiresMs = Date.parse(report.license.expires);
  if (Number.isNaN(expiresMs)) return null;
  if (new Date(expiresMs).getUTCFullYear() >= 9999 && report.state === "valid") {
    return { kind: "none" };
  }
  if (report.state === "grace") {
    const graceDays = Math.max(0, report.license.grace_days || 0);
    const graceUntilMs = expiresMs + graceDays * DAY_MS;
    return {
      kind: "grace",
      expires: report.license.expires,
      graceUntil: new Date(graceUntilMs).toISOString(),
      daysLeft: daysRemaining(graceUntilMs, now),
    };
  }
  const daysLeft = daysRemaining(expiresMs, now);
  return {
    kind: "valid",
    expires: report.license.expires,
    daysLeft,
    soon: daysLeft <= EXPIRY_WARN_DAYS,
  };
}

/** licenseBanner returns a top-banner state only for admins when action/attention is needed. */
export function licenseBanner(
  current: { report?: LicenseExpiryInput; renewal?: Renewal } | undefined,
  canAdmin: boolean,
  now = Date.now(),
): LicenseBannerState | null {
  if (!canAdmin || !current?.report) return null;
  const expiry = licenseExpiry(current.report, now);
  if (!expiry) return null;
  const subscribed = !!current.report.license.subscription;
  const autoRenew = subscribed && (current.renewal?.enabled ?? true);
  if (expiry.kind === "valid" && expiry.soon) {
    return { kind: "soon", expires: expiry.expires, daysLeft: expiry.daysLeft, subscribed, autoRenew };
  }
  if (expiry.kind === "grace") {
    return { kind: "grace", expires: expiry.expires, graceUntil: expiry.graceUntil, daysLeft: expiry.daysLeft, subscribed, autoRenew };
  }
  if (expiry.kind === "expired") {
    return { kind: "expired", expires: expiry.expires, subscribed, autoRenew };
  }
  return null;
}

/** daysLeftText formats a day count in the active console language. */
export function daysLeftText(days: number): string {
  return days === 1 ? t("{n} day left", { n: 1 }) : t("{n} days left", { n: days });
}

/** renewalHintText returns a one-line renewal instruction based on auto-renew status. */
export function renewalHintText(autoRenew: boolean): string {
  return autoRenew
    ? t("Subscription keys renew automatically (you can also use Check now), or paste a new key below.")
    : t("Obtain a renewed key from your purchase or invoice email and paste it below.");
}
