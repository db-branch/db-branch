import { describe, expect, it } from "vitest";
import { billingLabel, licenseBanner, licenseExpiry, renewalInfo, resultLabel } from "./license";

describe("billingLabel", () => {
  it("請求の種類を表し手動のキーは空にする", () => {
    expect(billingLabel("monthly")).toBe("Monthly");
    expect(billingLabel("yearly")).toBe("Yearly");
    expect(billingLabel("")).toBe("");
    expect(billingLabel(undefined)).toBe("");
    expect(billingLabel("weekly")).toBe("");
  });
});

describe("resultLabel", () => {
  it("結果ごとの文言を返す", () => {
    expect(resultLabel("renewed")).toBe("Renewed");
    expect(resultLabel("not_yet")).toBe("No newer key yet");
    expect(resultLabel("inactive")).toBe("Subscription not active");
    expect(resultLabel("error")).toBe("Failed");
    expect(resultLabel("unknown")).toBe("Unknown");
    expect(resultLabel(undefined)).toBe("");
    expect(resultLabel("")).toBe("");
  });
});

describe("renewalInfo", () => {
  it("サブスクリプションのない鍵は自動更新の対象にならない", () => {
    const i = renewalInfo({}, { enabled: true }, true);
    expect(i).toMatchObject({ subscribed: false, auto: false, canCheck: false, warn: false });
  });
  it("自動更新が入っていれば次の確認と今すぐ確認を出す", () => {
    const i = renewalInfo({ subscription: "sub_1" }, { enabled: true, next_attempt: "2026-11-11T00:00:00Z", last_attempt: "2026-11-10T00:00:00Z", last_result: "not_yet" }, true);
    expect(i).toMatchObject({ subscribed: true, auto: true, canCheck: true, next: "2026-11-11T00:00:00Z", last: "2026-11-10T00:00:00Z", result: "not_yet", warn: false });
  });
  it("状態がまだ届いていなくても既定は自動更新", () => {
    expect(renewalInfo({ subscription: "sub_1" }, undefined, true)).toMatchObject({ auto: true, canCheck: true, next: undefined });
  });
  it("自動更新を切ると確認ボタンも次の確認も出さない", () => {
    const i = renewalInfo({ subscription: "sub_1" }, { enabled: false, next_attempt: "2026-11-11T00:00:00Z" }, true);
    expect(i).toMatchObject({ subscribed: true, auto: false, canCheck: false, next: undefined });
  });
  it("変更の権限がなければ確認ボタンを出さない", () => {
    expect(renewalInfo({ subscription: "sub_1" }, { enabled: true }, false).canCheck).toBe(false);
  });
  it("失敗や解約は警告にする", () => {
    for (const r of ["error", "inactive"] as const) {
      expect(renewalInfo({ subscription: "s" }, { enabled: true, last_result: r, message: "x" }, true)).toMatchObject({ warn: true, message: "x" });
    }
    expect(renewalInfo({ subscription: "s" }, { enabled: true, last_result: "renewed" }, true).warn).toBe(false);
  });
});

