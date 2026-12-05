import type { AuthFallback } from "../lib/authfallback";
import { t } from "../lib/i18n";
import { ADMIN } from "../lib/nav";

/** AuthFallbackBanner tells an administrator who got in on the built-in login why, and where to repair it. */
export function AuthFallbackBanner({ state, onGo }: { state: AuthFallback | null; onGo: (href: string) => void }) {
  if (!state) return null;
  const href = `${ADMIN}/modules`;
  return (
    <div className="notice-bar" role="status">
      <span>
        {state.reason === "free"
          ? t("The saved licence key is not valid, so db-branch runs as Free (up to 5 people): {why}", { why: state.why })
          : state.reason === "licence"
            ? t("The auth module is stopped because the licence is not valid. You are signed in with the built-in login.")
            : `${state.problem} ${t("You are signed in with the built-in login.")}`}
      </span>{" "}
      <a
        href={href}
        onClick={(e) => {
          e.preventDefault();
          onGo(href);
        }}
      >
        {t("Open the licence")}
      </a>
    </div>
  );
}
