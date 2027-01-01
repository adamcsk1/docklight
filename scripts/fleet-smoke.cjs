const { chromium } = require("playwright");
const assert = require("node:assert/strict");

(async () => {
  const base = process.argv[2];
  const browser = await chromium.launch({ channel: process.env.PLAYWRIGHT_BROWSER_CHANNEL || undefined });
  try {
    for (const javaScriptEnabled of [true, false]) {
      const context = await browser.newContext({ javaScriptEnabled, viewport: { width: 320, height: 720 } });
      const page = await context.newPage();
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
        await hosts.first().locator("summary").press("Enter");
        await page.reload();
        assert.equal(await hosts.first().evaluate(host => host.open), true, "reload lost the open Fleet host");
        assert.equal(await hosts.last().evaluate(host => host.open), false, "another Fleet host inherited open state");
        await page.getByRole("link", { name: "containers", exact: true }).click();
        await page.locator("[data-inventory]").waitFor();
        await page.getByRole("link", { name: "fleet", exact: true }).click();
        assert.equal(await hosts.first().evaluate(host => host.open), true, "same-host navigation lost Fleet state");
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

        // Keep polling paused until the other tab has signed back in.
        await hosts.first().locator("summary").focus();
        assert(await hosts.first().evaluate(host => host.open), "same-session polling lost the expanded host");
        const other = await context.newPage();
        await other.goto(`${base}/`);
        await other.locator("[data-inventory]").waitFor();
        await other.getByRole("button", { name: "Logout" }).click();
        await other.getByLabel("Admin password").fill("pw");
        await other.getByRole("button", { name: "Login" }).click();
        await other.waitForURL(`${base}/`);
        await other.locator("[data-inventory]").waitFor();
        const newLogin = await other.locator("[data-dashboard]").getAttribute("data-view-id");
        await other.close();
        await page.bringToFront();
        await page.getByLabel("Container name").focus();
        await page.waitForFunction(id => document.querySelector("[data-dashboard]")?.dataset.viewId === id, newLogin, { timeout: 10000 });
        await hosts.first().waitFor();
        assert.equal(await page.locator("[data-fleet-host][open]").count(), 0, "Fleet polling reused a previous login's preferences");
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
        await page.reload();
        assert.equal(await hosts.evaluate(el => el.open), false, "reload reopened a collapsed search result");
        await page.getByRole("link", { name: "Clear filters" }).click();
        await page.waitForURL(url => !url.searchParams.has("q"));
        await page.getByLabel("Filter by host").selectOption("remote");
        await page.getByLabel("Container name").fill("api");
        await page.getByRole("button", { name: "Refresh fleet" }).press("Enter");
        await page.waitForURL(/q=api/);
        assert.equal(await hosts.evaluate(el => el.open), true, "cleared search retained a collapsed match");
        await summary.press("Enter");
        await page.getByLabel("Container name").fill("api-remote");
        await page.getByRole("button", { name: "Refresh fleet" }).press("Enter");
        await page.waitForURL(/q=api-remote/);
        assert.equal(await hosts.evaluate(el => el.open), true, "previous search hid a new match");
        await summary.press("Enter");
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
      if (javaScriptEnabled) {
        await page.getByRole("button", { name: "Reconnect", exact: true }).click();
        await page.waitForURL(url => !url.hash);
        assert(await page.locator("details.stack-group").evaluate(group => group.open), "reconnect hid the container opened from Fleet");
        await page.getByRole("link", { name: "fleet", exact: true }).click();
        await hosts.first().waitFor();
        assert.equal(await page.locator("[data-fleet-host][open]").count(), 0, "cross-host link retained Fleet state");
      }
      assert.deepEqual(errors, []);
      await context.close();
    }
  } finally {
    await browser.close();
  }
})().catch(error => { console.error(error); process.exitCode = 1; });
