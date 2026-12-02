import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it } from "vitest";
import type { Base, Branch } from "../api";
import { setLanguage } from "../lib/i18n";
import { AnonymousCard } from "./BaseAnonymous";
import { BaseBody, SampleBaseCard, SampleBaseForm } from "./Bases";

const noop = () => {};

const base: Base = {
  name: "storefront",
  description: "Storefront catalog",
  runtime: "postgres@18.6",
  node: "node-1",
  port: 5433,
  status: "ready",
  status_reason: null,
  created_at: "2026-11-01T00:00:00Z",
  latest_snapshot: "s2026112405",
  snapshots: [
    { name: "s2026112405", created_at: "2026-11-24T05:00:00Z", public: true },
    { name: "s2026112305", created_at: "2026-11-23T05:00:00Z", public: false },
  ],
  replicas: {},
  holders: [],
  operation: null,
  anonymous: { max_branches: null, max_ttl: null },
};

const branch: Branch = {
  name: "alex-checkout-fix",
  id: "3c6ef3622f5e5358",
  status: "ready",
  status_reason: null,
  base: "storefront",
  snapshot: "s2026112405",
  runtime: "postgres@18.6",
  node: "node-1",
  created_at: "2026-11-24T06:00:00Z",
  expires_at: "2026-11-25T06:00:00Z",
  reset_at: null,
  storage: { used: 1024, referenced: 2048 },
  connection: { host: "demo.invalid", port: 41001, user: "alex-checkout-fix" },
  proxy: null,
  operation: null,
  owner: "u-alex",
  owner_name: "alex@example.com",
  access: "private",
  checkpoints: true,
};

afterEach(() => {
  setLanguage("en");
});

describe("BaseBody", () => {
  it("shows branch names and links to /admin/branches/... instead of raw hex ids, and wraps snapshots in table-wrap", () => {
    const h = renderToStaticMarkup(<BaseBody base={base} branches={[branch]} nodes={["node-1", "node-2"]} onUpdate={noop} onDelete={noop} />);
    expect(h).toContain("alex-checkout-fix");
    expect(h).toContain('href="/admin/branches/alex-checkout-fix"');
    expect(h).not.toContain("3c6ef3622f5e5358");
    expect(h).toContain('class="table-wrap"');
  });
});

describe("AnonymousCard", () => {
  it("does not leave an empty rate placeholder in Japanese when rate_per_hour is missing", () => {
    setLanguage("ja");
    const h = renderToStaticMarkup(<AnonymousCard base={base} branches={[branch]} />);
    expect(h).not.toMatch(/1 時間に\s*回まで/);
  });
});

describe("SampleBaseCard", () => {
  it("shows MySQL/PostgreSQL engine selector, target version, upgrade note, and sample base action", () => {
    const h = renderToStaticMarkup(
      <SampleBaseCard
        engine="mysql"
        onEngineChange={noop}
        installedRuntimes={["mysql@8.4.13"]}
        availableRuntimes={["mysql@8.0.46", "mysql@8.4.13"]}
        busy={false}
        phase=""
        error={null}
        onCreate={noop}
        onCustom={noop}
      />,
    );
    expect(h).toContain('data-tour="sample-base"');
    expect(h).toContain("MySQL");
    expect(h).toContain("MariaDB");
    expect(h).toContain("PostgreSQL");
    expect(h).toContain("mysql@8.0.46");
    expect(h).toContain("80 MB");
    expect(h).toContain("Branch → Upgrade");
    expect(h).toContain("Create a sample Base");
  });

  it("shows PostgreSQL 18 version, reuse estimate, and Japanese text when language is ja", () => {
    setLanguage("ja");
    const h = renderToStaticMarkup(
      <SampleBaseCard
        engine="postgres"
        onEngineChange={noop}
        installedRuntimes={[]}
        availableRuntimes={["postgres@19.0", "postgres@18.7"]}
        busy={false}
        phase=""
        error={null}
        onCreate={noop}
        onCustom={noop}
      />,
    );
    expect(h).toContain("postgres@18.7");
    expect(h).toContain("10 MB");
    expect(h).toContain("作った Branch で新しい版への更新（Branch → Upgrade）を試せます。");
    expect(h).toContain("サンプルの Base を作成");
  });
});

describe("SampleBaseForm", () => {
  it("shows the resolved runtime and upgrade hint in the drawer form (en/ja)", () => {
    const en = renderToStaticMarkup(
      <SampleBaseForm
        name="shop"
        onNameChange={noop}
        engine="mysql"
        onEngineChange={noop}
        runtimes={["mysql@8.0.43"]}
        availableRuntimes={["mysql@8.0.46"]}
        nodes={[{ name: "node-1" }, { name: "node-2", down: true }]}
        target="node-1"
        onNodeChange={noop}
        busy={false}
        error={null}
        onSubmit={noop}
      />,
    );
    expect(en).toContain("mysql@8.0.43");
    expect(en).toContain("about 5 seconds");
    expect(en).toContain("Branch → Upgrade");
    expect(en).toMatch(/<option[^>]*value="node-2"[^>]*disabled/);

    setLanguage("ja");
    const jaHtml = renderToStaticMarkup(
      <SampleBaseForm
        name="shop"
        onNameChange={noop}
        engine="postgres"
        onEngineChange={noop}
        runtimes={["postgres@18.6"]}
        availableRuntimes={["postgres@19.0", "postgres@18.7"]}
        nodes={[]}
        target=""
        onNodeChange={noop}
        busy={false}
        error={null}
        onSubmit={noop}
      />,
    );
    expect(jaHtml).toContain("postgres@18.6 で Base を作成します。");
    expect(jaHtml).toContain("作った Branch で新しい版への更新（Branch → Upgrade）を試せます。");
  });
});
