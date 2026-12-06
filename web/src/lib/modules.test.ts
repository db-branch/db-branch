import { describe, expect, it } from "vitest";
import { planLabel } from "./modules";

describe("TestModules_プラン機能表記がlicense仕様と一致する", () => {
  it("どのプランも全モジュールが使え、違いは人数だけ（diff・masking は含めない）", () => {
    expect(planLabel("free")).toBe("Free · up to 5 people");
    expect(planLabel("lite")).toBe("Lite · up to 20 people");
    expect(planLabel("team")).toBe("Team · up to 20 people");
    expect(planLabel("business")).toBe("Business · unlimited people");
    for (const p of ["free", "lite", "team", "business"]) {
      expect(planLabel(p)).not.toContain("diff");
      expect(planLabel(p)).not.toContain("masking");
    }
  });
  it("reads a licence without a plan as business and keeps an unknown one", () => {
    expect(planLabel(undefined)).toContain("Business");
    expect(planLabel("mystery")).toBe("mystery");
  });
  it("reflects custom max_users in planLabel when non-zero", () => {
    expect(planLabel("team", 2)).toBe("Team · up to 2 people");
    expect(planLabel("team", 0)).toBe("Team · up to 20 people");
    expect(planLabel("business", 100)).toBe("Business · up to 100 people");
  });
});
