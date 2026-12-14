import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { HistoryRestorePreview } from "../api";
import { TimeRestore } from "./timerestore";

const noop = () => {};
const base = {
  range: { newest: "2026-11-12T10:30:00Z", oldest: "2026-11-12T09:00:00Z" as string | undefined },
  value: "",
  why: undefined as string | undefined,
  working: false,
  previewing: false,
  previewSupported: true as boolean | undefined,
  preview: null as HistoryRestorePreview | null,
  ask: null as { time: string } | null,
  onValue: noop,
  onPreview: noop,
  onCancel: noop,
  onConfirm: noop,
  saveFirst: { onSave: noop, why: undefined as string | undefined },
  forkAt: undefined as { why?: string; onPick: () => void } | undefined,
  branch: "x",
};
const view = (over: Partial<typeof base> = {}) => renderToStaticMarkup(<TimeRestore {...base} {...over} />);

describe("TimeRestore", () => {
  it("has a heading and says what it does and that the current state is not saved", () => {
    const h = view();
    expect(h).toContain("Restore to a point in time");
    expect(h).toContain("Choose a time within the recorded range to return to the state at that moment.");
    expect(h).toContain("The current state is not saved");
    expect(h).toContain("(in the Checkpoints tab)");
  });
  it("labels the field and limits it to the recorded range", () => {
    const h = view();
    expect(h).toContain('aria-label="Restore to time"');
    expect(h).toMatch(/type="datetime-local"/);
    expect(h).toMatch(/min="2026-\d\d-\d\dT\d\d:\d\d:\d\d"/);
    expect(h).toMatch(/max="2026-\d\d-\d\dT\d\d:\d\d:\d\d"/);
    expect(h).toContain("Recorded range");
  });
  it("shows only the newest time as the limit while older transactions are unread", () => {
    const h = view({ range: { newest: "2026-11-12T10:30:00Z", oldest: undefined } });
    expect(h).not.toMatch(/min="/);
    expect(h).toContain("Recorded up to");
  });
  it("disables the form with the reason when the person may not restore", () => {
    const h = view({ why: "Your role cannot do this.", value: "2026-11-12T10:00:00" });
    expect(h).toMatch(/<button[^>]*disabled=""[^>]*title="Your role cannot do this\."[^>]*>Restore to time</);
  });
  it("needs a time before the button works", () => {
    expect(view()).toMatch(/<button[^>]*disabled=""[^>]*>Restore to time</);
    expect(view({ value: "2026-11-12T10:00:00" })).not.toMatch(/<button[^>]*disabled=""[^>]*>Restore to time</);
  });
  it("shows what the dry run found, before the restore", () => {
    const pre: HistoryRestorePreview = { dry_run: true, line: 1, base: "c1", replay: 3, gtid: "u:8", time: "2026-11-12T10:08:00Z" };
    const h = view({ preview: pre, value: "2026-11-12T10:08:00" });
    expect(h).toContain("Restores c1 and replays 3 transaction(s) up to #8");
    expect(h).toContain("Confirm restore");
  });
  it("falls back to the plain question, with a warning once, when the module has no preview", () => {
    const h = view({ ask: { time: "2026-11-12T10:08:00Z" }, previewSupported: false, value: "2026-11-12T10:08:00" });
    expect(h).toContain("The branch continues on a new line.");
    expect(h.match(/Restore preview is not supported by this history module\./g)).toHaveLength(1);
  });
  it("tells that the preview is unsupported before anything is asked", () => {
    expect(view({ previewSupported: false })).toContain("Restore preview is not supported by this history module.");
  });
  it("shows Open as new branch… next to Restore to time when forkAt is given", () => {
    const empty = view({ forkAt: { onPick: noop } });
    expect(empty).toMatch(/<button[^>]*disabled=""[^>]*>Open as new branch…</);
    const ready = view({ value: "2026-11-12T10:00:00", forkAt: { onPick: noop } });
    expect(ready).not.toMatch(/<button[^>]*disabled=""[^>]*>Open as new branch…</);
    expect(ready).toContain(">Open as new branch…<");
    const blocked = view({ value: "2026-11-12T10:00:00", forkAt: { why: "Your role cannot do this.", onPick: noop } });
    expect(blocked).toMatch(/<button[^>]*disabled=""[^>]*title="Your role cannot do this\."[^>]*>Open as new branch…</);
    const noForkWhy = view({ why: "Your role cannot do this." });
    expect(noForkWhy).toMatch(/<input[^>]*aria-label="Restore to time"[^>]*disabled=""/);
  });
});
