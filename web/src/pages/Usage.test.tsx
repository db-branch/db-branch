import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { UsageReport } from "../api";
import { UsageView } from "./Usage";

const now = Date.parse("2026-12-16T12:00:00Z");

const sampleReport: UsageReport = {
  collected_at: "2026-12-16T12:00:00Z",
  warn_percent: 80,
  hard_limit: false,
  branches: [
    {
      name: "big-stale",
      base: "prod",
      node: "n1",
      branch_status: "ready",
      owner: "user:alice@example.com",
      owner_name: "Alice",
      team: "payments",
      written_bytes: 6 * 1024 ** 3,
      snapshots_bytes: 2 * 1024 ** 3,
      total_bytes: 8 * 1024 ** 3,
      limit_bytes: 10 * 1024 ** 3,
      usage_percent: 80,
      status: "warning",
      created_at: "2026-12-01T00:00:00Z",
      last_accessed_at: "2026-12-05T00:00:00Z",
    },
  ],
  users: [
    {
      user: "user:alice@example.com",
      display_name: "Alice",
      team: "payments",
      branch_count: 1,
      written_bytes: 6 * 1024 ** 3,
      snapshots_bytes: 2 * 1024 ** 3,
      total_bytes: 8 * 1024 ** 3,
      limit_bytes: 10 * 1024 ** 3,
      usage_percent: 80,
      status: "warning",
    },
  ],
  teams: [
    {
      team: "payments",
      branch_count: 1,
      written_bytes: 6 * 1024 ** 3,
      snapshots_bytes: 2 * 1024 ** 3,
      total_bytes: 8 * 1024 ** 3,
      limit_bytes: 20 * 1024 ** 3,
      usage_percent: 40,
      status: "ok",
    },
  ],
  bases: [
    {
      name: "prod",
      node_count: 1,
      written_bytes: 30 * 1024 ** 3,
      snapshots_bytes: 0,
      total_bytes: 30 * 1024 ** 3,
      created_at: "2026-11-20T00:00:00Z",
    },
  ],
  warnings: [
    {
      scope: "branch",
      subject: "big-stale",
      status: "warning",
      used_bytes: 8 * 1024 ** 3,
      limit_bytes: 10 * 1024 ** 3,
      usage_percent: 80,
    },
  ],
  cleanup_candidates: [
    {
      name: "big-stale",
      base: "prod",
      node: "n1",
      owner: "user:alice@example.com",
      owner_name: "Alice",
      team: "payments",
      total_bytes: 8 * 1024 ** 3,
      last_accessed_at: "2026-12-05T00:00:00Z",
      idle_days: 11,
    },
  ],
};

describe("UsageView", () => {
  const noop = () => {};

  it("renders branches table and cleanup candidates", () => {
    const html = renderToStaticMarkup(
      <UsageView report={sampleReport} now={now} tab="branches" sortBy="size" order="desc" onTab={noop} onSort={noop} onOrder={noop} onOpen={noop} />,
    );
    expect(html).toContain("big-stale");
    expect(html).toContain("Cleanup candidates");
    expect(html).toContain("11d");
    expect(html).toContain("80.0%");
  });

  it("renders users, teams, and bases tabs", () => {
    const usersHtml = renderToStaticMarkup(
      <UsageView report={sampleReport} now={now} tab="users" sortBy="size" order="desc" onTab={noop} onSort={noop} onOrder={noop} onOpen={noop} />,
    );
    expect(usersHtml).toContain("Alice");
    const teamsHtml = renderToStaticMarkup(
      <UsageView report={sampleReport} now={now} tab="teams" sortBy="size" order="desc" onTab={noop} onSort={noop} onOrder={noop} onOpen={noop} />,
    );
    expect(teamsHtml).toContain("payments");
    const basesHtml = renderToStaticMarkup(
      <UsageView report={sampleReport} now={now} tab="bases" sortBy="size" order="desc" onTab={noop} onSort={noop} onOrder={noop} onOpen={noop} />,
    );
    expect(basesHtml).toContain("prod");
  });
});
