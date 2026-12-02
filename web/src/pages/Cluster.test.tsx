import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it } from "vitest";
import type { ClusterNode, RuntimeInstallOperation, RuntimeInstallResult } from "../api";
import { setLanguage } from "../lib/i18n";
import { AddEngine, formatCompatIssue, RuntimeExtensionsDrawer, RuntimeInstallFailures } from "./Cluster";

const noop = () => {};

const node = (name: string, runtimes: string[] = []): ClusterNode => ({
  name,
  host: "10.0.0.1",
  version: "0.4.4",
  leader: name === "node1",
  voter: true,
  down: false,
  last_seen: null,
  pool_size: 100,
  pool_free: 50,
  arc_max_mb: 0,
  runtimes,
  protocol: 32,
  metrics: null,
});

afterEach(() => setLanguage("en"));

describe("RuntimeInstallFailures", () => {
  it("shows node name, distro, GLIBC/missing library reason, and next step in English and Japanese", () => {
    const result: RuntimeInstallResult = {
      runtime: "mysql@5.7.20",
      status: "failed",
      code: "runtime_incompatible",
      error: "n2: mysql@5.7.20 cannot run on this host",
      nodes: [
        {
          node: "n2",
          distro: "ubuntu-24.04",
          code: "runtime_incompatible",
          error: "mysql@5.7.20 cannot run on this host",
          issues: [
            { kind: "glibc", binary: "bin/mysqld", library: "libc.so.6", required: "2.28", host: "2.27" },
            {
              kind: "missing_library",
              binary: "bin/mysqld",
              library: "libssl.so.1.1",
              hint: "This build uses OpenSSL 1.1, which is not included in Ubuntu 24.04 or newer.",
            },
          ],
        },
      ],
      suggestion: "Choose another version",
    };
    const ops: RuntimeInstallOperation[] = [
      {
        id: "op_fail",
        kind: "runtime.install",
        target: { resource: "runtime", name: "mysql@5.7.20" },
        state: "failed",
        error: result.error,
        result,
      },
    ];

    const en = renderToStaticMarkup(<RuntimeInstallFailures ops={ops} nodes={[node("node1"), node("n2")]} dismissed={[]} onDismiss={noop} />);
    expect(en).toContain("Could not install mysql@5.7.20");
    expect(en).toContain("n2");
    expect(en).toContain("ubuntu-24.04");
    expect(en).toContain("GLIBC_2.28");
    expect(en).toContain("2.27");
    expect(en).toContain("libssl.so.1.1");
    expect(en).toContain("OpenSSL 1.1");
    expect(en).toContain("Choose another version in the same major series");
    expect(formatCompatIssue({ kind: "missing_symbol", binary: "vector.so", library: "postgres", required: "heap_datum_check" })).toBe(
      "vector.so requires symbol heap_datum_check from postgres, which is not available in this runtime.",
    );

    setLanguage("ja");
    const jaHtml = renderToStaticMarkup(<RuntimeInstallFailures ops={ops} nodes={[node("node1"), node("n2")]} dismissed={[]} onDismiss={noop} />);
    expect(jaHtml).toContain("mysql@5.7.20 を導入できませんでした");
    expect(jaHtml).toContain("GLIBC_2.28 以上を必要としますが、このホストは 2.27 です");
    expect(jaHtml).toContain("Ubuntu 24.04 以降には入っていません");
    expect(jaHtml).toContain("このホストで動作する同じメジャー系列の別のバージョンを選ぶ");
  });

  it("hides dismissed or superseded failures and handles non-compat errors", () => {
    const ops: RuntimeInstallOperation[] = [
      {
        id: "op_new",
        kind: "runtime.install",
        target: { resource: "runtime", name: "mysql@8.4.13" },
        state: "succeeded",
      },
      {
        id: "op_old",
        kind: "runtime.install",
        target: { resource: "runtime", name: "mysql@8.4.13" },
        state: "failed",
        error: "transient",
      },
      {
        id: "op_other",
        kind: "runtime.install",
        target: { resource: "runtime", name: "postgres@17.2" },
        state: "failed",
        error: "disk full",
      },
    ];
    const html = renderToStaticMarkup(<RuntimeInstallFailures ops={ops} nodes={[node("node1")]} dismissed={[]} onDismiss={noop} />);
    expect(html).not.toContain("mysql@8.4.13");
    expect(html).toContain("postgres@17.2");
    expect(html).toContain("disk full");

    const dismissed = renderToStaticMarkup(<RuntimeInstallFailures ops={ops} nodes={[node("node1")]} dismissed={["op_other"]} onDismiss={noop} />);
    expect(dismissed).toBe("");
  });

  it("formats glibcxx, cxxabi, and wrong_arch issues cleanly", () => {
    expect(formatCompatIssue({ kind: "glibcxx", binary: "bin/mysqld", required: "3.4.32" })).toContain("GLIBCXX_3.4.32");
    expect(formatCompatIssue({ kind: "cxxabi", binary: "bin/mysqld", required: "CXXABI_1.3.15", host: "1.3.13" })).toContain("CXXABI_1.3.15");
    expect(formatCompatIssue({ kind: "wrong_arch", binary: "bin/mysqld", required: "EM_AARCH64", host: "amd64" })).toContain("EM_AARCH64");
  });

  it("surfaces upstream signature, unreachable, and download error messages", () => {
    const ops = [
      {
        id: "op_sig",
        kind: "runtime.install",
        target: { resource: "runtime", name: "mysql@8.0.39" },
        node: "node1",
        state: "failed" as const,
        phase: "",
        error: "signature verification failed",
        created_at: "2026-11-18T10:00:00Z",
        updated_at: "2026-11-18T10:00:10Z",
        seq: 4,
        result: {
          runtime: "mysql@8.0.39",
          status: "failed" as const,
          code: "signature_invalid",
          error: "signature verification failed",
        },
      },
    ];
    const h = renderToStaticMarkup(<RuntimeInstallFailures ops={ops} nodes={[node("node1")]} dismissed={[]} onDismiss={noop} />);
    expect(h).toContain("mysql@8.0.39");
    expect(h).toContain("signature verification failed");
  });
});

