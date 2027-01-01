const { chromium } = require("playwright");
const assert = require("node:assert/strict");

(async () => {
  const base = process.argv[2];
  const browser = await chromium.launch({ headless: true, channel: process.env.PLAYWRIGHT_BROWSER_CHANNEL || undefined });
  try {
    for (const [width, javaScriptEnabled] of [[1440, false], [320, false], [390, true]]) {
      const context = await browser.newContext({ viewport: { width, height: 900 }, javaScriptEnabled, extraHTTPHeaders: javaScriptEnabled ? {} : { "X-Docklight-Full": "1" } });
      const page = await context.newPage();
      const errors = [];
      page.on("pageerror", error => errors.push(error.message));
      await page.goto(`${base}/login`);
      await page.getByLabel("Admin password").fill("pw");
      await page.getByRole("button", { name: "Login", exact: true }).click();
      await page.waitForURL(`${base}/`);
      await page.goto(`${base}/?host=main&view=maintenance`);
      await page.locator("[data-maintenance]").waitFor();
      assert.equal(await page.locator("[data-maintenance]").count(), 1);
      const features = page.getByLabel("Docklight features");
      assert.deepEqual(await features.locator("dt").allTextContents(), ["Fleet monitoring", "Image checks", "Health notifications", "SMTP", "MQTT"]);
      assert.deepEqual(await features.locator("dd").allTextContents(), Array(5).fill("Disabled"));
      assert.match(await page.locator('[data-maintenance-host-status="main"]').textContent(), /HTTP\s+Container updates: Disabled/);
      const agentBuild = page.locator('[data-build-component="agent"]');
      assert.equal(await agentBuild.textContent(), "0123456", "maintenance lost the cached agent build");
      const fullBuild = page.locator('[data-full-commit="agent"]');
      assert.equal(await fullBuild.textContent(), "0123456789abcdef");
      if (width === 320) {
        await page.locator(".brand").focus();
        for (const link of await page.locator(".nav a").all()) {
          await page.keyboard.press("Tab");
          assert(await link.evaluate(a => {
            const r = a.getBoundingClientRect();
            return a === document.activeElement && r.left >= 0 && r.right <= innerWidth && a.scrollWidth <= a.clientWidth;
          }), "keyboard navigation clipped a link");
        }
      }
      const assertHeader = async () => {
        assert.equal(await page.getByRole("combobox", { name: "Docker host", exact: true }).count(), 0, "maintenance exposed a host picker");
        assert.equal(await page.getByRole("button", { name: "Reconnect", exact: true }).count(), 0, "maintenance exposed Reconnect");
        assert.equal(await page.locator("[data-coordinator]").textContent(), "main");
        assert.equal(await page.locator(".host-form select").inputValue(), "main", "cached clients lost host navigation context");
        assert.equal(await page.getByRole("link", { name: "Refresh maintenance status", exact: true }).count(), 1);
      };
      await assertHeader();
      const maintenanceLink = page.getByRole("navigation").getByRole("link", { name: "maintenance", exact: true });
      assert.equal(await maintenanceLink.getAttribute("href"), new URL(base).pathname.replace(/\/$/, "") + "/?host=main&view=maintenance");
      const assertPlacement = async () => {
        assert.equal(await page.locator("main section").last().getAttribute("id"), "maintenance");
        assert.equal(await page.locator("[data-inventory] [data-maintenance]").count(), 0);
        assert.equal(await page.locator("#maintenance").count(), 1);
      };
      await assertPlacement();
      if (javaScriptEnabled) await page.evaluate(() => { window.maintenancePageMarker = "preserved"; });
      await maintenanceLink.click();
      await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
      assert.equal(new URL(page.url()).searchParams.get("view"), "maintenance");
      await page.getByRole("link", { name: "Refresh maintenance status", exact: true }).click();
      await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
      await assertHeader();
      if (javaScriptEnabled) {
        assert.equal(await page.locator("h1").evaluate(item => item === document.activeElement), true, "refresh focused hidden host controls");
        await page.getByRole("navigation", { name: "Main navigation" }).getByRole("link", { name: "containers", exact: true }).click();
        await page.locator("[data-inventory]").waitFor();
        assert.equal(await page.getByRole("combobox", { name: "Docker host", exact: true }).isVisible(), true, "leaving maintenance hid the regular host picker");
        await page.goBack();
        await page.locator("[data-maintenance]").waitFor();
        await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
        await assertHeader();
        const refreshURL = `${base}/?host=main&view=maintenance`;
        await page.route(refreshURL, route => route.fulfill({ status: 503, body: "temporary navigation failure" }));
        await page.getByRole("link", { name: "Refresh maintenance status", exact: true }).click();
        await page.locator("[data-request-error]").waitFor();
        assert((await page.locator("[data-request-error]").textContent()).includes("Retry using Refresh maintenance status."));
        await page.unroute(refreshURL);
        await page.getByRole("link", { name: "Refresh maintenance status", exact: true }).click();
        await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
        assert.equal(await page.locator("[data-request-error]").count(), 0, "refresh did not recover navigation");
        assert.equal(await page.evaluate(() => window.maintenancePageMarker), "preserved", "maintenance navigation reloaded the document");
      }
      const bounds = await page.locator("#maintenance").boundingBox();
      const header = await page.locator(".topbar").boundingBox();
      assert(bounds.y >= header.y + header.height, "maintenance heading hidden behind navigation");
      const form = page.getByRole("form", { name: "Update all agents and UIs", exact: true });
      const skip = form.getByRole("checkbox", { name: "Skip offline devices", exact: true });
      const confirmation = form.getByRole("checkbox", { name: /I confirm updating all agents and UIs/ });
      const submit = form.getByRole("button");
      const hosts = form.locator('input[type="checkbox"][name="selected"]');
      assert.equal(await hosts.count(), 2);
      assert.equal(await hosts.nth(0).isChecked(), true);
      assert.equal(await hosts.nth(1).isChecked(), true);
      assert.equal(await page.locator('[data-maintenance] p[role="status"]').count(), 0, "idle page must not render empty run status");
      assert((await hosts.last().boundingBox()).y < (await skip.boundingBox()).y, "hosts must precede skip control");
      if (javaScriptEnabled) {
        const remote = form.locator('input[type="checkbox"][name="selected"][value="remote"]');
        await remote.uncheck();
        await confirmation.check();
        await remote.focus();
        await page.request.post(`${base}/test-agent-build`);
        await page.waitForFunction(() => document.querySelector('[data-build-component="agent"]').textContent === "89abcde", null, { timeout: 45_000 });
        assert.equal(await fullBuild.textContent(), "89abcdef01234567", "poll did not update full build hash");
        await page.request.post(`${base}/test-remote-offline`);
        await page.waitForFunction(() => document.querySelector('[data-maintenance-host-status="remote"]')?.textContent.includes("agent offline or unavailable"), null, { timeout: 45_000 });
        assert.equal(await remote.isChecked(), false, "poll reset selection");
        assert.equal(await confirmation.isChecked(), true, "poll reset confirmation");
        assert.equal(await remote.evaluate(input => input === document.activeElement), true, "poll stole focus");
        await page.request.post(`${base}/test-remote-online`);
        await page.waitForFunction(() => document.querySelector('[data-maintenance-host-status="remote"] > span')?.textContent.trim() === "Online", null, { timeout: 45_000 });
        await remote.check();
        await confirmation.uncheck();
        let failRefresh = true;
        const statusURL = `${base}/maintenance?host=main`;
        await page.route(statusURL, async route => {
          if (failRefresh) {
            failRefresh = false;
            await route.fulfill({ status: 503, body: "temporary status failure" });
          } else await route.continue();
        });
        await page.waitForFunction(() => document.querySelector("[data-ui-status]").textContent.includes("Reconnecting to maintenance coordinator."));
        const status = page.locator('[data-maintenance-host-status="main"]');
        assert((await status.textContent()).includes("Status unavailable"));
        assert.equal(await status.locator("[data-transport]").textContent(), "HTTP", "failed poll hid configured transport");
        assert.equal(await agentBuild.textContent(), "unavailable", "failed poll retained an apparently current build");
        await page.waitForFunction(() => !document.querySelector("[data-ui-status]").textContent);
        assert.match(await status.textContent(), /Container updates: Disabled/, "poll recovery lost the update summary");
        assert.equal(await agentBuild.textContent(), "89abcde", "recovery did not restore the agent build");
        assert.equal(await confirmation.isChecked(), false, "recovery reset form edits");
        await page.unroute(statusURL);
      }
      const labelSpacing = await confirmation.locator("..").evaluate(label => ({
        actual: parseFloat(getComputedStyle(label).paddingTop),
        expected: parseFloat(getComputedStyle(document.documentElement).fontSize) * 0.75,
      }));
      assert(labelSpacing.actual >= labelSpacing.expected, "maintenance confirmation label needs top padding");
      assert.equal(await skip.isChecked(), false);
      assert((await skip.boundingBox()).y < (await confirmation.boundingBox()).y, "skip checkbox must be above confirmation");
      await submit.click();
      assert.equal(await confirmation.evaluate(input => input.validity.valueMissing), true);
      assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true);
      if (javaScriptEnabled) {
        for (const host of await hosts.all()) await host.uncheck();
        await confirmation.check();
        await submit.press("Enter");
        assert(await form.locator('[name="selected"][aria-invalid="true"]:focus').isVisible());
        assert.equal(await form.locator("#field-error").textContent(), "Select at least one host.");
        for (const host of await hosts.all()) await host.check();
        assert.equal(await confirmation.isChecked(), false, "host change retained consent");
      }

      // Regression: preflight failures must stay in Docklight, not become a blank text page.
      await page.request.post(`${base}/test-remote-offline`);
      await confirmation.check();
      const [errorResponse] = await Promise.all([
        page.waitForResponse(response => response.url() === `${base}/maintenance` && response.request().method() === "POST"),
        submit.click(),
      ]);
      assert.equal(errorResponse.status(), 409);
      await page.getByRole("heading", { name: "Request failed", exact: true }).waitFor();
      assert.equal(await page.locator(".topbar").isVisible(), true);
      assert.equal(await page.locator('link[rel="stylesheet"][href*="/static/app.css?v="]').count(), 1);
      assert((await page.getByRole("alert").textContent()).includes("remote: agent offline or unavailable"));
      await page.request.post(`${base}/test-remote-online`);
      await page.getByRole("link", { name: "Return to dashboard", exact: true }).click();
      await page.waitForURL(`${base}/?host=main`);
      assert.equal(await page.locator("[data-maintenance]").count(), 0);
      await page.getByLabel("Docker host").selectOption("remote");
      if (!javaScriptEnabled) await page.getByRole("button", { name: "Reconnect", exact: true }).click();
      await page.waitForURL(`${base}/?host=remote`);
      assert.equal(await page.locator("[data-maintenance]").count(), 0);
      assert.equal(await maintenanceLink.count(), 0);
      await page.getByLabel("Docker host").selectOption("main");
      if (!javaScriptEnabled) await page.getByRole("button", { name: "Reconnect", exact: true }).click();
      await page.waitForURL(`${base}/?host=main`);
      await maintenanceLink.click();
      if (javaScriptEnabled) {
        await page.request.post(`${base}/test-remote-offline`);
        await skip.check();
        await confirmation.check();
        await submit.click();
        await page.locator('[data-maintenance][data-running="true"]').waitFor();
        assert(await skip.isChecked() && await skip.isDisabled(), "running maintenance did not freeze the submitted offline setting");
        assert.deepEqual(await form.evaluate(f => {
          const data = new FormData(f);
          return [data.getAll("selected"), data.getAll("skip_offline")];
        }), [["main", "remote"], ["yes"]], "locked fields lost their submitted values");
        await page.waitForFunction(() => document.querySelector("[data-maintenance]")?.textContent.includes("Selected agents and UIs verified. Skipped offline devices: remote."), null, { timeout: 90_000 });
        assert.equal(await page.locator("[data-maintenance] details").count(), 2);
        assert.equal(await page.locator("[data-maintenance-skipped]").count(), 1);
        assert((await page.locator("[data-maintenance-skipped]").textContent()).includes("remote · no updates submitted"));

        await page.request.post(`${base}/test-remote-online`);
        await page.goto(`${base}/?host=main&view=maintenance`);
        assert.equal(await skip.isChecked(), false, "a new run must not inherit skip by default");
        await confirmation.check();
        await submit.click();
        await page.waitForFunction(() => document.querySelector("[data-maintenance]")?.dataset.running === "true");
        assert(await skip.isDisabled(), "running maintenance allowed offline policy edits");
        assert(await confirmation.isDisabled(), "running maintenance allowed a new confirmation");
        await page.locator("[data-maintenance] details").first().evaluate(item => { item.open = true; });
        await page.locator("[data-maintenance] details > summary").first().focus();
        await page.evaluate(() => window.maintenanceFocusedSummary = document.activeElement);
        let releaseCompletion;
        const completionGate = new Promise(resolve => { releaseCompletion = resolve; });
        const completionURL = `${base}/?**`;
        const holdCompletion = async route => {
          await completionGate;
          await route.continue();
        };
        await page.route(completionURL, holdCompletion);
        const logs = page.getByRole("region", { name: /^Maintenance output for/ });
        assert.match(await page.locator("[data-maintenance] summary").first().innerText(), /^remote · agent · fleet\/worker · /);
        assert(await page.getByRole("region", { name: "Maintenance output for remote · agent · fleet/worker", exact: true }).isVisible());
        const readLog = async log => {
          await page.keyboard.press("Tab");
          assert(await log.evaluate(el => el === document.activeElement));
          const end = await log.evaluate(el => el.scrollHeight - el.clientHeight);
          assert(end > 0, "maintenance log must overflow for the scroll test");
          await page.keyboard.press("End");
          await page.waitForFunction(end => document.activeElement.scrollTop === end, end);
          return end;
        };
        await page.waitForFunction(() => document.querySelector("[data-maintenance] pre").textContent.includes("helper output"));
        assert(await page.evaluate(() => window.maintenanceFocusedSummary === document.activeElement), "poll replaced the focused disclosure");
        const firstPosition = await readLog(logs.first());
        await page.waitForFunction(() => document.querySelectorAll("[data-maintenance] pre")[1].textContent.includes("helper output"));
        assert.deepEqual(await logs.first().evaluate(el => [el === document.activeElement, el.scrollTop]), [true, firstPosition], "poll interrupted log reading");
        await page.waitForRequest(request => new URL(request.url()).pathname === new URL(`${base}/`).pathname && request.headers()["x-docklight-page"] === "1");
        // Reading can move while the completion refresh is still waiting on the network.
        await page.locator("[data-maintenance] details").nth(1).evaluate(item => { item.open = true; });
        await page.locator("[data-maintenance] details > summary").nth(1).focus();
        const secondPosition = await readLog(logs.nth(1));
        await page.evaluate(() => window.maintenanceCompletionLog = document.activeElement);
        releaseCompletion();
        await page.waitForFunction(() => !window.maintenanceCompletionLog.isConnected);
        await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
        await page.unroute(completionURL, holdCompletion);
        assert.deepEqual(await logs.nth(1).evaluate(el => [el === document.activeElement, el.scrollTop]), [true, secondPosition], "maintenance completion interrupted log reading");
        assert.equal(await logs.first().evaluate(el => el.scrollTop), firstPosition, "completion reset the other open log");
        assert.equal(await page.locator("[data-maintenance] details").first().evaluate(item => item.open), true, "maintenance completion collapsed an open log");
        assert.equal(await page.locator("[data-maintenance] details").nth(1).evaluate(item => item.open), true, "maintenance completion lost a disclosure opened during refresh");
        await page.waitForFunction(() => document.querySelector("[data-maintenance]")?.textContent.includes("All agents and UIs verified."), null, { timeout: 90_000 });
        assert.equal(await page.locator("[data-maintenance] details").count(), 4);
        const statusBottom = await page.locator("[data-maintenance] details").last().evaluate(item => item.getBoundingClientRect().bottom);
        const confirmationTop = await confirmation.locator("..").evaluate(item => item.getBoundingClientRect().top);
        const requiredGap = await page.evaluate(() => parseFloat(getComputedStyle(document.documentElement).fontSize));
        assert(confirmationTop - statusBottom >= requiredGap - 1, "maintenance confirmation too close to status details");
        await assertPlacement();
        await maintenanceLink.click();
        assert.equal(new URL(page.url()).searchParams.get("view"), "maintenance");
        await page.locator("[data-maintenance] details summary").first().click();
        assert((await page.locator("[data-maintenance] pre").first().textContent()).includes("<script>not executable</script>"));
        assert.equal(await page.locator("script:not([src])").count(), 0);
        assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true);
        // Master remains coordinator, but deselecting it submits only remote updates.
        await form.locator('input[type="checkbox"][name="selected"][value="main"]').uncheck();
        await confirmation.check();
        await submit.click();
        await page.waitForFunction(() => document.querySelector('[data-maintenance]')?.dataset.running === "true");
        await page.waitForFunction(() => document.querySelector('[data-maintenance]')?.dataset.running === "false", null, { timeout: 90_000 });
        assert.equal(await page.locator('[data-maintenance] details').count(), 2);
        assert.equal(await hosts.nth(0).isChecked(), true, "new run must default to all hosts");
        await page.request.post(`${base}/test-master-conflict`);
        await page.getByText("Master conflict — management blocked", { exact: true }).waitFor({ timeout: 30_000 });
        await assertHeader();
        await page.getByRole("link", { name: "Refresh maintenance status", exact: true }).click();
        await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
        await page.getByText("Master conflict — management blocked", { exact: true }).waitFor();
        assert.equal(await page.locator("[data-inventory]").count(), 0, "maintenance must not load unused inventory");
        assert.equal(await page.locator('[action$="/action"]').count(), 0);
        assert.equal(await maintenanceLink.count(), 0);
        await page.getByRole("button", { name: "Logout", exact: true }).click();
        await page.waitForURL(`${base}/login`);
      }
      assert.deepEqual(errors, []);
      await context.close();
    }
    console.log("PASS maintenance: styled errors, offline skipping, master-only controls, confirmation, progress, escaping, mobile, conflict blocking and logout");
  } finally { await browser.close(); }
})().catch(error => { console.error(error); process.exitCode = 1; });
