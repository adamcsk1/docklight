const { chromium } = require("playwright");
const assert = require("node:assert/strict");

(async () => {
  const base = process.argv[2];
  const browser = await chromium.launch({ headless: true, channel: process.env.PLAYWRIGHT_BROWSER_CHANNEL || undefined });
  try {
    const context = await browser.newContext();
    await context.addInitScript(() => {
      const nativeFetch = window.fetch;
      window.fetch = async (...args) => {
        if (args[1]?.headers?.["X-Docklight-Page"] === "1") {
          window.initialHeld = true;
          await new Promise(resolve => { window.releaseInitial = resolve; });
          window.fetch = nativeFetch;
        }
        return nativeFetch(...args);
      };
    });
    const page = await context.newPage();
    const errors = [];
    page.on("pageerror", error => errors.push(error.message));
    const dashboard = new URL(base + "/");
    await page.goto(`${base}/login`);
    await page.getByLabel("Admin password").fill("pw");
    await page.getByRole("button", { name: "Login", exact: true }).click();
    await page.locator("[data-loading]").waitFor();
    await page.waitForFunction(() => window.initialHeld);
    await page.waitForFunction(() => document.querySelector("#main").hasAttribute("data-navigating"));
    assert.equal(await page.locator("[data-inventory]").count(), 0, "initial document waited for inventory");
    await page.evaluate(() => window.releaseInitial());
    await page.locator("[data-inventory]").waitFor();
    await page.evaluate(() => { window.asyncMarker = "preserved"; });
    let navigations = 0;
    page.on("request", request => { if (request.isNavigationRequest()) navigations++; });
    const marker = async () => assert.equal(await page.evaluate(() => window.asyncMarker), "preserved", "document reloaded");

    await page.getByRole("navigation", { name: "Main navigation" }).getByRole("link", { name: "cleanup", exact: true }).click();
    await page.waitForURL(`${base}/?host=local&view=cleanup`);
    assert.equal(await page.locator("h1").textContent(), "Cleanup");
    assert.equal(await page.locator("h1").evaluate(node => node === document.activeElement), true);
    const confirmation = page.getByRole("form", { name: "Remove all unused Volumes", exact: true }).getByRole("checkbox");
    await confirmation.check();
    await page.evaluate(() => { window.anchorInventory = document.querySelector("[data-inventory]"); });
    let anchorRequests = 0;
    const countAnchorRequests = request => {
      if (new URL(request.url()).pathname === dashboard.pathname && request.headers()["x-docklight-page"] === "1") anchorRequests++;
    };
    page.on("request", countAnchorRequests);
    const assertAnchor = async hash => {
      await page.waitForURL(url => url.hash === hash);
      await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
      assert.equal(await page.evaluate(() => window.anchorInventory === document.querySelector("[data-inventory]")), true, "fragment navigation replaced inventory");
      assert.equal(await confirmation.isChecked(), true, "fragment navigation cleared confirmation");
      assert.equal(anchorRequests, 0, "fragment navigation fetched the dashboard");
    };
    await page.locator(".skip-link").focus();
    await page.locator(".skip-link").press("Enter");
    await assertAnchor("#main");
    await page.getByRole("navigation", { name: "Cleanup sections" }).getByRole("link", { name: "Volumes", exact: true }).click();
    await assertAnchor("#volumes");
    const volumeBounds = await page.locator("#volumes").boundingBox();
    const headerBounds = await page.locator(".topbar").boundingBox();
    assert(volumeBounds.y >= headerBounds.y + headerBounds.height && volumeBounds.y < 720, "fragment navigation lost the volume section scroll position");
    await page.getByRole("navigation", { name: "Cleanup sections" }).getByRole("link", { name: "Images", exact: true }).click();
    await assertAnchor("#images");
    await page.goBack();
    await assertAnchor("#volumes");
    await page.goForward();
    await assertAnchor("#images");
    await page.goBack();
    await assertAnchor("#volumes");
    await page.goBack();
    await assertAnchor("#main");
    await page.goBack();
    await assertAnchor("");
    page.off("request", countAnchorRequests);
    await page.goBack();
    await page.waitForFunction(() => document.querySelector("h1").textContent === "Containers" && !document.querySelector("#main").hasAttribute("data-navigating"));
    await page.goForward();
    await page.waitForFunction(() => document.querySelector("h1").textContent === "Cleanup" && !document.querySelector("#main").hasAttribute("data-navigating"));
    await marker();

    await page.evaluate(() => {
      const nativeFetch = window.fetch;
      window.fetch = async (...args) => {
        const response = await nativeFetch(...args);
        if (args[1]?.headers?.["X-Docklight-Page"] === "1" && !new URL(args[0], location.href).searchParams.has("view")) {
          window.fetch = nativeFetch;
          window.historyRead = new Promise(resolve => { window.releaseHistory = resolve; });
          window.historyReadSignal = args[1].signal;
          await window.historyRead;
        }
        return response;
      };
    });
    await page.goBack();
    await page.waitForFunction(() => Boolean(window.releaseHistory));
    await page.goForward();
    await page.evaluate(() => window.releaseHistory());
    await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
    assert.equal(new URL(page.url()).searchParams.get("view"), "cleanup");
    assert.equal(await page.locator("h1").textContent(), "Cleanup", "late Back response replaced the Forward destination");
    assert.equal(await page.evaluate(() => window.historyReadSignal.aborted), true, "Forward did not cancel the pending Back request");
    assert.equal(await page.getByLabel("Docker host").inputValue(), "local");
    await marker();

    let releaseHost;
    let hostHeld = false;
    let sawHost;
    const hostSeen = new Promise(resolve => { sawHost = resolve; });
    const hostGate = new Promise(resolve => { releaseHost = resolve; });
    const slowHost = async route => {
      const url = new URL(route.request().url());
      if (url.pathname === dashboard.pathname && url.searchParams.get("host") === "pi") {
        hostHeld = true;
        sawHost();
        await hostGate;
      }
      await route.continue().catch(() => {}); // The replaced GET is expected to be aborted.
    };
    await page.route("**/*", slowHost);
    await page.getByLabel("Docker host").selectOption("pi");
    await hostSeen;
    await page.waitForFunction(() => document.querySelector("#main").hasAttribute("data-navigating"));
    assert.equal(await page.getByLabel("Docker host").isEnabled(), true);
    await page.getByLabel("Docker host").selectOption("local");
    await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
    releaseHost();
    await page.unroute("**/*", slowHost);
    assert(hostHeld);
    assert.equal(await page.getByLabel("Docker host").inputValue(), "local");
    assert.equal(await page.locator('[data-build-component="agent"]').textContent(), "aaaaaaa");
    await marker();

    await page.getByLabel("Docker host").selectOption("pi");
    await page.waitForURL(url => url.searchParams.get("host") === "pi" && url.searchParams.get("view") === "cleanup");
    await page.getByRole("navigation", { name: "Main navigation" }).getByRole("link", { name: "containers", exact: true }).click();
    await page.waitForURL(`${base}/?host=pi`);
    const stack = page.locator('details[data-project="web"]');
    await stack.locator(":scope > summary").click();
    const form = page.getByRole("form", { name: "Actions for web-running", exact: true });
    let releaseAction;
    let submissions = 0;
    const actionGate = new Promise(resolve => { releaseAction = resolve; });
    await page.route(`${base}/action`, async route => {
      submissions++;
      const payload = new URLSearchParams(route.request().postData());
      assert.equal(payload.get("host"), "pi");
      assert.deepEqual(payload.getAll("operation"), ["upgrade"]);
      assert(payload.get("csrf_token"));
      assert(payload.get("request_id"));
      await actionGate;
      await route.continue();
    });
    await form.getByRole("button", { name: "Upgrade", exact: true }).click();
    await form.evaluate(node => node.requestSubmit());
    assert.equal(await form.getAttribute("aria-busy"), "true");
    assert.equal(await page.getByLabel("Docker host").isEnabled(), true);
    await page.getByLabel("Docker host").selectOption("local");
    await page.waitForURL(`${base}/?host=local`);
    const accepted = page.waitForResponse(response => response.url() === `${base}/action`);
    releaseAction();
    await accepted;
    await page.waitForFunction(() => !document.querySelector('.container-actions button[value="start"]').disabled);
    assert.equal(submissions, 1, "duplicate mutation sent");
    assert.equal(page.url(), `${base}/?host=local`, "late acceptance hijacked a newer host selection");
    await page.unroute(`${base}/action`);
    await marker();

    await page.getByLabel("Docker host").selectOption("pi");
    await page.waitForURL(`${base}/?host=pi`);
    if (!(await stack.evaluate(node => node.open))) await stack.locator(":scope > summary").click();
    await page.route(`${base}/action`, route => route.abort("failed"));
    await form.getByRole("button", { name: "Upgrade", exact: true }).click();
    await page.getByText(/Check host state before retrying/).waitFor();
    assert.equal(await form.getByRole("button", { name: "Upgrade", exact: true }).isDisabled(), true, "uncertain submission can be replayed");
    await page.unroute(`${base}/action`);
    await page.getByRole("button", { name: "Reconnect", exact: true }).click();
    await page.waitForFunction(() => !document.querySelector('.container-actions button[value="upgrade"]').disabled);
    assert.equal(navigations, 0, "SPA flow caused document navigation");
    await marker();

    await page.evaluate(async () => {
      await navigator.serviceWorker.ready;
      if (!navigator.serviceWorker.controller) await new Promise(resolve => navigator.serviceWorker.addEventListener("controllerchange", resolve, { once: true }));
    });
    const manifest = await (await context.request.get(`${base}/manifest.webmanifest`)).json();
    assert.equal(manifest.scope, dashboard.pathname);
    assert.equal(manifest.start_url, dashboard.pathname);
    assert.equal(manifest.display, "standalone");
    const cached = await page.evaluate(async () => {
      const result = [];
      for (const key of await caches.keys()) for (const request of await (await caches.open(key)).keys()) result.push(request.url);
      return result;
    });
    assert.equal(cached.length, 7);
    assert(cached.every(url => url.startsWith(`${base}/static/`)), "private data entered service worker cache");
    await context.setOffline(true);
    await page.reload();
    await page.getByRole("heading", { name: "Docklight is offline", exact: true }).waitFor();
    await page.getByText("Reconnect to check current host state. No operations are queued or replayed offline.", { exact: true }).waitFor();
    await context.setOffline(false);
    await page.getByRole("link", { name: "Retry connection", exact: true }).click();
    await page.waitForFunction(() => window.initialHeld);
    await page.evaluate(() => window.releaseInitial());
    await page.locator("[data-inventory]").waitFor();
    assert.deepEqual(errors, []);
    await context.close();

    const noJS = await browser.newContext({ javaScriptEnabled: false });
    const fallback = await noJS.newPage();
    await fallback.goto(`${base}/login`);
    await fallback.getByLabel("Admin password").fill("pw");
    await fallback.getByRole("button", { name: "Login", exact: true }).click();
    await fallback.getByRole("link", { name: "Load the server-rendered dashboard", exact: true }).click();
    await fallback.locator("[data-inventory]").waitFor();
    await noJS.close();
    console.log("PASS async/PWA: immediate shell, navigation/history/focus, stale host cancellation, duplicate and uncertain submission guards, background acceptance, static-only cache, offline fallback and no-JavaScript fallback");
  } finally { await browser.close(); }
})().catch(error => { console.error(error); process.exitCode = 1; });
