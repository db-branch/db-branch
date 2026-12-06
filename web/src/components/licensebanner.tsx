import { formatDate } from "../lib/format";
import { t } from "../lib/i18n";
import { daysLeftText, type LicenseBannerState } from "../lib/license";
import { ADMIN } from "../lib/nav";

/**
 * LicenseExpiryBanner warns administrators when the cluster's license is
 * expiring within 30 days, in its grace period, or expired. Never shown to non-admins.
 */
export function LicenseExpiryBanner({ state, onGo }: { state: LicenseBannerState | null; onGo: (href: string) => void }) {
  if (!state) return null;
  const href = `${ADMIN}/modules#license`;
  const isBad = state.kind === "expired";
  return (
    <div className={`notice-bar${isBad ? " notice-bar-bad" : ""}`} role={isBad ? "alert" : "status"}>
      {state.kind === "soon" && (
        <>
          <strong>{t("License expires soon")}</strong>{" "}
          <span>
            {t("Expires on {date} ({left}).", { date: formatDate(state.expires), left: daysLeftText(state.daysLeft) })}{" "}
            {state.autoRenew
              ? t("Subscription keys renew automatically, or paste a new key.")
              : t("Obtain a renewed key and paste it.")}
          </span>
        </>
      )}
      {state.kind === "grace" && (
        <>
          <strong>{t("License expired (grace period)")}</strong>{" "}
          <span>
            {t("Grace period until {date} ({left}). After that, paid features beyond Free stop (databases do not stop).", {
              date: formatDate(state.graceUntil),
              left: daysLeftText(state.daysLeft),
            })}
          </span>
        </>
      )}
      {state.kind === "expired" && (
        <>
          <strong>{t("License expired")}</strong>{" "}
          <span>
            {t("Paid features beyond Free have stopped and the cluster runs as Free (databases do not stop).")} {t("Obtain a renewed key and paste it.")}
          </span>
        </>
      )}{" "}
      <a
        href={href}
        onClick={(e) => {
          e.preventDefault();
          onGo(href);
        }}
      >
        {t("Open the license")}
      </a>
    </div>
  );
}
