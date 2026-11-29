import { describe, expect, it } from "vitest";
import {
  adminTourKey,
  adminTourSteps,
  canStartUserTour,
  createSeenStore,
  nextStepAfterEvent,
  placePopover,
  resolveSteps,
  showsAdminTour,
  showsTour,
  tourKey,
  tourSteps,
  userTourRoute,
} from "./tour";

const user = { user: { id: "u1", name: "Alice", roles: ["user"] }, csrf_token: "x", branch_prefix: "alice-" };
const admin = { user: { id: "admin", name: "admin", roles: ["admin"] }, csrf_token: "x", branch_prefix: "" };

function memoryStorage() {
  const m = new Map<string, string>();
  return { getItem: (k: string) => m.get(k) ?? null, setItem: (k: string, v: string) => void m.set(k, v) };
}
const broken = () => {
  throw new Error("denied");
};

describe("showsTour", () => {
  it("サインイン済みの一般ユーザーに出す", () => {
    expect(showsTour(user)).toBe(true);
  });
  it("未ログインには出さない", () => {
    expect(showsTour(null)).toBe(false);
    expect(showsTour(undefined)).toBe(false);
  });
  it("初回パスワード変更前の一般ユーザーには自動表示しない", () => {
    expect(showsTour({ ...user, must_change_password: true })).toBe(false);
  });
  it("管理者には出さない", () => {
    expect(showsTour({ ...user, user: { ...user.user, roles: ["admin"] } })).toBe(false);
    expect(showsTour({ ...user, user: { ...user.user, roles: ["scope:full"] } })).toBe(false);
  });
});

describe("canStartUserTour", () => {
  it("サインイン済みなら一般ユーザーも管理者もメニューからユーザー画面ツアーを開始できる", () => {
    expect(canStartUserTour(user)).toBe(true);
    expect(canStartUserTour(admin)).toBe(true);
    expect(canStartUserTour({ ...admin, user: { ...admin.user, roles: ["scope:full"] } })).toBe(true);
  });
  it("未ログインまたは初回パスワード変更前は開始できない", () => {
    expect(canStartUserTour(null)).toBe(false);
    expect(canStartUserTour(undefined)).toBe(false);
    expect(canStartUserTour({ ...user, must_change_password: true })).toBe(false);
    expect(canStartUserTour({ ...admin, must_change_password: true })).toBe(false);
  });
});

describe("createSeenStore", () => {
  it("ユーザーごとに見たことを覚える", () => {
    const store = memoryStorage();
    const seen = createSeenStore(() => store);
    expect(seen.has("u1")).toBe(false);
    seen.mark("u1");
    expect(seen.has("u1")).toBe(true);
    expect(seen.has("u2")).toBe(false);
    expect(store.getItem(tourKey("u1"))).toBe("1");
    expect(tourKey("u1")).toBe("db-branch.tour.v1.u1");
  });
  it("ページを開き直しても(同じストレージで)覚えている", () => {
    const store = memoryStorage();
    createSeenStore(() => store).mark("u1");
    expect(createSeenStore(() => store).has("u1")).toBe(true);
  });
  it("ストレージが使えなくても落ちず、そのページの間だけ覚える", () => {
    const seen = createSeenStore(broken);
    expect(seen.has("u1")).toBe(false);
    expect(() => seen.mark("u1")).not.toThrow();
    expect(seen.has("u1")).toBe(true);
    expect(seen.has("u2")).toBe(false);
  });
  it("書き込みだけ失敗しても落ちない", () => {
    const seen = createSeenStore(() => ({ getItem: () => null, setItem: broken }));
    seen.mark("u1");
    expect(seen.has("u1")).toBe(true);
  });
});

