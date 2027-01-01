const { chromium } = require("playwright");
const assert = require("node:assert/strict");

(async () => {
  const base = process.argv[2];
  const browser = await chromium.launch({ headless: true, channel: process.env.PLAYWRIGHT_BROWSER_CHANNEL || undefined });
  try {
    for (const [width, javaScriptEnabled] of [[1440, false], [390, true]]) {
      const context = await browser.newContext({ viewport: { width, height: 900 }, javaScriptEnabled, extraHTTPHeaders: javaScriptEnabled ? {} : { "X-Docklight-Full": "1" } });
      const page = await context.newPage();
      const errors = [];
      page.on("pageerror", error => errors.push(error.message));
      await page.goto(`${base}/login`);
      await page.getByLabel("Admin password").fill("pw");
      await page.getByRole("button", { name: "Login", exact: true }).click();
      await page.waitForURL(`${base}/`);
      await page.goto(`${base}/?host=nas&view=maintenance`);
      const button = page.getByRole("button", { name: "Check image updates now", exact: true });
      const confirmation = page.getByRole("checkbox", { name: /I confirm updating all agents and UIs/ });
      assert.equal(await confirmation.isChecked(), false);
      const selected = page.locator('input[type="checkbox"][name="selected"]').first();
      const writes = [];
      page.on("request", r => { if (r.method() === "POST") writes.push(new URL(r.url()).pathname); });
      for (const field of [selected, confirmation, page.getByLabel("Skip offline devices")]) {
        await field.press("Enter");
        await field.press("Space");
        await field.press("Enter");
        await field.press("Space");
      }
      if (javaScriptEnabled) {
        await selected.uncheck();
        await button.press("Enter");
        assert(await page.locator('[name="selected"][aria-describedby~="field-error"]:focus').isVisible());
        await selected.check();
        assert.equal(await page.locator("#field-error").count(), 0);
        // A sibling host can be offline while the selected master accepts the check.
        await page.route(`${base}/?host=nas&view=maintenance`, async route => {
          const response = await route.fetch();
          const body = (await response.text()).replace("<div data-maintenance-error>", '<div data-maintenance-error><p role="alert">remote: agent offline or unavailable</p>');
          await route.fulfill({ response, body });
        }, { times: 1 });
      }
      assert.deepEqual(writes, [], "a checkbox or empty selection invoked a maintenance action");
      const [response] = await Promise.all([
        page.waitForResponse(response => response.url() === `${base}/image-updates/check` && response.request().method() === "POST"),
        button.click(),
      ]);
      assert.equal(response.status(), javaScriptEnabled ? 200 : 303, "check must use alternate action, without update confirmation");
      await page.waitForURL(`${base}/?host=nas&view=maintenance`);
      await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating") && !document.querySelector(".cleanup-actions").hasAttribute("aria-busy"));
      assert.equal(await confirmation.isChecked(), false, "image check must not confirm upgrades");
      if (javaScriptEnabled) {
        assert(await page.getByText("remote: agent offline or unavailable", { exact: true }).isVisible());
        assert(await selected.isEnabled() && await confirmation.isEnabled(), "offline sibling locked maintenance controls");
        await selected.uncheck();
        await selected.focus();
        await page.waitForFunction(() => document.querySelector("[data-image-check-status]")?.textContent.includes("2 current"), null, { timeout: 20_000 });
        assert.equal(await selected.isChecked(), false, "status polling reset selection");
        assert.equal(await selected.evaluate(input => input === document.activeElement), true, "status polling stole focus");
        assert.equal(await button.isEnabled(), true, "button did not recover after completion");
        assert.equal(await page.locator(".cleanup-actions :disabled, .cleanup-actions [aria-disabled=true]").count(), 0);
        assert.equal(await page.locator("[data-maintenance-error] [role=alert]").count(), 0);
      } else {
        // Native submissions still work; status refresh is manual without JavaScript.
        for (let attempt = 0; attempt < 15; attempt++) {
          if ((await page.locator("[data-image-check-status]").textContent()).includes("2 current")) break;
          await page.waitForTimeout(500);
          await page.reload();
        }
      }
      assert.match(await page.locator("[data-image-check-status]").textContent(), /2 current\s*·\s*0 updates available/);
      const row = page.locator('[data-maintenance-host-status="nas"]');
      assert.match(await row.textContent(), /Container updates:\s*0 available/);
      assert(await row.locator("time[datetime]").isVisible(), "missing image check timestamp");
      assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true);
      await page.goto(`${base}/?host=nas`);
      const group = page.locator('details.stack-group[data-project="web"]');
      await group.locator(":scope > summary").click();
      assert.equal(await group.getByText("↑ Update available", { exact: true }).count(), 0, "badges did not refresh");
      assert.deepEqual(errors, []);
      await context.close();
    }
    console.log("PASS manual image checks: native/JS submission, base paths, no upgrade confirmation, progress/results, focus, mobile, refreshed badges");
  } finally { await browser.close(); }
})().catch(error => { console.error(error); process.exitCode = 1; });
