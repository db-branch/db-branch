import { describe, expect, it } from "vitest";
import type { Capabilities } from "../api";
import { engineDisplayName, engineHasFeature } from "./caps";
import { engineLabel } from "./format";

describe("engine capabilities helpers", () => {
  const caps: Capabilities = {
    version: "0.4.6",
    node: "n1",
    modules: [],
    pages: [],
    engines: {
      mysql: {
        display_name: "MySQL",
        features: { query: true, checkpoints: true, branch_merge: true, upgrade: true, source_dump: true, history_record: true },
      },
      clickhouse: {
        display_name: "ClickHouse",
        features: { query: true, checkpoints: true, branch_merge: false, upgrade: true, source_dump: true, history_record: false },
      },
    },
  };

  it("capabilities から表示名と機能対応状況を判定する", () => {
    expect(engineDisplayName(caps, "clickhouse")).toBe("ClickHouse");
    expect(engineDisplayName(undefined, "mysql")).toBe("MySQL");
    expect(engineDisplayName(undefined, "postgres")).toBe("PostgreSQL");
    expect(engineDisplayName(undefined, "clickhouse")).toBe("clickhouse");

    expect(engineHasFeature(caps, "clickhouse", "query")).toBe(true);
    expect(engineHasFeature(caps, "clickhouse", "branch_merge")).toBe(false);
    expect(engineHasFeature(caps, "clickhouse", "history_record")).toBe(false);
    expect(engineHasFeature(undefined, "clickhouse", "query")).toBeUndefined();
  });

  it("engineLabel は任意の外部エンジン名でも2文字バッジを作る", () => {
    expect(engineLabel("mysql@8.4.13")).toEqual({ engine: "mysql", short: "My", version: "8.4.13" });
    expect(engineLabel("postgres@18.6")).toEqual({ engine: "postgres", short: "Pg", version: "18.6" });
    expect(engineLabel("clickhouse@24.8.1")).toEqual({ engine: "clickhouse", short: "Cl", version: "24.8.1" });
  });
});
