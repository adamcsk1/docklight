// Optional development-only dependency; not required to build or run the application.
const { chromium } = require("playwright");
const assert = require("node:assert/strict");
const fs = require("node:fs/promises");
const path = require("node:path");

async function checkContainerLogs(page, base, javaScriptEnabled) {
  const reads = [];
  page.on("request", request => {
    if (request.url().startsWith(`${base}/logs?`)) reads.push(new URL(request.url()).searchParams);
  });
  await page.setViewportSize({ width: 320, height: 700 });
  await page.goto(`${base}/?host=pi&job=logs-test&full=1`);
  const web = page.locator('details[data-project="web"]');
  if (!(await web.evaluate(el => el.open))) await web.locator(":scope > summary").press("Enter");
  await web.getByLabel("Target for web-running").selectOption("stack");
  await web.getByLabel("More actions for web-running").press("Enter");
  const link = web.getByRole("link", { name: "View logs for web-running" });
  const output = page.getByRole("region", { name: "Container log output" });
  const job = await page.locator("#operation-output").textContent();
  assert.equal(reads.length, 0, "inventory fetched container logs without a reader");
  if (javaScriptEnabled) await page.clock.install();
  await link.press("Enter");
  await output.filter({ hasText: "<script>container message</script>" }).waitFor();
  assert((await output.textContent()).startsWith("\ncontainer line"), "lost leading blank log line");
  assert.equal(await output.locator("script").count(), 0);
  assert.equal(reads[0].get("host"), "pi");
  assert.equal(reads[0].get("id"), "a".repeat(64));
  assert.equal(reads[0].has("scope"), false);
  const lines = page.getByRole("combobox", { name: "Lines", exact: true });
  assert.equal(await lines.inputValue(), "500");
  assert(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), "mobile logs overflow");
  await lines.selectOption("100");
  await page.getByLabel("Timestamps").check();
  if (!javaScriptEnabled) await page.getByRole("button", { name: "Refresh logs" }).press("Enter");
  await output.filter({ hasText: "2026-03-01T10:42:11Z" }).waitFor();
  assert.equal(reads.at(-1).get("tail"), "100");
  assert.equal(reads.at(-1).get("timestamps"), "true");
  if (!javaScriptEnabled) {
    assert.equal(await lines.inputValue(), "100");
    assert(await page.getByLabel("Timestamps").isChecked());
    await page.getByRole("link", { name: "Return to containers" }).press("Enter");
    await page.waitForURL(`${base}/?host=pi&full=1`);
    return;
  }
  const panel = page.locator("[data-container-logs]");
  const jump = panel.getByRole("button", { name: "Jump to latest" });
  assert(await output.evaluate(el => el.scrollTop > 0 && el.scrollHeight - el.clientHeight - el.scrollTop <= 2));
  await output.evaluate(el => { el.scrollTop = 0; });
  await jump.waitFor();
  const count = reads.length;
  await page.clock.fastForward(3500);
  const filter = panel.getByLabel("Filter lines");
  await filter.fill("CONTAINER MESSAGE");
  const visible = await output.textContent();
  assert.equal(visible, "2026-03-01T10:42:11Z <script>container message</script>");
  await page.evaluate(() => { navigator.clipboard.writeText = async text => { window.copied = text; }; });
  await panel.getByRole("button", { name: "Copy" }).click();
  assert.equal(await page.evaluate(() => window.copied), visible);
  const download = page.waitForEvent("download");
  await panel.getByRole("button", { name: "Download" }).click();
  assert.equal(await fs.readFile(await (await download).path(), "utf8"), visible);
  assert.equal(reads.length, count, "paused or filtered logs triggered a request");
  assert.doesNotMatch(await page.evaluate(() => JSON.stringify([localStorage, sessionStorage])), /container message/i);
  await filter.clear();
  await page.route(`${base}/logs?**`, route => route.fulfill({ status: 502, body: "private diagnostic" }), { times: 2 });
  await lines.selectOption("1000");
  await panel.getByRole("status").filter({ hasText: "Logs unavailable" }).waitFor();
  assert.equal(await lines.inputValue(), "100", "failed line change left the wrong limit selected");
  await page.getByLabel("Timestamps").press("Space");
  await panel.getByRole("status").filter({ hasText: "Logs unavailable" }).waitFor();
  assert(await page.getByLabel("Timestamps").isChecked(), "failed timestamp change disagrees with visible logs");
  assert.match(await output.textContent(), /container message/);
  assert.doesNotMatch(await panel.textContent(), /private diagnostic/);
  await panel.getByRole("button", { name: "Copy" }).click();
  assert.match(await panel.getByRole("status").textContent(), /last successful snapshot.*Visible logs copied/);
  await page.evaluate(() => { navigator.clipboard.writeText = () => new Promise(resolve => { window.finishCopy = resolve; }); });
  await panel.getByRole("button", { name: "Copy" }).click();
  await filter.fill("container message");
  await page.evaluate(() => window.finishCopy());
  assert.doesNotMatch(await panel.getByRole("status").textContent(), /Visible logs copied/);
  await filter.clear();
  const resumed = page.waitForResponse(response => response.url().startsWith(`${base}/logs?`) && response.ok());
  await jump.press("Enter");
  await resumed;
  await page.waitForFunction(() => document.querySelector("#container-output").scrollTop > 0);
  assert.equal(await page.locator("#operation-output").textContent(), job);

  // A poll can drop the last match while a keyboard user is on an export button.
  await filter.fill("container message");
  await page.evaluate(() => { navigator.clipboard.writeText = async () => { window.unexpectedCopy = true; }; });
  let downloaded = false;
  page.on("download", () => { downloaded = true; });
  const status = panel.getByRole("status");
  for (const name of ["Copy", "Download"]) {
    const button = panel.getByRole("button", { name });
    await button.focus();
    await page.route(`${base}/logs?**`, route => route.fulfill({
      contentType: "text/plain", headers: { "X-Docklight-Log-Truncated": "1" }, body: "other line\n",
    }), { times: 1 });
    await page.clock.fastForward(3500);
    await status.filter({ hasText: "No matching lines" }).waitFor();
    assert(await button.evaluate(el => document.activeElement === el), `${name} lost focus on refresh`);
    assert(await button.isDisabled());
    await page.keyboard.press("Enter");
    assert.match(await status.textContent(), /Earlier output truncated/);
    await filter.fill("truncated");
    assert.equal(await output.textContent(), "", "truncation notice became a search result");
    await filter.fill("other");
    assert.equal(await output.textContent(), "other line");
    assert.match(await status.textContent(), /Earlier output truncated/);
    await filter.fill("container message");
    await page.clock.fastForward(3500);
    await output.filter({ hasText: "container message" }).waitFor();
    assert(await button.isEnabled());
    assert.doesNotMatch(await status.textContent(), /Earlier output truncated/);
  }
  assert(!await page.evaluate(() => window.unexpectedCopy), "disabled Copy changed the clipboard");
  assert(!downloaded, "disabled Download exported an empty file");
  const lastGood = await output.textContent();
  await page.route(`${base}/logs?**`, route => route.fulfill({
    status: 502, body: "Error grabbing logs: private diagnostic",
  }), { times: 1 });
  await page.clock.fastForward(3500);
  await status.filter({ hasText: "Logs unavailable" }).waitFor();
  assert.match(await status.textContent(), /last successful snapshot/);
  assert.equal(await output.textContent(), lastGood, "failed poll replaced filtered logs");
  const failedReads = reads.length;
  await page.clock.fastForward(3500);
  assert.equal(reads.length, failedReads, "failed poll did not pause following");
  await filter.clear();
  assert.doesNotMatch(await panel.textContent(), /private diagnostic/);
  await jump.click();
  await status.filter({ hasText: "Following every 3 seconds" }).waitFor();

  // Hold response bodies even after abort to exercise stale-result guards.
  await page.evaluate(() => {
    const native = window.fetch;
    window.logReads = [];
    window.fetch = async (url, options) => {
      if (!String(url).includes("/logs?")) return native(url, options);
      const response = new Response("pending");
      response.text = () => new Promise(resolve => window.logReads.push({ signal: options.signal, resolve }));
      return response;
    };
  });
  await page.clock.fastForward(3500);
  await page.waitForFunction(() => window.logReads.length === 1);
  await page.clock.fastForward(3500);
  assert.equal(await page.evaluate(() => window.logReads.length), 1, "overlapping log polls");
  await page.getByLabel("Timestamps").uncheck();
  await page.waitForFunction(() => window.logReads.length === 2);
  for (const name of ["Copy", "Download"]) {
    assert(await panel.getByRole("button", { name }).isDisabled(), `${name} exported logs before new options applied`);
  }
  await panel.getByRole("button", { name: "Pause logs" }).click();
  assert(await page.getByLabel("Timestamps").isChecked(), "cancelled change left controls out of sync with displayed logs");
  await jump.click();
  await page.waitForFunction(() => window.logReads.length === 3);
  await panel.getByRole("button", { name: "Close logs" }).press("Enter");
  assert(await link.evaluate(el => el === document.activeElement));
  assert.equal(await page.locator("#container-output").textContent(), "");
  await link.press("Enter");
  await page.waitForFunction(() => window.logReads.length === 4);
  await filter.fill("pending");
  assert.match(await panel.getByRole("status").textContent(), /Loading logs/);
  await filter.clear();
  await page.evaluate(() => window.logReads.slice(0, 3).forEach(read => read.resolve("stale logs")));
  assert.equal(await output.textContent(), "");
  await page.getByLabel("Docker host").selectOption("local");
  await page.waitForURL(url => url.searchParams.get("host") === "local");
  assert(await page.evaluate(() => window.logReads.every(read => read.signal.aborted)));
  await page.evaluate(() => window.logReads[3].resolve("wrong host"));
  await page.locator("[data-inventory]").waitFor();
  assert.equal(await page.locator("[data-view-logs]").count(), 0, "logs offered on a legacy agent");
  assert.doesNotMatch(await page.locator("main").textContent(), /wrong host|container message/);
}