describe("licenseExpiry", () => {
  const now = Date.parse("2026-12-06T00:00:00Z");

  it("Free(9999年)は期限なしになる", () => {
    expect(
      licenseExpiry({ license: { expires: "9999-12-31T00:00:00Z", grace_days: 0 }, state: "valid", free: true }, now),
    ).toEqual({ kind: "none" });
  });

  it("有効期限まで31日以上あるときはsoon=falseで残り日数を返す", () => {
    expect(
      licenseExpiry({ license: { expires: "2027-01-06T00:00:00Z", grace_days: 14 }, state: "valid" }, now),
    ).toEqual({ kind: "valid", expires: "2027-01-06T00:00:00Z", daysLeft: 31, soon: false });
  });

  it("残り30日以内のときはsoon=trueになる", () => {
    expect(
      licenseExpiry({ license: { expires: "2027-01-05T00:00:00Z", grace_days: 14 }, state: "valid" }, now),
    ).toEqual({ kind: "valid", expires: "2027-01-05T00:00:00Z", daysLeft: 30, soon: true });
    expect(
      licenseExpiry({ license: { expires: "2026-12-06T12:00:00Z", grace_days: 14 }, state: "valid" }, now),
    ).toEqual({ kind: "valid", expires: "2026-12-06T12:00:00Z", daysLeft: 1, soon: true });
  });

  it("graceでは猶予期間の終了日と残り日数を返す", () => {
    expect(
      licenseExpiry({ license: { expires: "2026-12-01T00:00:00Z", grace_days: 14 }, state: "grace" }, now),
    ).toEqual({
      kind: "grace",
      expires: "2026-12-01T00:00:00Z",
      graceUntil: "2026-12-15T00:00:00.000Z",
      daysLeft: 9,
    });
  });

  it("expiredと期限切れFreeフォールバックのどちらもexpiredを返す", () => {
    expect(
      licenseExpiry({ license: { expires: "2026-11-01T00:00:00Z", grace_days: 14 }, state: "expired" }, now),
    ).toEqual({ kind: "expired", expires: "2026-11-01T00:00:00Z" });
    expect(
      licenseExpiry(
        {
          license: { expires: "9999-12-31T00:00:00Z", grace_days: 0 },
          state: "valid",
          free: true,
          invalid: "licence E1 expired on 2026-11-15",
        },
        now,
      ),
    ).toEqual({ kind: "expired", expires: "2026-11-15", reason: "licence E1 expired on 2026-11-15" });
    expect(
      licenseExpiry(
        {
          license: { expires: "9999-12-31T00:00:00Z", grace_days: 0 },
          state: "valid",
          free: true,
          invalid: "license E2 expired on 2026-11-16",
        },
        now,
      ),
    ).toEqual({ kind: "expired", expires: "2026-11-16", reason: "license E2 expired on 2026-11-16" });
  });

  it("クライアント時刻が期限を過ぎていても負の日数にならず0日を返す", () => {
    expect(
      licenseExpiry({ license: { expires: "2026-12-05T00:00:00Z", grace_days: 14 }, state: "valid" }, now),
    ).toEqual({ kind: "valid", expires: "2026-12-05T00:00:00Z", daysLeft: 0, soon: true });
    expect(
      licenseExpiry({ license: { expires: "2026-11-01T00:00:00Z", grace_days: 7 }, state: "grace" }, now),
    ).toEqual({ kind: "grace", expires: "2026-11-01T00:00:00Z", graceUntil: "2026-11-08T00:00:00.000Z", daysLeft: 0 });
  });
});

describe("licenseBanner", () => {
  const now = Date.parse("2026-12-06T00:00:00Z");

  it("管理者以外にはどの状態でも通知を出さない", () => {
    expect(
      licenseBanner({ report: { license: { expires: "2026-12-20T00:00:00Z", grace_days: 14 }, state: "valid" } }, false, now),
    ).toBeNull();
    expect(
      licenseBanner({ report: { license: { expires: "2026-12-01T00:00:00Z", grace_days: 14 }, state: "grace" } }, false, now),
    ).toBeNull();
    expect(
      licenseBanner({ report: { license: { expires: "2026-11-01T00:00:00Z", grace_days: 14 }, state: "expired" } }, false, now),
    ).toBeNull();
  });

  it("Freeや31日以上先のvalidでは通知を出さない", () => {
    expect(
      licenseBanner({ report: { license: { expires: "9999-12-31T00:00:00Z", grace_days: 0 }, state: "valid", free: true } }, true, now),
    ).toBeNull();
    expect(
      licenseBanner({ report: { license: { expires: "2027-02-01T00:00:00Z", grace_days: 14 }, state: "valid" } }, true, now),
    ).toBeNull();
  });

  it("管理者には30日以内・grace・expiredで通知状態を返す", () => {
    expect(
      licenseBanner(
        { report: { license: { expires: "2026-12-20T00:00:00Z", grace_days: 14, subscription: "sub_1" }, state: "valid" }, renewal: { enabled: true } },
        true,
        now,
      ),
    ).toEqual({ kind: "soon", expires: "2026-12-20T00:00:00Z", daysLeft: 14, subscribed: true, autoRenew: true });
    expect(
      licenseBanner(
        { report: { license: { expires: "2026-12-20T00:00:00Z", grace_days: 14, subscription: "sub_1" }, state: "valid" }, renewal: { enabled: false } },
        true,
        now,
      ),
    ).toEqual({ kind: "soon", expires: "2026-12-20T00:00:00Z", daysLeft: 14, subscribed: true, autoRenew: false });
    expect(
      licenseBanner({ report: { license: { expires: "2026-12-01T00:00:00Z", grace_days: 14 }, state: "grace" } }, true, now),
    ).toEqual({ kind: "grace", expires: "2026-12-01T00:00:00Z", graceUntil: "2026-12-15T00:00:00.000Z", daysLeft: 9, subscribed: false, autoRenew: false });
    expect(
      licenseBanner({ report: { license: { expires: "2026-11-01T00:00:00Z", grace_days: 14 }, state: "expired" } }, true, now),
    ).toEqual({ kind: "expired", expires: "2026-11-01T00:00:00Z", subscribed: false, autoRenew: false });
  });
});
