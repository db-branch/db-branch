// Clicks through the demo console (web/dist-demo, fake agent in the browser):
// create a branch, open it, save a checkpoint, reset. Fails on any page error.
//
//   make demo
//   NODE_PATH=<dir with playwright>/node_modules node web/.claude/skills/verify/console-smoke.cjs <screenshot dir>
//
// Env: CHROMIUM_CHANNEL (default chromium; "chrome" uses the installed Chrome).
const http = require("node:http");
const fs = require("node:fs");
const path = require("node:path");
const { chromium } = require("playwright");

const dist = path.resolve(__dirname, "../../../dist-demo");
const shots = path.resolve(process.argv[2] || ".");
const types = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml" };

function serve() {
  const server = http.createServer((req, res) => {
    let file = path.join(dist, path.normalize(new URL(req.url, "http://x").pathname));
    if (!file.startsWith(dist) || !fs.existsSync(file) || fs.statSync(file).isDirectory()) file = path.join(dist, "index.html");
    res.writeHead(200, { "content-type": types[path.extname(file)] || "application/octet-stream" });
    fs.createReadStream(file).pipe(res);
  });
  return new Promise((done) => server.listen(0, "127.0.0.1", () => done(server)));
}

async function main() {
  fs.mkdirSync(shots, { recursive: true });
  const server = await serve();
  const browser = await chromium.launch({ channel: process.env.CHROMIUM_CHANNEL || "chromium" });
  const page = await browser.newPage({ viewport: { width: 1200, height: 760 }, locale: "en-US" });
  page.setDefaultTimeout(15000);
  // The demo page carries web analytics: do not send local runs to it.
  await page.route(/cloudflareinsights\.com/, (route) => route.fulfill({ status: 200, contentType: "text/javascript", headers: { "access-control-allow-origin": "*" }, body: "" }));
  const errors = [];
  page.on("pageerror", (e) => errors.push(e.message));
  page.on("console", (m) => m.type() === "error" && errors.push(m.text()));
  let step = "open";
  const done = async (name) => {
    await page.screenshot({ path: path.join(shots, `${name}.png`) });
    console.log(`ok ${step}`);
  };
  try {
    await page.goto(`http://127.0.0.1:${server.address().port}/`);
    await page.getByText("Skip tour").click();
    await done("1-open");

    step = "create branch";
    const name = page.locator("input.mono").first();
    await name.fill("try-it");
    await page.getByRole("button", { name: "Create branch" }).click();
    await page.locator(".brow").filter({ hasText: "try-it" }).waitFor();
    await done("2-created");

    step = "save checkpoint";
    await page.getByRole("tab", { name: "Checkpoints" }).or(page.getByRole("button", { name: "Checkpoints", exact: true })).first().click();
    const cp = page.getByPlaceholder("Name (optional)");
    await cp.fill("before-migration");
    await page.getByRole("button", { name: "Save checkpoint" }).click();
    await page.getByText("before-migration").first().waitFor();
    await done("3-checkpoint");

    step = "reset";
    await page.getByRole("button", { name: /^Reset branch / }).click();
    await page.getByRole("button", { name: "Confirm reset" }).click();
    await page.getByRole("button", { name: "Confirm reset" }).waitFor({ state: "hidden" });
    await done("4-reset");

    if (errors.length) throw new Error(`page errors:\n${errors.join("\n")}`);
    console.log("CONSOLE SMOKE OK");
  } catch (e) {
    await page.screenshot({ path: path.join(shots, "failed.png") });
    console.error(`NG ${step}: ${e.message.split("\n").slice(0, 4).join("\n")}`);
    process.exitCode = 1;
  } finally {
    await browser.close();
    server.close();
  }
}

main();