(async () => {
  const base = process.argv[2];
  assert(base, "UI fixture URL required");
  const browser = await chromium.launch({ headless: true, channel: process.env.PLAYWRIGHT_BROWSER_CHANNEL || undefined });
  try {
    for (const javaScriptEnabled of [true, false]) {
      const page = await browser.newPage({ javaScriptEnabled, viewport: { width: 320, height: 256 } });
      await page.goto(`${base}/login`);
      const password = page.getByLabel("Admin password");
      await password.fill("wrong");
      await password.press("Enter");
      await page.getByRole("alert").waitFor();
      await page.locator('input[aria-invalid="true"][aria-describedby="login-error"]:focus').waitFor();
      await password.fill("pw");
      await password.press("Enter");
      await page.waitForURL(`${base}/`);
      const posts = [];
      let release;
      const gate = new Promise(resolve => { release = resolve; });
      await page.route(`${base}/action`, async route => {
        const body = new URLSearchParams(route.request().postData());
        posts.push([body.get("operation"), body.get("scope"), body.get("confirmed")]);
        await gate;
        const location = `${base}/?host=pi&job=explicit-${body.get("operation")}`;
        if (javaScriptEnabled) await route.fulfill({ json: { location } });
        else await route.fulfill({ status: 303, headers: { location } });
      });
      const enterOnCheckbox = async field => {
        await field.press("Enter");
        await field.press("Space");
        assert(await field.isChecked(), "Space did not check confirmation");
        await field.press("Enter");
        assert.deepEqual(posts, [], "Enter on a checkbox sent a management request");
        await field.press("Space");
      };
      await page.goto(`${base}/?host=pi&view=cleanup&full=1`);
      assert.equal(await page.locator("#images .resource-id:visible").count(), 2);
      for (const field of await page.locator("#volumes [type=checkbox]").all()) await enterOnCheckbox(field);
      await page.goto(`${base}/?host=pi&job=previous&output=hidden&full=1`);
      for (const summary of await page.locator(".stack-summary, .secondary-actions > summary").all()) await summary.press("Enter");
      await enterOnCheckbox(page.getByLabel("Confirm management update for docklight-agent"));
      await enterOnCheckbox(page.getByLabel("Confirm deletion for standalone"));
      const rollback = page.getByRole("form", { name: "Rollback for web-stopped" });
      const recovery = rollback.getByLabel("Confirm rollback of web/worker");
      await rollback.getByRole("button", { name: "Roll back", exact: true }).press("Enter");
      assert(await recovery.evaluate(el => el === document.activeElement && el.validity.valueMissing));
      await enterOnCheckbox(recovery);
      assert.match(await rollback.innerText(), /sha256:b{64}/);
      const form = page.getByRole("form", { name: "Actions for web-stopped" });
      const scope = form.getByLabel("Target for web-stopped");
      const confirm = form.getByLabel("Confirm deletion for web-stopped");
      // Cached stylesheets from before scope filtering show all three descriptions.
      const legend = await form.evaluate(form => {
        const sheet = document.styleSheets[0];
        sheet.disabled = true;
        const text = form.querySelector(".scope-summary").innerText;
        sheet.disabled = false;
        return text;
      });
      assert(legend.includes("Service: all replicas of worker in stack web."));
      assert(legend.includes("Whole stack: Start, Stop, Recreate and Delete stopped apply to all existing services in web."));
      assert(legend.includes("Build targets only services with a build definition. Upgrade targets only services without one."));
      assert(legend.includes("This container: start, stop or delete web-stopped only."));
      for (const value of ["service", "", "stack"]) {
        await scope.selectOption(value);
        assert(await form.locator(`[data-scope="${value}"]`).isVisible());
        assert.equal(await form.locator("[data-scope]:visible").count(), 1);
        for (const action of ["build", "recreate", "upgrade"]) {
          const button = form.locator(`button[value="${action}"]`);
          const available = value === "stack" || (value === "service" && action !== "upgrade");
          assert.equal(await button.isVisible(), available, `${action} visibility for ${value || "one container"}`);
          if (javaScriptEnabled) assert.equal(await button.isEnabled(), available, `${action} enabled for ${value || "one container"}`);
        }
        await enterOnCheckbox(confirm);
      }
      assert(await form.getByRole("button", { name: "Upgrade registry services in stack web", exact: true }).isVisible(),
        "stack upgrade named the buildable service it excludes");
      const remove = form.getByRole("button", { name: "Delete stopped: web-stopped" });
      await remove.press("Enter");
      assert(await confirm.evaluate(el => el === document.activeElement && el.validity.valueMissing));
      if (javaScriptEnabled) {
        assert(await confirm.evaluate(el => el.getAttribute("aria-describedby").includes("field-error")));
        const error = await form.locator("#field-error").boundingBox();
        assert(error.y >= 0 && error.y + error.height <= 256, "confirmation error outside viewport");
        await confirm.check();
        await scope.selectOption("service");
        assert(!(await confirm.isChecked()), "scope change retained consent");
        await scope.selectOption("stack");
      }
      await confirm.press("Space");
      assert.deepEqual(posts, []);
      const pending = page.waitForRequest(`${base}/action`);
      if (!javaScriptEnabled) release();
      await remove.press("Enter");
      await pending;
      if (javaScriptEnabled) {
        assert(await remove.evaluate(b => b === document.activeElement && getComputedStyle(b).opacity === "1" && getComputedStyle(b).outlineStyle !== "none"), "pending action hid keyboard focus");
        assert(await scope.isDisabled() && await confirm.isDisabled(), "pending deletion allowed target or consent edits");
        assert.equal(await scope.inputValue(), "stack");
        assert.match(await page.locator("[data-submission-status]").textContent(), /Waiting for agent acceptance/);
        await page.keyboard.press("Tab");
        const moved = await page.evaluateHandle(() => document.activeElement);
        release();
        const result = page.getByRole("link", { name: "View accepted operation and refresh controls" });
        await result.waitFor();
        assert(await moved.evaluate(el => el !== document.body && el === document.activeElement), "late acceptance stole focus");
        await result.focus();
        assert.match(await page.locator("[data-submission-status]").textContent(), /^Operation accepted\./, "old job replaced acceptance feedback");
        assert.equal(await page.locator("[data-ui-status]").textContent(), "", "old job announced success over a newer acceptance");
        assert(await remove.isDisabled(), "old inventory refresh unlocked the accepted action");
        assert(await result.evaluate(link => link === document.activeElement), "old inventory refresh lost result link focus");
        await page.keyboard.press("Enter");
      }
      await page.waitForURL(`${base}/?host=pi&job=explicit-delete`);
      assert.deepEqual(posts, [["delete", "stack", "yes"]], "explicit delete sent the wrong action or scope");
      await page.goto(`${base}/?host=pi&full=1`);
      const web = page.locator('details[data-project="web"]');
      if (!(await web.evaluate(el => el.open))) await web.locator(":scope > summary").click();
      assert.equal(await page.locator('button[value="restart"]').count(), 2, "restart offered on stopped or protected containers");
      const taskRestart = web.locator('button[aria-label="Restart web-task"]');
      for (const target of ["service", "stack", ""]) {
        await web.getByLabel("Target for web-task").selectOption(target);
        assert.equal(await taskRestart.isVisible(), !target, "one-off task restart needs This container");
        if (javaScriptEnabled) assert.equal(await taskRestart.isEnabled(), !target);
      }
      await web.getByLabel("Target for web-running").selectOption("stack");
      assert.match(await web.getByRole("form", { name: "Actions for web-running" }).innerText(), /Restart affects running containers only/);
      const restart = page.waitForRequest(`${base}/action`);
      await web.getByRole("button", { name: "Restart web-running", exact: true }).press("Enter");
      await restart;
      await page.waitForURL(`${base}/?host=pi&job=explicit-restart`);
      assert.deepEqual(posts.at(-1), ["restart", "stack", null]);
      if (javaScriptEnabled) {
        await page.unroute(`${base}/action`);
        await page.goto(`${base}/?host=pi&job=previous&output=hidden&full=1`);
        const stack = page.locator('details[data-project="web"]');
        if (!(await stack.evaluate(el => el.open))) await stack.locator(":scope > summary").click();
        for (const rejected of [true, false]) {
          await page.route(`${base}/action`, route => route.fulfill({
            status: 502, headers: rejected ? { "X-Docklight-Outcome": "rejected" } : {},
            body: '<p role="alert">New action failed.</p>',
          }), { times: 1 });
          await form.getByRole("button", { name: "Start web-stopped", exact: true }).press("Enter");
          const alert = page.locator("[data-request-error]:focus");
          await alert.waitFor();
          assert(await page.locator(".operation-summary").isVisible());
          assert(await page.locator("#operation-output").isHidden());
          assert.equal(await page.locator("[data-ui-status]").textContent(), "", "old job announced success over a newer failure");
          assert.match(await alert.textContent(), rejected ? /New action failed/ : /Check host state before retrying/);
          assert.equal(await scope.isEnabled(), rejected);
        }
      }
      await checkContainerLogs(page, base, javaScriptEnabled);
      await page.close();
    }
    for (const [width, height] of [[1440, 1000], [900, 1000], [390, 844], [320, 700]]) {
      const context = await browser.newContext({ viewport: { width, height }, javaScriptEnabled: false, extraHTTPHeaders: { "X-Docklight-Full": "1" } });
      const page = await context.newPage();
      const screenshots = process.env.DOCKLIGHT_UI_SCREENSHOT_DIR;
      const label = new URL(base).pathname.replaceAll("/", "") || "root";
      const errors = [];
      page.on("pageerror", error => errors.push(error.message));
      page.on("console", message => { if (message.type() === "error") errors.push(message.text()); });
      const assertLayout = async () => {
        const metrics = await page.evaluate(() => ({
          width: window.innerWidth,
          contentWidth: document.documentElement.scrollWidth,
          background: getComputedStyle(document.body).backgroundColor,
          font: getComputedStyle(document.body).fontFamily,
          inlineContent: document.querySelectorAll("script:not([src]),style,[style]").length,
        }));
        assert(metrics.contentWidth <= metrics.width, `page overflow at ${metrics.width}px: ${JSON.stringify(metrics)}`);
        assert.equal(metrics.background, "rgb(8, 9, 11)");
        assert.equal(metrics.font, "monospace");
        assert.equal(metrics.inlineContent, 0);
        if (metrics.width <= 672) {
          for (const control of await page.locator(".button:visible, .nav a:visible").all()) {
            assert((await control.boundingBox()).height >= 44, "mobile touch control smaller than 44px");
          }
        }
      };
      let jobID;
      const waitForJob = async (view = "") => {
        await page.waitForURL(url => url.searchParams.get("host") === "pi" && url.searchParams.get("job") && url.searchParams.get("job") !== jobID && (url.searchParams.get("view") || "") === view);
        jobID = new URL(page.url()).searchParams.get("job");
      };
      await page.goto(`${base}/login`);
      await assertLayout();
      const loginPanel = await page.locator(".login-panel").boundingBox();
      assert(loginPanel.width <= 448 && loginPanel.x >= 0, "login panel no longer uses the original responsive card");
      if (screenshots) {
        await fs.mkdir(screenshots, { recursive: true });
        await page.screenshot({ path: path.join(screenshots, `${label}-${width}-login.png`) });
      }
      assert.equal(await page.locator('input[name="username"]').count(), 0);
      await page.getByLabel("Admin password").fill("pw");
      await page.getByRole("button", { name: "Login", exact: true }).click();
      await page.waitForURL(`${base}/`);
      assert.equal(await page.title(), "Containers · Docklight");
      assert.equal(await page.locator('.host-form [data-build-component="agent"]').textContent(), "aaaaaaa");
      const builds = page.locator(".build-info summary");
      await builds.press("Enter");
      assert.equal(await page.locator('[data-full-commit="agent"]:visible').textContent(), "a".repeat(40));
      assert(await page.locator('[data-full-commit="ui"]').isVisible());
      await assertLayout();
      await builds.press("Space");
      assert(!(await page.locator('[data-full-commit="agent"]').isVisible()));
      if (width === 1440) {
        const session = (await context.cookies()).find(cookie => cookie.name === "docklight_session");
        assert(session, "login did not create a session");
        const assertSession = async (reason = "viewport/device switch") => {
          assert.equal(page.url(), `${base}/`, `${reason} sent authenticated user to login`);
          assert.equal(await page.title(), "Containers · Docklight");
          assert.equal((await context.cookies()).find(cookie => cookie.name === "docklight_session")?.value, session.value, "viewport/device switch changed the session cookie");
          await assertLayout();
        };
        for (const viewport of [{ width: 390, height: 844 }, { width: 1440, height: 1000 }, { width: 320, height: 700 }, { width: 900, height: 1000 }]) {
          await page.setViewportSize(viewport);
          await page.reload();
          await assertSession();
        }
        // DevTools device mode also changes user agent and mobile metrics.
        const desktopAgent = await page.evaluate(() => navigator.userAgent);
        const cdp = await context.newCDPSession(page);
        await cdp.send("Emulation.setUserAgentOverride", { userAgent: "Mozilla/5.0 (Linux; Android 14; Pixel 7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Mobile Safari/537.36", platform: "Android" });
        await cdp.send("Emulation.setDeviceMetricsOverride", { width: 390, height: 844, deviceScaleFactor: 2, mobile: true });
        await page.reload();
        await assertSession();
        await cdp.send("Emulation.setUserAgentOverride", { userAgent: desktopAgent, platform: "" });
        await cdp.send("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: 1, mobile: false });
        await cdp.detach();
        await page.setViewportSize({ width, height });
        await page.reload();
        await assertSession();
        // Reloading/restoring the login URL must not show an authenticated user a login form.
        await page.goto(`${base}/login`);
        await assertSession("login-URL restoration");
        console.log(`PASS ${label}: same-session resize, mobile user agent/device emulation, reload and login-URL restoration`);
      }
      await assertLayout();
      assert.equal(await page.locator("details.stack-group[open]").count(), 0);
      for (const group of await page.locator("details.stack-group").all()) await group.locator(":scope > summary").click();
      for (const name of ["Containers in docklight", "Containers in web", "Standalone containers"]) assert.equal(await page.getByRole("table", { name, exact: true }).count(), 1);
      assert.equal(await page.locator("#volumes").isVisible(), false, "cleanup should not crowd container screen");
      const webGroup = page.locator('details.stack-group[aria-label="Compose stack web"]');
      assert((await webGroup.locator(":scope > summary").textContent()).includes("1/2 running"));
      assert.equal(await webGroup.getByRole("row").count(), 3);
      assert.equal(await page.locator('#activity, [href="#activity"], .activity-list, .activity-item').count(), 0);
      await webGroup.locator(":scope > summary").click();
      assert.equal(await webGroup.evaluate(group => group.open), false);
      assert.equal(await webGroup.getByRole("row").count(), 0);
      await webGroup.locator(":scope > summary").press("Space");
      assert.equal(await webGroup.evaluate(group => group.open), true);
      const row = name => page.getByRole("row").filter({ has: page.getByText(name, { exact: true }) });
      assert.equal(await page.locator('button[value="restart"]').count(), 0, "restart offered on an older agent");
      assert.equal(await webGroup.locator(":scope > summary .badge-unhealthy").innerText(), "1 unhealthy");
      assert(await row("web-running").locator(".badge-unhealthy").isVisible());
      assert(await row("web-stopped").getByText("OOM killed", { exact: true }).isVisible());
      assert(await row("docklight-ui-2").getByText("Health unknown", { exact: true }).isVisible());
      assert.doesNotMatch(await row("docklight-ui-2").textContent(), /Automatic restarts/);
      const ports = row("web-running").locator(".container-ports");
      assert.equal(await ports.evaluate(item => item.open), false);
      await ports.locator("summary").press("Enter");
      assert.deepEqual(await ports.locator("p").allTextContents(), [
        "53/udp · No host binding", "0.0.0.0:8080 → 80/tcp", "[2001:db8::1]:8080 → 80/tcp",
        "0.0.0.0:8081 → 81/tcp", "IPv6 routed (no host port) → 81/tcp",
      ]);
      assert.equal(await ports.locator("a").count(), 0);
      assert(await row("standalone").getByText("Host network", { exact: true }).isVisible());
      await assertLayout();
      assert.equal(await row("web-running").getByLabel("Target").isVisible(), true, "primary action target hidden behind secondary actions");
      for (const summary of await page.locator(".secondary-actions > summary").all()) await summary.click();
      assert.equal(await page.locator("#containers .resource-id:visible").count(), 6, "container identifiers hidden");
      assert.equal(await row("web-running").getByRole("button", { name: "Delete stopped: web-running", exact: true }).isDisabled(), true);
      assert(await row("web-running").getByLabel("Confirm deletion for web-running").isDisabled());
      assert.equal(await row("docklight-agent").getByRole("button").count(), 1);
      assert.equal(await row("docklight-agent").getByRole("button", { name: "Update docklight-agent", exact: true }).count(), 1);
      assert.equal(await row("standalone").getByRole("button", { name: /^Recreate\b/i }).count(), 0);
      assert.equal(await row("web-stopped").getByRole("button", { name: "Build web-stopped", exact: true }).count(), 1);
      for (const name of ["web-running", "docklight-agent", "standalone"]) assert.equal(await row(name).getByRole("button", { name: /^Build\b/i }).count(), 0);
      assert((await webGroup.getByRole("row").filter({ has: page.getByText("web-running", { exact: true }) }).textContent()).includes("Build and rollback unavailable: Compose config unavailable"));
      if (screenshots) {
        await page.screenshot({ path: path.join(screenshots, `${label}-${width}.png`) });
      }
      // The host selector must work without JavaScript and carry through every action.
      await page.getByLabel("Docker host").selectOption("pi");
      await page.getByRole("button", { name: "Reconnect", exact: true }).click();
      await page.waitForURL(`${base}/?host=pi`);
      assert.equal(await page.locator('[data-build-component="agent"]').textContent(), "bbbbbbb", "host switch retained old agent commit");
      await webGroup.locator(":scope > summary").click();
      await row("web-stopped").getByRole("button", { name: "Start web-stopped", exact: true }).click();
      await waitForJob();
      await assertLayout();
      assert((await page.getByLabel("Operation output").textContent()).includes("<script>not executable</script>"));
      const summary = page.locator(".operation-summary");
      assert.match(await summary.textContent(), /start service via\s+web-stopped/);
      assert.equal(await summary.locator("time").textContent(), "Started 2026-03-01 10:42 UTC");
      const title = await summary.locator("[data-operation-container]").boundingBox();
      const status = await page.locator("[data-operation-status]").boundingBox();
      assert((await summary.boundingBox()).height >= 44, "operation summary has a small hit target");
      if (width >= 900) {
        assert(Math.abs(title.y + title.height / 2 - status.y - status.height / 2) <= 2, "operation title/status not vertically aligned");
        assert(status.x - title.x - title.width <= 25, "status pill separated from operation target");
      }
      const jobURL = page.url();
      await summary.press("Space");
      assert.equal(await page.getByLabel("Operation output").isVisible(), false);
      assert(await summary.evaluate(el => document.activeElement === el && getComputedStyle(el).outlineStyle !== "none"));
      assert(await page.locator("[data-operation-status]").isVisible());
      await summary.press("Enter");
      assert(await page.getByLabel("Operation output").isVisible());
      await summary.press("Enter");
      assert.equal(page.url(), jobURL);
      await webGroup.locator(":scope > summary").click();
      await row("web-stopped").getByLabel("More actions for web-stopped").click();
      await row("web-stopped").getByRole("button", { name: "Build web-stopped", exact: true }).click();
      await waitForJob();
      assert.equal(await page.getByLabel("Operation output").isVisible(), true, "new operation must reopen output");
      // Required confirmation must stop an unchecked resource delete in the browser.
      await page.getByRole("navigation", { name: "Main navigation" }).getByRole("link", { name: "cleanup", exact: true }).click();
      for (const name of ["Images", "Volumes", "Networks"]) assert.equal(await page.getByRole("table", { name, exact: true }).count(), 1);
      assert.equal(await row("used-volume").locator("form").count(), 0);
      assert.equal(await row("bridge").locator("form").count(), 0);
      const unused = row("unused-volume");
      await unused.getByRole("button", { name: "Delete volume unused-volume", exact: true }).click();
      assert.equal(await unused.getByRole("checkbox").evaluate(input => input.validity.valueMissing), true);
      await unused.getByRole("checkbox").check();
      await unused.getByRole("button", { name: "Delete volume unused-volume", exact: true }).click();
      await waitForJob("cleanup");
      assert.equal(await page.getByRole("heading", { level: 1 }).textContent(), "Cleanup");
      await assertLayout();
      for (const [kind, title] of [["image", "Images"], ["volume", "Volumes"], ["network", "Networks"]]) {
        await page.goto(`${base}/?host=pi&view=cleanup`);
        const cleanup = page.getByRole("form", { name: `Remove all unused ${title}`, exact: true });
        assert((await cleanup.textContent()).includes("1 unused, unprotected"));
        if (kind === "volume") assert((await cleanup.textContent()).includes("Permanently delete all unused volumes and their data"));
        await cleanup.getByRole("button").click();
        assert.equal(await cleanup.getByRole("checkbox").evaluate(input => input.validity.valueMissing), true);
        await cleanup.getByRole("checkbox").check();
        await cleanup.getByRole("button").click();
        await waitForJob("cleanup");
      }
      await page.goto(`${base}/?host=pi&view=cleanup`);
      for (const section of ["images", "networks"]) {
        await page.getByRole("navigation", { name: "Cleanup sections" }).getByRole("link", { name: section, exact: false }).click();
        await page.waitForURL(`${base}/?host=pi&view=cleanup#${section}`);
        const target = await page.locator(`#${section}`).boundingBox();
        const topbar = await page.locator(".topbar").boundingBox();
        assert(target.y >= topbar.y + topbar.height, `navigation hides ${section} heading: target=${JSON.stringify(target)}, topbar=${JSON.stringify(topbar)}`);
      }
      await page.getByRole("navigation", { name: "Cleanup sections" }).getByRole("link", { name: "Volumes", exact: true }).click();
      await page.waitForURL(`${base}/?host=pi&view=cleanup#volumes`);
      const section = await page.locator("#volumes").boundingBox();
      const bar = await page.locator(".topbar").boundingBox();
      assert(section.y >= bar.y + bar.height, "sticky navigation hides the section heading");
      if (screenshots) await page.screenshot({ path: path.join(screenshots, `${label}-${width}-volumes.png`) });
      assert.deepEqual(errors, [], `browser errors at ${width}px`);
      await page.getByRole("button", { name: "Logout", exact: true }).click();
      await page.waitForURL(`${base}/login`);
      console.log(`PASS ${label}: ${width}x${height}, JavaScript disabled, stack groups/keyboard collapse/counts, no overflow/CSP errors, forms and host routing checked`);
      await context.close();
    }
    {
      const context = await browser.newContext({ viewport: { width: 390, height: 844 } });
      const page = await context.newPage();
      await page.goto(`${base}/login`);
      await page.getByLabel("Admin password").fill("pw");
      await page.getByRole("button", { name: "Login", exact: true }).click();
      await page.waitForURL(`${base}/`);
      await page.getByLabel("Docker host").selectOption("pi");
      await page.waitForURL(`${base}/?host=pi`);
      for (const title of ["Images", "Volumes", "Networks"]) {
        await page.goto(`${base}/?host=pi&view=cleanup`);
        const cleanup = page.getByRole("form", { name: `Remove all unused ${title}`, exact: true });
        let submissions = 0;
        const count = request => { if (request.method() === "POST" && new URL(request.url()).pathname.endsWith("/action")) submissions++; };
        page.on("request", count);
        await cleanup.getByRole("button").click();
        assert.equal(await cleanup.getByRole("checkbox").evaluate(input => input.validity.valueMissing), true);
        assert.equal(submissions, 0);
        await cleanup.getByRole("checkbox").check();
        const response = page.waitForResponse(response => response.request().method() === "POST" && new URL(response.url()).pathname.endsWith("/action"));
        await cleanup.getByRole("button").click();
        await response;
        await page.waitForURL(url => url.searchParams.get("host") === "pi" && url.searchParams.get("view") === "cleanup" && url.searchParams.has("job"));
        assert.equal(await page.getByRole("heading", { level: 1 }).textContent(), "Cleanup");
        assert.equal(submissions, 1, "cleanup submitted more than once");
        page.off("request", count);
      }
      await context.close();
      console.log(`PASS ${base}: confirmed bulk cleanup for all resource types with JavaScript`);
    }
    for (const storageBlocked of [false, true]) {
      const context = await browser.newContext({ viewport: { width: 1440, height: 1000 } });
      if (storageBlocked) {
        await context.addInitScript(() => {
          for (const storage of ["localStorage", "sessionStorage"]) {
            Object.defineProperty(window, storage, { get() { throw new DOMException("Storage disabled for test", "SecurityError"); } });
          }
        });
      }
      const page = await context.newPage();
      const errors = [];
      page.on("pageerror", error => errors.push(error.message));
      page.on("console", message => { if (message.type() === "error") errors.push(message.text()); });
      await page.goto(`${base}/login`);
      await page.getByLabel("Admin password").fill("pw");
      await page.getByRole("button", { name: "Login", exact: true }).click();
      await page.waitForURL(`${base}/`);
      await page.locator("[data-inventory]").waitFor();
      assert.equal(await page.locator("details.stack-group[open]").count(), 0, "new accordion state must be collapsed");
      const web = page.locator('details.stack-group[data-project="web"]');
      const agent = page.locator('details.stack-group[data-project="docklight"]');
      const standalone = page.locator('details.stack-group[data-project=""]');
      const prefix = new URL(base).pathname.replace(/\/$/, "");
      const key = `docklight:accordion:${prefix}/`;
      const waitStored = (project, open) => page.waitForFunction(([key, project, open]) =>
        JSON.parse(sessionStorage.getItem(key))?.groups["stack:" + project] === open, [key, project, open]);
      let other;
      if (!storageBlocked) {
        const legacy = "docklight:accordion:" + JSON.stringify([prefix, "local", "web"]);
        await page.evaluate(([key, legacy]) => {
          sessionStorage.setItem(key, "invalid-state");
          sessionStorage.setItem("docklight:accordion:/other/", "preserve");
          localStorage.setItem(legacy, "open");
          localStorage.setItem('docklight:accordion:["/other","local","web"]', "open");
        }, [key, legacy]);
        await page.reload();
        assert.equal(await web.evaluate(group => group.open), false, "invalid saved state must stay collapsed");
        assert.equal(await page.evaluate(key => localStorage.getItem(key), legacy), null);
        assert.equal(await page.evaluate(() => localStorage.getItem('docklight:accordion:["/other","local","web"]')), "open");
      }
      await web.locator(":scope > summary").click();
      assert.equal(await web.evaluate(group => group.open), true);
      if (storageBlocked) {
        await page.reload();
        assert.equal(await web.evaluate(group => group.open), false);
        await web.locator(":scope > summary").press("Space");
        assert.equal(await web.evaluate(group => group.open), true, "blocked storage must not break native controls");
      } else {
        await waitStored("web", true);
        other = await context.newPage();
        await other.goto(`${base}/`);
        await other.locator("[data-inventory]").waitFor();
        assert.equal(await other.locator("details.stack-group[open]").count(), 0, "fresh tab inherited expanded groups");
        await other.locator('details.stack-group[data-project="web"] > summary').click();
        await other.waitForFunction(key => sessionStorage.getItem(key) !== null, key);
        await page.reload();
        assert.equal(await web.evaluate(group => group.open), true, "expanded state was not restored");
        assert.equal(await agent.evaluate(group => group.open), false, "another stack inherited the expanded state");
        await web.locator(":scope > summary").click();
        await waitStored("web", false);
        await page.reload();
        assert.equal(await web.evaluate(group => group.open), false, "collapsed state was not restored");
        await web.locator(":scope > summary").click();
        await waitStored("web", true);
        await page.getByRole("button", { name: "Reconnect", exact: true }).click();
        await page.waitForURL(`${base}/?host=local`);
        assert.equal(await web.evaluate(group => group.open), true, "same-host reconnect cleared the stack");
        await page.getByLabel("Docker host").selectOption("pi");
        await page.waitForURL(`${base}/?host=pi`);
        assert.equal(await page.locator("details.stack-group[open]").count(), 0, "another host inherited saved stack state");
        await agent.locator(":scope > summary").click();
        await waitStored("docklight", true);
        await page.getByLabel("Docker host").selectOption("local");
        await page.waitForURL(`${base}/?host=local`);
        assert.equal(await web.evaluate(group => group.open), false, "returning to a host restored its old state");
        assert.equal(await agent.evaluate(group => group.open), false);
        assert.equal(await standalone.evaluate(group => group.open), false);
        await web.locator(":scope > summary").click();
        await waitStored("web", true);
        await standalone.locator(":scope > summary").click();
        await waitStored("", true);
        const session = (await context.cookies()).find(cookie => cookie.name === "docklight_session").value;
        const saved = await page.evaluate(key => sessionStorage.getItem(key), key);
        assert(!saved.includes(session) && !saved.includes(await page.locator('.topbar [name="csrf_token"]').inputValue()), "stored a credential");
        for (const width of [390, 1440]) {
          await page.setViewportSize({ width, height: 1000 });
          await page.reload();
          assert.equal(await web.evaluate(group => group.open), true);
          assert.equal(await standalone.evaluate(group => group.open), true);
          assert.equal((await context.cookies()).find(cookie => cookie.name === "docklight_session")?.value, session);
        }
      }
      assert.deepEqual(errors, [], "accordion storage caused browser/CSP errors");
      await page.getByRole("button", { name: "Logout", exact: true }).click();
      await page.waitForURL(`${base}/login`);
      if (!storageBlocked) {
        assert.equal(await page.evaluate(key => sessionStorage.getItem(key), key), null, "logout retained accordion state");
        assert.equal(await page.evaluate(() => sessionStorage.getItem("docklight:accordion:/other/")), "preserve");
        await page.getByLabel("Admin password").fill("pw");
        await page.getByRole("button", { name: "Login", exact: true }).click();
        await page.waitForURL(`${base}/`);
        await other.reload();
        await other.locator("[data-inventory]").waitFor();
        assert.equal(await other.locator("details.stack-group[open]").count(), 0, "another tab restored a previous login's preferences");
        await other.close();
        await web.locator(":scope > summary").click();
        await waitStored("web", true);
        await context.clearCookies();
        await page.getByRole("button", { name: "Reconnect", exact: true }).click();
        await page.waitForURL(`${base}/login?expired=1`);
        assert.equal(await page.evaluate(key => sessionStorage.getItem(key), key), null, "expired session retained accordion state");
      }
      console.log(`PASS ${base}: accordion persistence ${storageBlocked ? "storage-disabled fallback" : "same-tab reload, reconnect, host reset, logout and resize"}`);
      await context.close();
    }
    {
      const context = await browser.newContext({ viewport: { width: 390, height: 844 } });
      const page = await context.newPage();
      const errors = [];
      page.on("pageerror", error => errors.push(error.message));
      await page.goto(`${base}/login`);
      await page.getByLabel("Admin password").fill("pw");
      await page.getByRole("button", { name: "Login", exact: true }).click();
      await page.waitForURL(`${base}/`);
      await page.waitForLoadState("load");
      await page.locator("[data-inventory]").waitFor();
      // Hold AJAX before network I/O, then release the real request.
      const holdSubmission = () => page.evaluate(() => {
        window.nativeFetch ||= window.fetch;
        window.pendingSubmissions = 0;
        window.pendingForm = null;
        window.fetch = async (...args) => {
          if (args[1]?.headers?.["X-Docklight-Page"] === "1") {
            window.pendingSubmissions++;
            await new Promise(resolve => { window.pendingForm = resolve; });
          }
          return window.nativeFetch(...args);
        };
      });
      for (const autoSelect of [true, false]) {
        const target = `${base}/?host=pi`;
        await holdSubmission();
        await page.evaluate(auto => {
          const select = document.querySelector(".host-form select");
          if (auto) { select.value = "pi"; select.dispatchEvent(new Event("change", { bubbles: true })); }
          else document.querySelector(".host-form").requestSubmit();
        }, autoSelect);
        await page.waitForFunction(() => !!window.pendingForm);
        const feedback = await page.evaluate(() => ({
          status: document.querySelector("[data-ui-status]").textContent,
          hostDisabled: document.querySelector(".host-form select").disabled,
          enabledActions: document.querySelectorAll('.container-actions button:not([disabled])').length,
        }));
        assert(feedback.status.includes("Connecting to Raspberry Pi"), "slow host connection has no immediate feedback");
        assert.equal(feedback.hostDisabled, false, "host selection must allow replacing a slow request");
        assert.equal(feedback.enabledActions, 0, "old-host actions remained enabled while connecting");
        await page.evaluate(() => { window.fetch = window.nativeFetch; window.pendingForm(); });
        await page.waitForURL(target);
        await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
        assert.equal(await page.getByLabel("Docker host").inputValue(), "pi", "host selection missing from GET submission");
        assert.equal(await page.getByRole("button", { name: "Reconnect", exact: true }).isEnabled(), true);
      }
      await page.goto(`${base}/?host=pi&view=cleanup`);
      const deleteForm = page.getByRole("form", { name: "Delete volume unused-volume", exact: true });
      await deleteForm.getByRole("button", { name: "Delete volume unused-volume", exact: true }).click();
      assert.equal(await deleteForm.getByRole("checkbox").evaluate(input => input.validity.valueMissing), true);
      assert.equal(await page.getByLabel("Docker host").isEnabled(), true, "invalid confirmation locked page controls");
      await page.goto(`${base}/?host=pi`);
      const group = page.locator('details.stack-group[data-project="web"]');
      if (!(await group.evaluate(item => item.open))) await group.locator(":scope > summary").click();
      const form = page.getByRole("form", { name: "Actions for web-running", exact: true });
      await form.locator(".secondary-actions > summary").click();
      await form.getByLabel("Target").selectOption("stack");
      await holdSubmission();
      const requests = [];
      await page.route(`${base}/action`, async route => {
        requests.push(new URLSearchParams(route.request().postData()));
        await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ location: `${base}/?host=pi&job=presentation-job` }) });
      });
      await page.evaluate(() => document.querySelector('.container-actions [value="upgrade"]').click());
      await page.waitForFunction(() => !!window.pendingForm);
      const feedback = await page.evaluate(() => {
        const form = document.querySelector('form[aria-label="Actions for web-running"]');
        const state = { status: document.querySelector("[data-submission-status]").textContent, busy: form.getAttribute("aria-busy"), disabled: form.querySelector('[value="upgrade"]').disabled };
        form.requestSubmit();
        return state;
      });
      assert(feedback.status.includes("Submitting Upgrade"), "slow submission has no immediate feedback");
      assert.equal(feedback.busy, "true");
      assert.equal(feedback.disabled, true);
      assert.equal(await page.getByLabel("Docker host").isEnabled(), true, "submission blocked browsing another host");
      assert.equal(await page.evaluate(() => window.pendingSubmissions), 1, "duplicate submission reached AJAX handler");
      await page.evaluate(() => { window.fetch = window.nativeFetch; window.pendingForm(); });
      await page.waitForURL(`${base}/?host=pi&job=presentation-job`);
      assert.equal(requests.length, 1, "duplicate submission reached server");
      const payload = requests[0];
      assert.equal(payload.get("host"), "pi");
      assert.equal(payload.get("id"), "a".repeat(64));
      assert.equal(payload.get("scope"), "stack");
      assert.deepEqual(payload.getAll("operation"), ["upgrade"], "disabled submitter lost or duplicated action");
      assert(payload.get("csrf_token"), "submission lost CSRF token");
      await page.waitForURL(`${base}/?host=pi&job=presentation-job`);
      await page.getByLabel("Operation output").waitFor();
      assert.equal(await page.getByLabel("Operation output").isVisible(), true, "accepted operation did not open output");
      assert.deepEqual(errors, [], "submission/host feedback caused JavaScript errors");
      console.log(`PASS ${base}: immediate submission feedback, duplicate guard, automatic host selection and explicit reconnect`);
      await context.close();
    }
    for (const terminal of ["success", "failed"]) {
      const context = await browser.newContext({ viewport: { width: 900, height: 1000 } });
      const page = await context.newPage();
      const errors = [];
      page.on("pageerror", error => errors.push(error.message));
      await page.goto(`${base}/login`);
      await page.getByLabel("Admin password").fill("pw");
      await page.getByRole("button", { name: "Login", exact: true }).click();
      await page.waitForURL(`${base}/`);
      // Delay the completion refresh, not the independently loaded initial inventory.
      const url = `${base}/?host=pi&job=live-${terminal}&full=1`;
      let releaseInventory;
      let firstInventory = true;
      const inventoryGate = new Promise(resolve => { releaseInventory = resolve; });
      await page.route(`${base}/inventory?host=pi&view=`, async route => {
        if (firstInventory) { firstInventory = false; await inventoryGate; }
        await route.continue();
      });
      if (terminal === "failed") await context.addInitScript(() => {
        Object.defineProperty(window, "sessionStorage", { get() { throw new DOMException("Storage disabled for test", "SecurityError"); } });
      });
      await page.goto(url);
      let navigations = 0;
      let inventoryRequests = 0;
      page.on("request", request => {
        if (request.url().includes("/inventory?")) {
          inventoryRequests++;
          assert.equal(new URL(request.url()).searchParams.get("host"), "pi", "inventory poll switched hosts");
        }
      });
      page.on("request", request => { if (request.isNavigationRequest() && request.frame() === page.mainFrame()) navigations++; });
      const output = page.getByLabel("Operation output");
      const atEnd = async () => {
        await page.waitForFunction(() => {
          const log = document.querySelector(".operation-output");
          return log.scrollHeight - log.clientHeight - log.scrollTop <= 2;
        }, null, { timeout: 1000 });
        return true;
      };
      assert.equal(await atEnd(), true, "initial log not scrolled to end");
      const summary = page.locator(".operation-summary");
      const follow = page.getByRole("button", { name: "Jump to latest", exact: true });
      await page.getByRole("button", { name: "Pause output", exact: true }).focus();
      await page.keyboard.press("Tab");
      assert(await page.locator("pre:focus").isVisible());
      await page.keyboard.press("Home");
      await follow.waitFor();
      const original = await output.textContent();
      await page.evaluate(() => {
        window.repeatedStatus = 0;
        new MutationObserver(() => window.repeatedStatus++).observe(document.querySelector("[data-ui-status]"), { childList: true });
      });
      await page.evaluate(() => { window.operationPageMarker = "unchanged"; });
      const web = page.locator('details.stack-group[data-project="web"]');
      await web.locator(":scope > summary").click();
      await web.locator(".container-ports summary").press("Enter");
      for (let poll = 0; poll < 2; poll++) {
        await page.waitForResponse(response => response.url().includes("/operation?") && response.ok());
        assert.equal(await output.textContent(), original, "paused output changed");
        assert.equal(await output.evaluate(log => log.scrollTop), 0, "poll forced reader to end");
      }
      assert.equal(await page.evaluate(() => window.repeatedStatus), 0, "unchanged status announced again");
      assert((await page.locator("[data-ui-status]").textContent()).includes("two hours"), "poll discarded build timeout notice");
      await follow.press("Space");
      await page.waitForFunction(() => document.querySelector(".operation-output").textContent.endsWith("running output"));
      assert.equal(await atEnd(), true, "resuming did not catch up to the latest output");
      assert.equal(await page.evaluate(() => window.operationPageMarker), "unchanged", "poll reloaded page");
      await summary.press("Enter");
      await page.waitForFunction(() => document.querySelector("[data-ui-status]").textContent.includes("Retrying automatically"));
      assert.equal(await page.locator("[data-ui-status]").isVisible(), true, "hidden output concealed connection feedback");
      assert((await page.locator("[data-ui-status]").textContent()).includes("Reconnecting to agent"));
      assert.equal(await page.locator(".container-actions button:enabled").count(), 0, "failed poll left actions enabled");
      if (terminal === "failed") {
        await page.route(`${base}/?**`, route => route.abort(), { times: 1 });
        await page.getByRole("button", { name: "Reconnect", exact: true }).click();
        await page.locator('[data-request-error="connection"]').waitFor();
        assert.match(await page.locator("[data-ui-status]").textContent(), /Reconnecting to agent/);
        assert.equal(await page.locator(".container-actions button:enabled").count(), 0);
      }
      await summary.press("Space");
      assert.equal(navigations, 0, "transient disconnect reloaded page");
      await page.waitForFunction(() => document.querySelector("[data-operation-status]").textContent === "updating");
      assert.equal(await web.getByRole("button", { name: "Upgrade web-running", exact: true }).isEnabled(), terminal === "success",
        "poll recovery should clear only the automatic connection lock");
      assert.equal(await atEnd(), true);
      assert.equal(await output.locator("script").count(), 0, "polled output executed as markup");
      assert((await output.textContent()).includes("<script>not executable</script>"));
      assert.equal(navigations, 0, "running operation navigated page");
      await summary.click();
      assert.equal(await output.isVisible(), false, "Close output did not hide panel");
      assert.equal(navigations, 0, "closing output navigated page");
      await summary.click();
      assert.equal(await output.isVisible(), true, "disclosure did not restore output");
      assert.equal(await atEnd(), true, "reopened output lost auto-scroll");
      assert.equal(navigations, 0, "reopening output navigated page");
      if (terminal === "failed") {
        await output.press("PageUp");
        await follow.waitFor();
      }
      await summary.press("Enter");
      await page.waitForFunction(status => document.querySelector("[data-operation-status]").textContent === status, terminal);
      assert.equal(navigations, 0, "completion must update inventory without page navigation");
      assert.equal(await output.isVisible(), false, "completion reopened dismissed panel");
      assert((await page.locator("[data-ui-status]").textContent()).includes("Refreshing containers"), "slow inventory refresh has no visible feedback");
      assert.equal(await page.locator("[data-inventory]").getAttribute("aria-busy"), "true");
      await page.locator('details.stack-group[data-project="docklight"] > summary').press("Enter");
      const ui = page.getByLabel("Confirm management update for docklight-ui-1");
      const agent = page.getByLabel("Confirm management update for docklight-agent");
      for (const control of [ui, page.getByRole("button", { name: "Update docklight-ui-1" })]) {
        assert.equal(await control.evaluate(el => document.getElementById(el.getAttribute("aria-describedby"))?.textContent),
          "Updates all replicas of ui in stack docklight.");
      }
      await ui.check();
      await agent.check();
      if (terminal === "success") {
        await page.route(`${base}/action`, route => route.fulfill({
          status: 409, body: '<p role="alert">New action rejected</p>',
        }), { times: 1 });
        await web.getByRole("button", { name: "Upgrade web-running", exact: true }).click();
        await page.getByText("New action rejected", { exact: true }).waitFor();
      }
      releaseInventory();
      await page.waitForFunction(() => document.querySelector("[data-ui-status]").textContent.includes("Inventory temporarily unavailable"));
      const warning = await page.locator("[data-ui-status]").textContent();
      if (terminal === "success") assert.doesNotMatch(warning, /Operation success/);
      else assert.match(warning, /Operation failed/);
      assert.equal(await page.locator('[data-build-component="agent"]').textContent(), "unavailable", "failed refresh retained stale agent commit");
      assert.equal(await page.getByRole("row").filter({ has: page.getByText("standalone", { exact: true }) }).count(), 0, "standalone group should remain collapsed");
      assert.equal(await page.locator('details.stack-group[data-project=""]').count(), 1, "inventory failure wiped existing rows");
      await page.locator('details.stack-group[data-project=""] > summary').focus();
      await page.locator("#containers-title:focus").waitFor();
      assert.doesNotMatch(await page.locator("[data-ui-status]").textContent(), /Retrying automatically/);
      assert(await ui.isChecked(), "unchanged management service lost confirmation");
      if (terminal === "success") {
        const logs = page.getByRole("link", { name: "View logs for docklight-ui-2" });
        await logs.focus();
        assert(await logs.evaluate(link => link === document.activeElement));
      }
      await page.waitForFunction(() => document.querySelector("[data-inventory]").textContent.includes("web-updated"));
      assert(await page.locator("#containers-title:focus").isVisible(), "inventory refresh lost focus after removing a link or replacing the heading");
      assert(!(await ui.isChecked()), "confirmation survived replacement of another UI replica");
      assert(await agent.isChecked(), "changing UI replicas reset unrelated agent confirmation");
      assert.match(await page.locator("[data-ui-status]").textContent(), /Targets changed/);
      for (const title of ["Volumes", "Networks"]) {
        const cleanup = page.getByRole("form", { name: `Remove all unused ${title}`, exact: true, includeHidden: true });
        assert.equal(await cleanup.locator("button").isDisabled(), true, "empty cleanup remained enabled after refresh");
        assert.equal(await cleanup.getByRole("checkbox", { includeHidden: true }).isDisabled(), true);
      }
      assert.equal(await page.locator('[data-build-component="agent"]').textContent(), "ccccccc", "inventory refresh did not update agent commit");
      assert.equal(inventoryRequests, 3, "completion must perform three bounded inventory checks");
      assert.equal(await web.evaluate(group => group.open), true, "inventory replacement lost accordion state");
      assert.equal(await web.locator('[name="id"][value="updated-id"]').count(), 1, "update kept old container ID");
      assert.equal(await web.locator('[name="rollback_selection"]').count(), 0, "replacement kept the old recovery target");
      assert.equal(await web.getByRole("row").filter({ has: page.getByText("web-running", { exact: true }) }).locator(".badge-exited").count(), 1, "stop left stale running state");
      assert.equal(await web.locator(".badge-unhealthy").count(), 0, "inventory refresh left stale health in the row or stack summary");
      assert(await web.locator(".container-ports[open]").getByText("80/tcp · No host binding", { exact: true }).isVisible(), "refresh lost the disclosure or retained a stale binding");
      assert.equal(await page.locator('details.stack-group[data-project=""]').count(), 0, "deleted container remained listed");
      assert.equal(await page.locator('[name="id"][value="unused-volume"]').count(), 0, "deleted resource remained listed");
      await summary.press("Enter");
      if (terminal === "failed") {
        assert(await follow.isVisible(), "completion silently resumed a paused log");
        assert((await output.textContent()).endsWith("updating output"), "completion replaced paused output");
        await page.route(`${base}/?full=1&host=pi`, route => route.fulfill({
          status: 503, body: '<p role="alert">Reconnect unavailable</p>',
        }), { times: 1 });
        await page.getByRole("button", { name: "Reconnect", exact: true }).press("Enter");
        await page.locator("[data-request-error]").filter({ hasText: "Reconnect unavailable" }).waitFor();
        assert.equal(await page.locator(".container-actions button:enabled").count(), 0, "failed dashboard reconnect unlocked stale controls");
        assert(await follow.isVisible(), "failed reconnect resumed paused output");
        assert((await output.textContent()).endsWith("updating output"), "failed reconnect replaced paused output");
        await follow.press("Space");
        assert(await output.evaluate(el => el === document.activeElement), "final jump lost keyboard focus");
        assert((await output.textContent()).endsWith("failed output"), "failed reconnect lost the terminal error");
      }
      assert.equal(await atEnd(), true, "completed log not scrolled to end");
      assert.equal(await page.evaluate(() => window.operationPageMarker), "unchanged", "inventory refresh replaced full page");
      await output.evaluate(log => { log.scrollTop = 0; });
      await page.reload();
      await output.waitFor();
      await page.waitForFunction(() => {
        const log = document.querySelector(".operation-output");
        return log.scrollHeight - log.clientHeight - log.scrollTop <= 2;
      });
      await page.setViewportSize({ width: 390, height: 700 });
      await page.waitForFunction(() => {
        const log = document.querySelector(".operation-output");
        return log.scrollHeight - log.clientHeight - log.scrollTop <= 2;
      }, null, { timeout: 1000 });
      assert(await follow.isHidden(), "resizing the log paused automatic following");
      assert.deepEqual(errors, [], "operation polling caused JavaScript errors");
      console.log(`PASS ${base}: async log/status/inventory, delayed Docker state, preserved accordions/output and reconnect (${terminal})`);
      await context.close();
    }
    {
      const context = await browser.newContext();
      const page = await context.newPage();
      await page.goto(`${base}/login`);
      await page.getByLabel("Admin password").fill("pw");
      await page.getByRole("button", { name: "Login", exact: true }).click();
      await page.waitForURL(`${base}/`);
      let poll = 0;
      await page.route(`${base}/operation?**`, route => route.fulfill(++poll === 1
        ? { status: 503 } : { json: { Status: "running", Output: "Recovered build output" } }), { times: 2 });
      await page.route(`${base}/?host=pi`, route => route.fulfill({ status: 503 }), { times: 2 });
      await page.goto(`${base}/?host=pi&job=live-expired`);
      await page.locator("[data-operation-url]").waitFor();
      await page.locator(".operation-summary").press("Enter");
      assert((await page.locator("[data-ui-status]").textContent()).includes("Waiting for output"), "empty logs have no waiting feedback");
      const reconnect = page.getByRole("button", { name: "Reconnect", exact: true });
      await reconnect.click();
      await page.locator("[data-request-error]").waitFor();
      assert.equal((await page.locator("[data-ui-status]").textContent()).match(/Waiting for output/g)?.length, 1);
      await page.waitForFunction(() => document.querySelector("[data-ui-status]").textContent.includes("Reconnecting to agent"));
      await reconnect.click();
      await page.getByText("Recovered build output", { exact: true }).waitFor();
      const text = await page.locator("[data-ui-status]").textContent();
      assert.match(text, /Build running;.*two hours/);
      assert.doesNotMatch(text, /Reconnecting|Waiting for output/);
      await context.clearCookies();
      await page.waitForURL(`${base}/login?expired=1`);
      assert(await page.getByText(/Your session has ended/).isVisible());
      assert.equal(await page.getByLabel("Admin password").count(), 1, "expired session did not require login");
      assert.equal(await page.getByLabel("Operation output").count(), 0, "expired session retained operation output");
      console.log(`PASS ${base}: operation polling returns expired sessions to login`);
      await context.close();
    }
  } finally {
    await browser.close();
  }
})().catch(error => { console.error(error); process.exitCode = 1; });
