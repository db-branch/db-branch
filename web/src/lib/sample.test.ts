import { describe, expect, it } from "vitest";
import { isSampleRuntimeSuitable, pickSampleRuntime, runtimeSeries, sampleRuntimeLabel } from "./sample";

describe("isSampleRuntimeSuitable", () => {
  it("excludes MySQL 5.x and allows MySQL 8+ and PostgreSQL", () => {
    expect(isSampleRuntimeSuitable("mysql@5.7.44")).toBe(false);
    expect(isSampleRuntimeSuitable("mysql@8.0.46")).toBe(true);
    expect(isSampleRuntimeSuitable("mysql@8.4.13")).toBe(true);
    expect(isSampleRuntimeSuitable("mariadb@11.4.14")).toBe(true);
    expect(isSampleRuntimeSuitable("postgres@18.7")).toBe(true);
    expect(isSampleRuntimeSuitable("clickhouse@25.3.1")).toBe(false);
  });
});

describe("runtimeSeries", () => {
  it("returns series strings for MySQL and PostgreSQL", () => {
    expect(runtimeSeries("mysql@8.0.46")).toBe("8.0");
    expect(runtimeSeries("mysql@8.4.13-custom")).toBe("8.4");
    expect(runtimeSeries("mariadb@11.4.14")).toBe("11.4");
    expect(runtimeSeries("postgres@18.7")).toBe("18");
    expect(runtimeSeries("postgres@19.0")).toBe("19");
  });
});

describe("pickSampleRuntime", () => {
  it("prefers MySQL 8.0 and PostgreSQL 18 from catalog even when 8.4 or 19 are installed", () => {
    expect(pickSampleRuntime("mysql", ["mysql@5.7.44", "mysql@8.4.13"], ["mysql@9.6.0", "mysql@8.4.13", "mysql@8.0.43", "mysql@8.0.46"])).toEqual({
      runtime: "mysql@8.0.46",
      installed: false,
    });
    expect(pickSampleRuntime("mysql", ["mysql@5.7.44"], ["mysql@8.4.13", "mysql@8.4.13.1"])).toEqual({
      runtime: "mysql@8.4.13.1",
      installed: false,
    });
    expect(pickSampleRuntime("postgres", ["postgres@19.0"], ["postgres@19.0", "postgres@18.6", "postgres@18.7"])).toEqual({
      runtime: "postgres@18.7",
      installed: false,
    });
  });

  it("reuses an already-installed runtime in the default series", () => {
    expect(pickSampleRuntime("mysql", ["mysql@8.0.43"], ["mysql@8.0.46", "mysql@8.4.13"])).toEqual({
      runtime: "mysql@8.0.43",
      installed: true,
    });
    expect(pickSampleRuntime("postgres", ["postgres@18.6", "postgres@19.0"], ["postgres@18.7"])).toEqual({
      runtime: "postgres@18.6",
      installed: true,
    });
  });

  it("falls back to series label when catalog data is not loaded yet", () => {
    const c = pickSampleRuntime("mysql", ["mysql@5.7.44"], []);
    expect(c).toEqual({ runtime: "", installed: false });
    expect(sampleRuntimeLabel("mysql", c)).toBe("MySQL 8.0");
    expect(sampleRuntimeLabel("mariadb", pickSampleRuntime("mariadb", [], []))).toBe("MariaDB 11.4");
    expect(sampleRuntimeLabel("postgres", pickSampleRuntime("postgres", [], []))).toBe("PostgreSQL 18");
  });
});