describe("tourSteps", () => {
  it("Base と作成権限があるときは既存 Branch があれば作成から詳細・次のステップまで案内する", () => {
    const steps = tourSteps({ prefix: "alice-", hasBases: true, canCreate: true, hasBranches: true, lang: "en" });
    expect(steps.map((s) => s.id)).toEqual([
      "welcome",
      "base",
      "name",
      "ttl",
      "create",
      "copy-dsn",
      "extend",
      "checkpoints",
      "reset",
      "next-steps",
    ]);
    for (const s of steps.filter((x) => x.id !== "welcome" && x.id !== "next-steps")) {
      expect(s.anchors.length).toBeGreaterThan(0);
    }
    expect(steps.find((s) => s.id === "create")?.interactive).toBe(true);
    expect(steps.find((s) => s.id === "copy-dsn")?.interactive).toBe(true);
    expect(steps.find((s) => s.id === "extend")?.interactive).toBe(true);
    expect(steps.find((s) => s.id === "checkpoints")?.interactive).toBe(true);
    expect(steps.find((s) => s.id === "next-steps")?.links?.length).toBeGreaterThan(0);
  });
  it("Base と作成権限があっても既存 Branch が 0 件なら作成手順から Your branches・次のステップを案内する", () => {
    const steps = tourSteps({ prefix: "alice-", hasBases: true, canCreate: true, hasBranches: false, lang: "en" });
    expect(steps.map((s) => s.id)).toEqual(["welcome", "base", "name", "ttl", "create", "branches", "next-steps"]);
  });
  it("名前のステップに固定の前置きを書く", () => {
    const step = tourSteps("alice-").find((s) => s.id === "name")!;
    expect(step.body).toContain("alice-");
  });
  it("ボタン名は引用符で示し、接続・延長・Checkpoint のステップを含む", () => {
    const steps = tourSteps("alice-");
    expect(steps.find((s) => s.id === "create")?.body).toContain('"Create branch"');
    expect(steps.find((s) => s.id === "copy-dsn")?.body).toContain('"Copy"');
    expect(steps.find((s) => s.id === "extend")?.body).toContain('"Keep for"');
    expect(steps.find((s) => s.id === "reset")?.body).toContain('"Reset"');
  });
  it("前置きがなくても文が成り立つ", () => {
    const step = tourSteps(undefined).find((s) => s.id === "name")!;
    expect(step.body).not.toContain("undefined");
  });
  it("権限に応じて詳細ステップを出し分ける", () => {
    const steps = tourSteps({
      hasBases: true,
      canCreate: true,
      canConnect: false,
      canExtend: true,
      canCheckpoint: false,
      canReset: false,
    });
    expect(steps.map((s) => s.id)).toEqual(["welcome", "base", "name", "ttl", "create", "extend", "next-steps"]);
  });
  it("Base が無いときは専用案内を出し、管理権限ありと一般ユーザーで文面を変える", () => {
    const userSteps = tourSteps({ hasBases: false, canCreate: true, canManageBases: false, hasBranches: false });
    expect(userSteps.map((s) => s.id)).toEqual(["welcome", "no-base", "branches", "next-steps"]);
    expect(userSteps[1].body).toContain("Ask an administrator");

    const adminSteps = tourSteps({ hasBases: false, canCreate: true, canManageBases: true, hasBranches: false });
    expect(adminSteps[1].body).toContain("Admin console");
  });
  it("作成権限が無いときは権限不足の案内を出し、既存 Branch があるときだけ詳細ステップを含める", () => {
    const withoutBranches = tourSteps({ hasBases: true, canCreate: false, hasBranches: false });
    expect(withoutBranches.map((s) => s.id)).toEqual(["welcome", "no-create", "branches", "next-steps"]);

    const withBranches = tourSteps({ hasBases: true, canCreate: false, hasBranches: true });
    expect(withBranches.map((s) => s.id)).toEqual([
      "welcome",
      "no-create",
      "branches",
      "copy-dsn",
      "extend",
      "checkpoints",
      "reset",
      "next-steps",
    ]);
  });
  it("日本語ロケールでは日本語ドキュメントリンクを返す", () => {
    const steps = tourSteps({ hasBases: true, canCreate: true, lang: "ja" });
    const links = steps.find((s) => s.id === "next-steps")?.links ?? [];
    expect(links[0].href).toContain("/ja/");
  });
});

