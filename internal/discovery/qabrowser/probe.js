// Started by poimo-agent as `node - <package folder> <browser> <limit in ms>`: opens a page in the QA browser and takes
// a screenshot. Prints one JSON line: {"ok": true, "version"} or {"ok": false, "error"}.
const [, , packages, executablePath, limit] = process.argv;
const say = (answer) => process.stdout.write(JSON.stringify(answer) + "\n");

(async () => {
  const { chromium } = require(packages + "/playwright-core");
  const timeout = Number(limit);
  // Playwright turns Chromium's sandbox off unless asked; its MCP server, which the QA sessions use, keeps it on.
  const browser = await chromium.launch({ headless: true, executablePath, timeout, chromiumSandbox: true });
  try {
    const page = await browser.newPage();
    page.setDefaultTimeout(timeout);
    await page.goto("data:text/html,<title>poimo</title><h1>poimo-agent</h1>");
    const shot = await page.screenshot({ type: "png" });
    if (shot.length < 8 || shot.toString("latin1", 1, 4) !== "PNG") throw new Error("the screenshot is not an image");
    say({ ok: true, version: browser.version() });
  } finally {
    await browser.close();
  }
})().catch((e) => {
  say({ ok: false, error: String((e && e.message) || e) });
  process.exitCode = 1;
});
