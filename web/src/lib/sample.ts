// Selecting the default runtime for a sample Base (MySQL 8.0 / MariaDB 11.4 / PostgreSQL 18)
// so a Branch created from it can immediately try Branch -> Upgrade.

export type SampleEngine = "mysql" | "mariadb" | "postgres";

export type SampleRuntimeChoice = {
  runtime: string;
  installed: boolean;
};

type VersionParts = [number, number, number, number];

function parseParts(runtime: string): { engine: string; v: VersionParts } {
  const [engine, version = ""] = runtime.split("@");
  const nums = version
    .split("-")[0]
    .split(".")
    .map((n) => parseInt(n, 10) || 0);
  return { engine, v: [nums[0] ?? 0, nums[1] ?? 0, nums[2] ?? 0, nums[3] ?? 0] };
}

function cmpVersion(a: string, b: string): number {
  const pa = parseParts(a).v;
  const pb = parseParts(b).v;
  for (let i = 0; i < 4; i++) {
    if (pa[i] !== pb[i]) return pa[i] < pb[i] ? -1 : 1;
  }
  return 0;
}

export function isSampleRuntimeSuitable(runtime: string): boolean {
  const [engine, version = ""] = runtime.split("@");
  if (engine === "mysql") return version !== "" && !version.startsWith("5.");
  if (engine === "mariadb" || engine === "postgres") return version !== "";
  return false;
}

export function runtimeSeries(runtime: string): string {
  const { engine, v } = parseParts(runtime);
  if (engine === "mysql" || engine === "mariadb") return `${v[0]}.${v[1]}`;
  if (engine === "postgres") return v[0] >= 10 ? `${v[0]}` : `${v[0]}.${v[1]}`;
  return "";
}

export function defaultSampleSeries(engine: SampleEngine): string {
  if (engine === "mysql") return "8.0";
  if (engine === "mariadb") return "11.4";
  return "18";
}

function newestMatch(list: string[], engine: SampleEngine, series: string): string | null {
  let best: string | null = null;
  for (const r of list) {
    if (!r.startsWith(`${engine}@`) || !isSampleRuntimeSuitable(r)) continue;
    if (series && runtimeSeries(r) !== series) continue;
    if (!best || cmpVersion(best, r) < 0) best = r;
  }
  return best;
}

// pickSampleRuntime mirrors domain.ResolveSampleRuntime: prefers an installed
// suitable runtime in the default series (MySQL 8.0 / PostgreSQL 18), then the
// newest patch of that series in the catalog, falling back only when absent.
export function pickSampleRuntime(engine: SampleEngine, installed: string[], available: string[]): SampleRuntimeChoice {
  const series = defaultSampleSeries(engine);
  const hitInstalled = newestMatch(installed, engine, series);
  if (hitInstalled) return { runtime: hitInstalled, installed: true };
  const hitAvail = newestMatch(available, engine, series);
  if (hitAvail) return { runtime: hitAvail, installed: false };
  const fallbackInstalled = newestMatch(installed, engine, "");
  if (fallbackInstalled) return { runtime: fallbackInstalled, installed: true };
  const fallbackAvail = newestMatch(available, engine, "");
  if (fallbackAvail) return { runtime: fallbackAvail, installed: false };
  return { runtime: "", installed: false };
}

export function sampleRuntimeLabel(engine: SampleEngine, choice: SampleRuntimeChoice): string {
  if (choice.runtime) return choice.runtime;
  if (engine === "mysql") return "MySQL 8.0";
  if (engine === "mariadb") return "MariaDB 11.4";
  return "PostgreSQL 18";
}