describe("resolveSteps", () => {
  const steps = [
    { id: "welcome", anchors: [], title: "W", body: "w" },
    { id: "base", anchors: ["[data-tour=base]"], title: "B", body: "b" },
    { id: "branches", anchors: ["[data-tour=branch]", "[data-tour=mine]"], title: "Y", body: "y" },
  ];
  it("要素がないステップは飛ばす", () => {
    const present = new Set(["[data-tour=base]", "[data-tour=mine]"]);
    const out = resolveSteps(steps, (sel) => present.has(sel));
    expect(out.map((s) => s.id)).toEqual(["base", "branches"]);
  });
  it("最初の候補がなければ代わりの要素を使う", () => {
    const out = resolveSteps(steps, (sel) => sel === "[data-tour=mine]");
    expect(out).toHaveLength(1);
    expect(out[0].anchor).toBe("[data-tour=mine]");
  });
  it("何もなければ空", () => {
    expect(resolveSteps(steps, () => false)).toEqual([]);
  });
});

describe("userTourRoute and nextStepAfterEvent", () => {
  const branches = [
    { name: "alice-prov", status: "provisioning" },
    { name: "alice-ready", status: "ready" },
  ];
  it("詳細ステップへ進むとき一覧画面にいれば ready な Branch ページへ遷移する", () => {
    expect(userTourRoute("copy-dsn", "/", branches)).toBe("/branch/alice-ready");
    expect(userTourRoute("extend", "/branch/alice-ready", branches)).toBeNull();
    expect(userTourRoute("copy-dsn", "/", [])).toBeNull();
  });
  it("作成系ステップへ戻るとき Branch ページにいれば一覧へ戻る", () => {
    expect(userTourRoute("create", "/branch/alice-ready", branches)).toBe("/");
    expect(userTourRoute("welcome", "/account", branches)).toBe("/");
    expect(userTourRoute("base", "/", branches)).toBeNull();
  });
  it("実操作イベントで次のステップへ進み、省略された権限ステップも飛ばして進める", () => {
    const full = tourSteps({ hasBases: true, canCreate: true });
    expect(nextStepAfterEvent(full, full.findIndex((s) => s.id === "create"), "branch-ready")).toBe(
      full.findIndex((s) => s.id === "copy-dsn"),
    );
    expect(nextStepAfterEvent(full, full.findIndex((s) => s.id === "copy-dsn"), "dsn-copied")).toBe(
      full.findIndex((s) => s.id === "extend"),
    );
    expect(nextStepAfterEvent(full, full.findIndex((s) => s.id === "extend"), "branch-extended")).toBe(
      full.findIndex((s) => s.id === "checkpoints"),
    );
    expect(nextStepAfterEvent(full, full.findIndex((s) => s.id === "checkpoints"), "checkpoint-saved")).toBe(
      full.findIndex((s) => s.id === "reset"),
    );

    const noCheckpoint = tourSteps({ hasBases: true, canCreate: true, canCheckpoint: false });
    const extendIdx = noCheckpoint.findIndex((s) => s.id === "extend");
    expect(nextStepAfterEvent(noCheckpoint, extendIdx, "branch-extended")).toBe(
      noCheckpoint.findIndex((s) => s.id === "reset"),
    );

    const noConnectFromBase = tourSteps({ hasBases: true, canCreate: true, canConnect: false });
    const baseIdx = noConnectFromBase.findIndex((s) => s.id === "base");
    expect(nextStepAfterEvent(noConnectFromBase, baseIdx, "branch-ready")).toBe(
      noConnectFromBase.findIndex((s) => s.id === "extend"),
    );
  });
});

