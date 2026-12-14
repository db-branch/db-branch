import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { Tunnels } from "../pages/Tunnels";

describe("Tunnels page", () => {
  it("renders Tunnels heading and filter input", () => {
    const html = renderToStaticMarkup(<Tunnels />);
    expect(html).toContain("Tunnels");
    expect(html).toContain("Filter by branch");
  });
});
