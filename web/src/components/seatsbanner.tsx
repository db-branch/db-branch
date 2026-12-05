import { t } from "../lib/i18n";
import { ADMIN } from "../lib/nav";
import type { SeatsBannerState } from "../lib/seats";

/**
 * SeatsBanner warns an administrator that the licence's seats are used up. It
 * never says anyone is locked out: only a new person is refused.
 */
export function SeatsBanner({ state, onGo }: { state: SeatsBannerState | null; onGo: (href: string) => void }) {
  if (!state) return null;
  const href = `${ADMIN}/modules#license`;
  return (
    <div className="notice-bar" role="status">
      <strong>{t("People {used} / {limit}", { used: state.used, limit: state.limit })}</strong>{" "}
      <span>
        {state.kind === "over"
          ? t("More people signed in during the last {days} days than the licence allows. People who already signed in keep their access; a new person cannot be added.", { days: state.days })
          : t("All seats are used. A new person cannot be added until someone drops out of the last {days} days, or the licence has more seats. People who already signed in keep their access.", { days: state.days })}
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