describe("placePopover", () => {
  const vp = { width: 800, height: 600 };
  const size = { width: 300, height: 150 };
  it("入る限り対象の下に置く", () => {
    const p = placePopover({ top: 100, left: 50, bottom: 140, right: 250 }, size, vp);
    expect(p.top).toBe(152);
    expect(p.left).toBe(50);
  });
  it("下に入らなければ上に置く", () => {
    const p = placePopover({ top: 450, left: 50, bottom: 560, right: 250 }, size, vp);
    expect(p.top).toBe(450 - 12 - 150);
  });
  it("上下とも入らなければ画面の下端に収める", () => {
    const p = placePopover({ top: 10, left: 50, bottom: 590, right: 250 }, size, vp);
    expect(p.top).toBe(600 - 150 - 8);
  });
  it("横は画面からはみ出さない(狭い画面)", () => {
    expect(placePopover({ top: 100, left: -40, bottom: 140, right: 10 }, size, vp).left).toBe(8);
  });
  it("スマホ幅では左右の余白を等しくして中央に置く", () => {
    const phone = { width: 390, height: 780 };
    for (const left of [16, 200, 350]) {
      const p = placePopover({ top: 100, left, bottom: 140, right: left + 20 }, { width: 340, height: 150 }, phone);
      expect(p.left).toBe(25);
      expect(phone.width - p.left - 340).toBe(25);
    }
  });
  it("対象がなければ中央", () => {
    const p = placePopover(null, size, vp);
    expect(p).toEqual({ top: 225, left: 250 });
  });
});

describe("showsAdminTour", () => {
  it("初回パスワード変更後の admin / scope:full に出す", () => {
    expect(showsAdminTour(admin)).toBe(true);
    expect(showsAdminTour({ ...admin, user: { ...admin.user, roles: ["scope:full"] } })).toBe(true);
  });
  it("初回パスワード変更前・未ログイン・一般ユーザーには出さない", () => {
    expect(showsAdminTour({ ...admin, must_change_password: true })).toBe(false);
    expect(showsAdminTour(null)).toBe(false);
    expect(showsAdminTour(undefined)).toBe(false);
    expect(showsAdminTour(user)).toBe(false);
  });
});

describe("adminTourSteps", () => {
  it("Base が無いときはサンプル Base 作成と完了待ちを含む 6 ステップを返す", () => {
    const steps = adminTourSteps({ includeSample: true, lang: "en" });
    expect(steps.map((s) => s.id)).toEqual(["welcome", "sample-base", "wait-base", "create-branch", "copy-dsn", "next-steps"]);
    expect(steps[1].anchors).toContain("[data-tour=sample-base]");
    expect(steps[5].links?.length).toBeGreaterThan(0);
    expect(steps[5].links?.[0].href).toContain("getting-started");
    expect(steps[5].links?.some((l) => l.href === "https://db-branch.com/docs/branch-upgrade/")).toBe(true);
  });
  it("すでに Base があるときはサンプル作成手順を省く", () => {
    const steps = adminTourSteps({ includeSample: false, lang: "ja" });
    expect(steps.map((s) => s.id)).toEqual(["welcome", "create-branch", "copy-dsn", "next-steps"]);
    expect(steps[3].links?.[0].href).toContain("/ja/");
    expect(steps[3].links?.some((l) => l.href === "https://db-branch.com/ja/docs/branch-upgrade/")).toBe(true);
  });
  it("adminTourKey はユーザー ID ごとに別キーになる", () => {
    expect(adminTourKey("admin")).toBe("db-branch.admin-tour.v1.admin");
    const store = memoryStorage();
    const seen = createSeenStore(() => store, adminTourKey);
    seen.mark("admin");
    expect(seen.has("admin")).toBe(true);
    expect(seen.has("user:a@b.c")).toBe(false);
  });
});