describe("AddEngine", () => {
  it("shows search input, series filter, built-in badge, incompatible reason, and upstream warnings", () => {
    const h = renderToStaticMarkup(
      <AddEngine
        available={[
          { runtime: "mysql@8.4.13", engine: "mysql", version: "8.4.13", builtin: true, compatible: true },
          { runtime: "mysql@8.0.39", engine: "mysql", version: "8.0.39", compatible: true },
          { runtime: "postgres@18.0", engine: "postgres", version: "18.0", compatible: false, reason_code: "unsupported_distro", reason: "only 18.2 and newer are published for ubuntu-26.04" },
        ]}
        warnings={["pgdg archive returned 404"]}
        onClose={noop}
        onInstall={noop}
      />,
    );
    expect(h).toContain("Search versions");
    expect(h).toContain("mysql@8.4.13");
    expect(h).toContain("built-in");
    expect(h).toContain("mysql@8.0.39");
    expect(h).toContain("only 18.2 and newer are published for ubuntu-26.04");
    expect(h).toContain("pgdg archive returned 404");
  });
});

describe("RuntimeExtensionsDrawer", () => {
  it("lists extensions, preload tags, install/remove actions, incompatible reasons, and restart notices", () => {
    const h = renderToStaticMarkup(
      <RuntimeExtensionsDrawer
        runtime="postgres@18.7"
        available={[
          { name: "pgvector", version: "0.8.2", description: "Vector similarity search", compatible: true, installed: true },
          { name: "pg_cron", version: "1.6.7", description: "Job scheduler", preload: true, compatible: true, installed: false },
          { name: "timescaledb", description: "Time-series", compatible: false, installed: false, reason: "not published for PostgreSQL 19" },
        ]}
        warnings={["pgdg archive warning"]}
        busyExtensions={["pg_cron"]}
        restartNotices={["pg_cron (branch:dev)"]}
        onClose={noop}
        onInstall={noop}
        onRemove={noop}
      />,
    );
    expect(h).toContain("pgvector");
    expect(h).toContain("0.8.2");
    expect(h).toContain("pg_cron");
    expect(h).toContain("preload");
    expect(h).toContain("timescaledb");
    expect(h).toContain("not published for PostgreSQL 19");
    expect(h).toContain("pgdg archive warning");
    expect(h).toContain("branch:dev");

    // Failed install ops surface inside drawer, and Remove/Install obey separate permissions.
    const failedOps: RuntimeInstallOperation[] = [
      {
        id: "op_ext_fail",
        kind: "runtime.extension.install",
        target: { resource: "runtime_extension", name: "postgres@18.7/postgis" },
        state: "failed",
        error: "symbol missing",
        result: {
          runtime: "postgres@18.7",
          extension: "postgis",
          status: "failed",
          code: "runtime_incompatible",
          error: "symbol missing",
          issues: [{ kind: "missing_symbol", binary: "postgis-3.so", library: "postgres", required: "heap_datum_check" }],
        },
      },
    ];
    const failedHtml = renderToStaticMarkup(
      <RuntimeExtensionsDrawer
        runtime="postgres@18.7"
        available={[
          { name: "pgvector", version: "0.8.2", compatible: true, installed: true },
          { name: "postgis", compatible: true, installed: false },
        ]}
        warnings={[]}
        failedOps={failedOps}
        canInstall={true}
        canRemove={false}
        onClose={noop}
        onInstall={noop}
        onRemove={noop}
      />,
    );
    expect(failedHtml).toContain("heap_datum_check");
    expect(failedHtml).not.toContain(">Remove<");
    expect(failedHtml).toContain(">Install<");

    const removeOnlyHtml = renderToStaticMarkup(
      <RuntimeExtensionsDrawer
        runtime="postgres@18.7"
        available={[
          { name: "pgvector", version: "0.8.2", compatible: true, installed: true },
          { name: "postgis", compatible: true, installed: false },
        ]}
        warnings={[]}
        canInstall={false}
        canRemove={true}
        onClose={noop}
        onInstall={noop}
        onRemove={noop}
      />,
    );
    expect(removeOnlyHtml).toContain(">Remove<");
    expect(removeOnlyHtml).not.toContain(">Install<");
  });
});
