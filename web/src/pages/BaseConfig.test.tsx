import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it } from "vitest";
import type { ConfigView } from "../api";
import { setLanguage } from "../lib/i18n";
import { ConfigPanel, EffectiveConfigTable } from "./BaseConfig";

const noop = () => {};

afterEach(() => {
  setLanguage("en");
});

const sampleView: ConfigView = {
  engine: "mysql",
  runtime: "mysql@8.4.13",
  engine_override: "sql_mode = STRICT_TRANS_TABLES",
  base_override: "max_connections = 300",
  effective: [
    { key: "max_connections", value: "300", line: "max_connections = 300", layer: "base", line_num: 1 },
    { key: "innodb_log_buffer_size", value: "16M", line: "innodb_log_buffer_size = 16M", layer: "profile" },
    { key: "gtid_mode", value: "ON", line: "gtid_mode = ON", layer: "module" },
  ],
  warnings: ["line 1 (sql_mode) overridden by module"],
  notice: "Changes apply from the next server start (restarted, resumed, restored, forked, or upgraded branches and bases).",
};

describe("EffectiveConfigTable", () => {
  it("renders effective entries with layer badges and raw lines", () => {
    const html = renderToStaticMarkup(<EffectiveConfigTable entries={sampleView.effective} />);
    expect(html).toContain("max_connections");
    expect(html).toContain("300");
    expect(html).toContain("base");
    expect(html).toContain("profile");
    expect(html).toContain("module");
    expect(html).toContain("innodb_log_buffer_size = 16M");
  });

  it("renders empty message when no effective entries exist", () => {
    const html = renderToStaticMarkup(<EffectiveConfigTable entries={[]} />);
    expect(html).toContain("No effective configuration entries.");
  });
});

describe("ConfigPanel", () => {
  it("shows override textarea, Save/Clear controls, warnings, notice, and effective config when manageable", () => {
    const html = renderToStaticMarkup(
      <ConfigPanel
        view={sampleView}
        draft="max_connections = 300"
        manage
        dirty
        clearable
        busy={false}
        error={null}
        notice={sampleView.notice ?? null}
        onDraft={noop}
        onSave={noop}
        onClear={noop}
      />,
    );
    expect(html).toContain("Database config");
    expect(html).toContain("max_connections = 300");
    expect(html).toContain("Save");
    expect(html).toContain("Clear");
    expect(html).toContain("overridden by module");
    expect(html).toContain("Changes apply from the next server start");
  });

  it("hides edit controls when manage is false and translates sentences in Japanese", () => {
    setLanguage("ja");
    const html = renderToStaticMarkup(
      <ConfigPanel
        view={sampleView}
        draft="max_connections = 300"
        manage={false}
        dirty={false}
        clearable={false}
        busy={false}
        error={null}
        notice={sampleView.notice ?? null}
        onDraft={noop}
        onSave={noop}
        onClear={noop}
      />,
    );
    expect(html).not.toContain(">Save<");
    expect(html).toContain("変更は次のサーバー起動時から反映されます");
  });
});
