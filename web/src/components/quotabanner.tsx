import { bytes } from "../lib/format";
import { t } from "../lib/i18n";
import { ADMIN } from "../lib/nav";
import type { QuotaWarning } from "../api";

/**
 * QuotaBanner alerts administrators or developers when branch, user, or team
 * disk usage reaches the warning threshold (default 80%) or exceeds 100%.
 */
export function QuotaBanner({ warnings, onGo }: { warnings: QuotaWarning[] | undefined; onGo?: (href: string) => void }) {
  if (!warnings || warnings.length === 0) return null;
  const exceeded = warnings.filter((w) => w.status === "exceeded");
  const top = exceeded[0] ?? warnings[0];
  const bad = exceeded.length > 0;
  const href = `${ADMIN}/usage`;
  return (
    <div className={bad ? "notice-bar notice-bar-bad" : "notice-bar"} role="status">
      <strong>
        {bad
          ? t("Disk quota exceeded ({scope}: {subject})", { scope: top.scope, subject: top.subject })
          : t("Disk quota warning ({scope}: {subject})", { scope: top.scope, subject: top.subject })}
      </strong>{" "}
      <span>
        {bad
          ? t("{used} of {limit} ({pct}%). New branches, forks, and checkpoints are refused until space is freed.", {
              used: bytes(top.used_bytes),
              limit: bytes(top.limit_bytes),
              pct: Math.round(top.usage_percent),
            })
          : t("{used} of {limit} ({pct}%).", {
              used: bytes(top.used_bytes),
              limit: bytes(top.limit_bytes),
              pct: Math.round(top.usage_percent),
            })}
        {warnings.length > 1 ? ` (+${warnings.length - 1} ${t("more")})` : ""}
      </span>{" "}
      {onGo && (
        <a
          href={href}
          onClick={(e) => {
            e.preventDefault();
            onGo(href);
          }}
        >
          {t("Inspect usage")}
        </a>
      )}
    </div>
  );
}
