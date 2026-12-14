import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { TunnelPanel } from "./tunnelpanel";

describe("TunnelPanel", () => {
  it("renders CLI tunnel command and JIT hint when canCreate is true", () => {
    const html = renderToStaticMarkup(<TunnelPanel branch="feat-1" canCreate={true} canRead={true} canRevoke={true} />);
    expect(html).toContain("db-branch tunnel feat-1");
    expect(html).toContain("JIT database credentials");
  });

  it("hides CLI command by default and when canCreate is false", () => {
    const htmlDefault = renderToStaticMarkup(<TunnelPanel branch="feat 1" canRead={true} canRevoke={false} />);
    expect(htmlDefault).not.toContain("db-branch tunnel");
    const html = renderToStaticMarkup(<TunnelPanel branch="feat 1" canCreate={false} canRead={true} canRevoke={false} />);
    expect(html).not.toContain("db-branch tunnel");
  });
});
