const { chromium } = require("playwright");
const assert = require("node:assert/strict");

(async () => {
  const base = process.argv[2];
  const browser = await chromium.launch({ channel: process.env.PLAYWRIGHT_BROWSER_CHANNEL || undefined });
  try {
    for (const javaScriptEnabled of [true, false]) {
      const page = await browser.newPage({ javaScriptEnabled, viewport: { width: 320, height: 720 } });
      page.setDefaultTimeout(10000);
      const errors = [];
      page.on("pageerror", error => errors.push(error.message));
      await page.goto(`${base}/login`);
      await page.getByLabel("Admin password").fill("pw");
      await page.getByRole("button", { name: "Login" }).click();
      await page.waitForURL(`${base}/`);
      await page.getByRole("link", { name: "fleet", exact: true }).press("Enter");
      const hosts = page.locator("[data-fleet-host]");
      await hosts.first().waitFor();
      assert.equal(await hosts.count(), 2);
      if (javaScriptEnabled) {
        const conflict = page.getByRole("alert").filter({ hasText: "Another coordinator" });
        const maintenance = page.getByRole("link", { name: "maintenance", exact: true });
        await page.getByLabel("Container name").focus();
        await page.setExtraHTTPHeaders({ "X-Test-Conflict": "Another coordinator" });
        await conflict.waitFor();
        assert.equal(await maintenance.count(), 0);
        await page.setExtraHTTPHeaders({});
        await conflict.waitFor({ state: "hidden" });
        await maintenance.waitFor();
        assert(await page.getByLabel("Container name").evaluate(el => el === document.activeElement));
      }
      await page.getByLabel("Filter by host").selectOption("remote");
      await page.getByLabel("Container name").fill("api");
      await page.getByRole("button", { name: "Refresh fleet" }).press("Enter");
      await page.waitForURL(/node=remote/);
      assert.equal(await hosts.count(), 1);
      assert(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
      const summary = hosts.locator("summary");
      await summary.press("Enter");
      assert.equal(await hosts.evaluate(el => el.open), false);
      if (javaScriptEnabled) {
        const collapsed = await hosts.elementHandle();
        await page.getByLabel("Container name").focus();
        await collapsed.waitForElementState("hidden");
        assert.equal(await hosts.evaluate(el => el.open), false);
        await page.setExtraHTTPHeaders({ "X-Test-Failover": "1" });
        await summary.filter({ hasText: "Backup" }).waitFor();
        assert.equal(await hosts.evaluate(el => el.open), false, "alias change reopened a collapsed host");
        // A host that starts matching again should use the filtered page's default.
        await page.setExtraHTTPHeaders({ "X-Test-Conflict": "Another coordinator" });
        await hosts.waitFor({ state: "detached" });
        await page.setExtraHTTPHeaders({});
        await hosts.waitFor();
        assert.equal(await hosts.evaluate(el => el.open), true);
      } else {
        await summary.press("Enter");
      }
      await page.getByRole("link", { name: "api-remote" }).press("Enter");
      await page.locator("strong:target").waitFor();
      assert.equal(await page.locator("strong:target").textContent(), "api-remote");
      assert.deepEqual(errors, []);
      await page.close();
    }
  } finally {
    await browser.close();
  }
})().catch(error => { console.error(error); process.exitCode = 1; });
