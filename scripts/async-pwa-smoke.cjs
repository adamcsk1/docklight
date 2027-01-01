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
    const initialRequest = page.waitForRequest(request => request.headers()["x-docklight-page"] === "1");
    await page.evaluate(() => window.releaseInitial());
    assert.equal((await initialRequest).headers()["x-docklight-sections"], "1", "startup did not request independent sections");
    await page.locator("[data-inventory]").waitFor();
    await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));

    for (const section of ["operation-panel", "inventory", "failed-operation"]) {
      const startup = await context.newPage();
      startup.on("pageerror", error => errors.push(error.message));
      let releaseSection;
      const sectionGate = new Promise(resolve => { releaseSection = resolve; });
      const sectionURL = `${base}/${section === "failed-operation" ? "operation-panel" : section}?**`;
      await startup.route(sectionURL, async route => {
        if (section === "failed-operation") await route.abort("failed");
        else {
          await sectionGate;
          await route.continue();
        }
      });
      await startup.goto(`${base}/?host=local`);
      await startup.waitForFunction(() => window.initialHeld);
      const historyLength = await startup.evaluate(() => history.length);
      await startup.evaluate(() => window.releaseInitial());
      if (section === "inventory") {
        await startup.locator("[data-operation-region]").waitFor({ state: "attached" });
        assert.equal(await startup.locator("[data-inventory-loading]").count(), 1, "startup output waited for inventory");
      } else {
        await startup.locator("[data-inventory]").waitFor();
        assert.equal(await startup.locator("[data-operation-loading]").count(), 1, "startup inventory waited for operation status");
        assert.equal(await startup.locator(".container-actions button:not([disabled])").count(), 0, "startup enabled actions before operation status loaded");
      }
      if (section === "failed-operation") {
        await startup.locator("[data-request-error]").waitFor();
        await startup.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
        assert.equal(await startup.locator(".container-actions button:not([disabled])").count(), 0, "failed startup section enabled mutations");
        await startup.unroute(sectionURL);
        await startup.getByRole("button", { name: "Reconnect", exact: true }).click();
      } else releaseSection();
      await startup.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
      assert.equal(await startup.locator("[data-operation-loading], [data-inventory-loading], [data-request-error]").count(), 0, "startup did not recover all sections");
      assert(await startup.locator(".container-actions button:not([disabled])").count() > 0, "startup left mutations locked after both sections loaded");
      if (section !== "failed-operation") assert.equal(await startup.evaluate(() => history.length), historyLength, "startup added a history entry");
      await startup.close();
    }

    await page.evaluate(() => { window.asyncMarker = "preserved"; });
    let navigations = 0;
    page.on("request", request => { if (request.isNavigationRequest()) navigations++; });
    const marker = async () => assert.equal(await page.evaluate(() => window.asyncMarker), "preserved", "document reloaded");

    let releaseInventory, releaseOperation;
    const inventoryGate = new Promise(resolve => { releaseInventory = resolve; });
    const operationGate = new Promise(resolve => { releaseOperation = resolve; });
    const slowSections = async route => {
      const path = new URL(route.request().url()).pathname;
      if (path === new URL(`${base}/inventory`).pathname) await inventoryGate;
      if (path === new URL(`${base}/operation-panel`).pathname) await operationGate;
      await route.continue().catch(() => {});
    };
    await page.route("**/*", slowSections);
    await page.getByRole("navigation", { name: "Main navigation" }).getByRole("link", { name: "cleanup", exact: true }).click();
    await page.waitForURL(`${base}/?host=local&view=cleanup`);
    assert.equal(await page.locator("h1").textContent(), "Cleanup");
    assert.equal(await page.locator("h1").evaluate(node => node === document.activeElement), true);
    assert.equal(await page.locator('.nav a[aria-current="page"]').textContent(), "cleanup");
    assert.equal(await page.locator("[data-inventory-loading]").count(), 1, "screen did not switch before inventory arrived");
    assert.equal(await page.locator("[data-operation-loading]").count(), 1, "screen did not switch before operation status arrived");
    releaseInventory();
    await page.locator("[data-inventory]").waitFor();
    assert.equal(await page.locator("[data-operation-loading]").count(), 1, "inventory waited for operation status");
    assert.equal(await page.locator(".cleanup-actions button:not([disabled])").count(), 0, "actions enabled before operation status arrived");
    await page.evaluate(() => { window.partialInventory = document.querySelector("[data-inventory]"); });
    await page.getByRole("navigation", { name: "Cleanup sections" }).getByRole("link", { name: "Images", exact: true }).click();
    await page.waitForURL(url => url.hash === "#images");
    await page.goBack();
    await page.waitForURL(url => url.hash === "");
    assert.equal(await page.evaluate(() => window.partialInventory === document.querySelector("[data-inventory]")), true, "fragment navigation replaced partially loaded inventory");
    releaseOperation();
    await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
    await page.unroute("**/*", slowSections);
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

    const savedScroll = await page.evaluate(() => {
      document.querySelector("[data-inventory]").insertAdjacentHTML("afterbegin", "<p>History scroll fixture</p>".repeat(150));
      window.scrollTo(0, 1200);
      return window.scrollY;
    });
    await page.waitForFunction(position => history.state?.position?.[1] === position, savedScroll);
    await page.evaluate(() => navigate(document.querySelector('.nav a:not([aria-current])').href));
    let releaseHistoryInventory;
    const historyInventoryGate = new Promise(resolve => { releaseHistoryInventory = resolve; });
    const delayHistoryInventory = async route => {
      await historyInventoryGate;
      const response = await route.fetch();
      await route.fulfill({ response, body: (await response.text()).replace(/(<div data-inventory[^>]*>)/, "$1" + "<p>History scroll fixture</p>".repeat(150)) });
    };
    await page.route(`${base}/inventory?**`, delayHistoryInventory);
    await page.goBack();
    await page.locator("[data-inventory-loading]").waitFor();
    await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
    assert.equal(await page.evaluate(() => history.state?.position?.[1]), savedScroll, "loading shell overwrote saved history position");
    releaseHistoryInventory();
    await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
    assert.equal(await page.evaluate(() => window.scrollY), savedScroll, "Back restored scroll before inventory finished loading");
    assert.equal(await page.evaluate(() => history.state?.position?.[1]), savedScroll, "Back lost saved history position");
    await page.unroute(`${base}/inventory?**`, delayHistoryInventory);

    await page.evaluate(() => navigate(document.querySelector('.nav a:not([aria-current])').href));
    let releaseHistoryOperation;
    const historyOperationGate = new Promise(resolve => { releaseHistoryOperation = resolve; });
    const delayHistoryOperation = async route => {
      await historyOperationGate;
      await route.continue();
    };
    await page.route(`${base}/operation-panel?**`, delayHistoryOperation);
    await page.route(`${base}/inventory?**`, delayHistoryInventory);
    await page.goBack();
    await page.locator("[data-operation-loading]").waitFor();
    await page.locator("[data-inventory]").waitFor();
    assert.equal(await page.locator("[data-operation-loading]").count(), 1);
    await page.mouse.move(100, 400);
    await page.mouse.wheel(0, 300);
    await page.waitForFunction(() => window.scrollY > 0);
    await page.waitForFunction(() => history.state?.position?.[1] === window.scrollY);
    const userReadingPosition = await page.locator("[data-inventory] > p").first().evaluate(item => item.getBoundingClientRect().top);
    releaseHistoryOperation();
    await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
    // Native scroll anchoring can change scrollY when the loading placeholder disappears.
    assert.equal(await page.locator("[data-inventory] > p").first().evaluate(item => item.getBoundingClientRect().top), userReadingPosition, "late section load overrode the user's reading position");
    await page.waitForFunction(() => history.state?.position?.[1] === window.scrollY);
    assert.notEqual(await page.evaluate(() => window.scrollY), savedScroll, "late section load restored scroll after user input");
    await page.unroute(`${base}/operation-panel?**`, delayHistoryOperation);
    await page.unroute(`${base}/inventory?**`, delayHistoryInventory);

    for (const key of ["Tab", "Shift+Tab"]) {
      await page.evaluate(() => {
        window.scrollTo(0, 1200);
        history.replaceState({ position: [0, window.scrollY] }, "", location.href);
      });
      await page.evaluate(() => navigate(document.querySelector('.nav a:not([aria-current])').href));
      let releaseKeyboardOperation;
      const keyboardOperationGate = new Promise(resolve => { releaseKeyboardOperation = resolve; });
      const delayKeyboardOperation = async route => {
        await keyboardOperationGate;
        await route.continue();
      };
      await page.route(`${base}/operation-panel?**`, delayKeyboardOperation);
      await page.route(`${base}/inventory?**`, delayHistoryInventory);
      await page.goBack();
      await page.locator("[data-operation-loading]").waitFor();
      await page.locator("[data-inventory]").waitFor();
      const imagesLink = page.getByRole("navigation", { name: "Cleanup sections" }).getByRole("link", { name: "Images", exact: true });
      const buildLabel = page.locator(".build-info summary");
      await (key === "Tab" ? buildLabel : imagesLink).focus();
      await page.keyboard.press(key);
      const focused = key === "Tab" ? imagesLink : buildLabel;
      assert.equal(await focused.evaluate(item => item === document.activeElement), true, `${key} did not move focus to the expected control`);
      const focusedTop = await focused.evaluate(item => item.getBoundingClientRect().top);
      releaseKeyboardOperation();
      await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
      assert.equal(await focused.evaluate(item => item === document.activeElement), true, "late response moved keyboard focus");
      assert.equal(await focused.evaluate(item => item.getBoundingClientRect().top), focusedTop, `late response scrolled the ${key}-focused control out of view`);
      await page.waitForFunction(() => history.state?.position?.[1] === window.scrollY);
      await page.unroute(`${base}/operation-panel?**`, delayKeyboardOperation);
      await page.unroute(`${base}/inventory?**`, delayHistoryInventory);
    }

    let releaseSlowInventory;
    const slowInventoryGate = new Promise(resolve => { releaseSlowInventory = resolve; });
    const holdInventory = async route => {
      await slowInventoryGate;
      await route.continue().catch(() => {});
    };
    await page.route(`${base}/inventory?**`, holdInventory);
    await page.getByRole("navigation", { name: "Main navigation" }).getByRole("link", { name: "containers", exact: true }).click();
    await page.waitForURL(`${base}/?host=local`);
    await page.locator("[data-operation-region]").waitFor({ state: "attached" });
    assert.equal(await page.locator("h1").textContent(), "Containers");
    assert.equal(await page.locator("[data-inventory-loading]").count(), 1, "operation status waited for inventory");
    releaseSlowInventory();
    await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
    await page.unroute(`${base}/inventory?**`, holdInventory);
    await page.getByRole("navigation", { name: "Main navigation" }).getByRole("link", { name: "cleanup", exact: true }).click();
    await page.waitForFunction(() => document.querySelector("h1").textContent === "Cleanup" && !document.querySelector("#main").hasAttribute("data-navigating"));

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

    await page.evaluate(() => {
      const nativeFetch = window.fetch;
      window.fetch = async (...args) => {
        const response = await nativeFetch(...args);
        const url = new URL(args[0], location.href);
        if (url.pathname.endsWith("/inventory") && url.searchParams.get("host") === "pi") {
          window.fetch = nativeFetch;
          window.staleInventorySignal = args[1].signal;
          await new Promise(resolve => { window.releaseStaleInventory = resolve; });
        }
        return response;
      };
    });
    await page.getByLabel("Docker host").selectOption("pi");
    await page.waitForFunction(() => Boolean(window.releaseStaleInventory));
    await page.getByLabel("Docker host").selectOption("local");
    await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
    await page.evaluate(() => window.releaseStaleInventory());
    assert.equal(await page.evaluate(() => window.staleInventorySignal.aborted), true, "host switch did not cancel old section loads");
    assert.equal(await page.getByLabel("Docker host").inputValue(), "local");
    assert.equal(await page.locator('[data-build-component="agent"]').textContent(), "aaaaaaa", "late inventory changed the current host");
    await page.locator(".build-info summary").press("Enter");
    assert.equal(await page.locator('[data-full-commit="agent"]:visible').textContent(), "a".repeat(40));

    await page.route(`${base}/operation-panel?**`, route => route.abort("failed"));
    await page.getByRole("button", { name: "Reconnect", exact: true }).click();
    await page.locator("[data-request-error]").waitFor();
    await page.locator("[data-inventory]").waitFor();
    await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
    assert.equal(await page.locator(".cleanup-actions button:not([disabled])").count(), 0, "failed status load enabled mutations");
    assert.equal(await page.locator("[data-operation-loading]").getAttribute("aria-busy"), "false");
    await page.unroute(`${base}/operation-panel?**`);
    await page.route(`${base}/operation-panel?**`, route => route.fulfill({
      body: '<div data-operation-region><section data-operation-url="/operation" data-status="running"><label data-follow><input type="checkbox"></label></section></div>',
    }), { times: 1 });
    await page.getByRole("button", { name: "Reconnect", exact: true }).click();
    await page.locator("[data-request-error]").filter({ hasText: "Reload this tab" }).waitFor();
    await page.locator("[data-inventory]").waitFor();
    assert.equal(await page.locator(".cleanup-actions button:enabled").count(), 0, "legacy panel unlocked actions");
    assert.equal(await page.locator("[data-operation-url]").count(), 0, "legacy markup replaced the placeholder");
    await page.getByRole("button", { name: "Reconnect", exact: true }).click();
    await page.waitForFunction(() => !document.querySelector("#main").hasAttribute("data-navigating"));
    assert.equal(await page.locator("[data-operation-loading], [data-request-error]").count(), 0, "reconnect did not recover section loading");
    for (const legacy of [
      '<p data-submission-status></p><section data-operation-url="/operation" data-status="running"></section>',
      '<p data-ui-status hidden></p>',
    ]) {
      await page.route(`${base}/?**`, route => route.fulfill({
        body: `<header class="topbar"></header><main id="main" data-dashboard>${legacy}</main>`,
      }), { times: 1 });
      await page.getByRole("button", { name: "Reconnect", exact: true }).click();
      await page.locator("[data-request-error]").filter({ hasText: "Reload this tab" }).waitFor();
      assert(await page.locator("[data-inventory]").isVisible(), "legacy dashboard replaced current inventory");
      assert.equal(await page.locator(".cleanup-actions button:enabled").count(), 0);
      await page.getByRole("button", { name: "Reconnect", exact: true }).click();
      await page.locator(".cleanup-actions button:enabled").first().waitFor({ state: "attached" });
    }

    await page.getByLabel("Docker host").selectOption("pi");
    await page.waitForURL(url => url.searchParams.get("host") === "pi" && url.searchParams.get("view") === "cleanup");
    await page.getByRole("navigation", { name: "Main navigation" }).getByRole("link", { name: "containers", exact: true }).click();
    await page.waitForURL(`${base}/?host=pi`);
    const stack = page.locator('details[data-project="web"]');
    const openAfterHostChange = async () => {
      assert.equal(await stack.evaluate(node => node.open), false, "host change restored a previous stack choice");
      await stack.locator(":scope > summary").press("Enter");
    };
    await openAfterHostChange();
    const form = page.getByRole("form", { name: "Actions for web-running", exact: true });
    const localPanel = `${base}/operation-panel?host=local`;
    const localPoll = `${base}/operation?host=local&job=live-failed`;
    const runningJob = await context.request.get(`${localPanel}&job=live-failed`, { headers: { "X-Docklight-Operation-Bar": "1" } });
    assert(runningJob.ok());
    await page.route(localPanel, route => route.fulfill({ response: runningJob }));
    await page.route(localPoll, route => route.fulfill({ json: { Status: "failed", Output: "Local build failed" } }));
    const assertLocalFailure = async () => {
      await page.waitForFunction(() => document.querySelector("[data-operation-status]")?.textContent === "failed");
      assert(await page.locator(".operation-summary").isVisible());
      assert(await page.locator("#operation-output").isHidden());
      assert(await page.locator("[data-ui-status]").isVisible());
      assert.match(await page.locator("[data-ui-status]").textContent(), /Operation failed/);
    };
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
    await form.getByRole("button", { name: "Upgrade web-running", exact: true }).click();
    await form.evaluate(node => node.requestSubmit());
    assert.equal(await form.getAttribute("aria-busy"), "true");
    assert.equal(await page.getByLabel("Docker host").isEnabled(), true);
    await page.getByLabel("Docker host").selectOption("local");
    await page.waitForURL(`${base}/?host=local`);
    const accepted = page.waitForResponse(response => response.url() === `${base}/action`);
    releaseAction();
    await accepted;
    await page.waitForFunction(() => document.querySelector('.container-actions button[value="start"]')?.disabled === false);
    assert.equal(submissions, 1, "duplicate mutation sent");
    assert.equal(page.url(), `${base}/?host=local`, "late acceptance hijacked a newer host selection");
    await assertLocalFailure();
    assert.match(await page.locator("[data-submission-status]").textContent(), /Operation accepted on pi/);
    assert.equal(await page.getByRole("link", { name: "View accepted operation on pi" }).getAttribute("href"), `${base}/?host=pi&job=presentation-job`);
    await page.unroute(`${base}/action`);
    await marker();

    await page.getByLabel("Docker host").selectOption("pi");
    await page.waitForURL(`${base}/?host=pi`);
    await openAfterHostChange();
    const upgrade = form.getByRole("button", { name: "Upgrade web-running", exact: true });
    const holdUpgrade = async () => {
      let respond;
      const response = new Promise(resolve => { respond = resolve; });
      await page.route(`${base}/action`, async route => route.fulfill(await response), { times: 1 });
      const request = page.waitForRequest(`${base}/action`);
      await upgrade.click();
      return { respond, id: new URLSearchParams((await request).postData()).get("request_id") };
    };
    const pending = await holdUpgrade();
    const oldForm = await form.elementHandle();
    await page.getByRole("button", { name: "Reconnect", exact: true }).click();
    await page.waitForFunction(old => !old.isConnected && !document.querySelector("[data-navigating]"), oldForm);
    assert.match(await page.locator("[data-submission-status]").textContent(), /Waiting for agent acceptance on pi/);
    assert.notEqual(await form.locator("[name=request_id]").inputValue(), pending.id);
    assert(await upgrade.isDisabled());
    pending.respond({ json: { location: `${base}/?host=pi&job=late` } });
    const result = page.getByRole("link", { name: "View accepted operation and refresh controls" });
    await result.waitFor();
    assert(await upgrade.isDisabled(), "earlier reconnect unlocked a fresh request ID on acceptance");
    assert(await page.locator("#host:focus").isVisible(), "late acceptance moved focus away from the host picker");
    const lateURL = `${base}/?host=pi&job=late`;
    const writes = [];
    const recordWrite = request => { if (request.method() === "POST") writes.push(request.url()); };
    page.on("request", recordWrite);
    for (const failedRead of [lateURL, `${base}/operation-panel?**`]) {
      await page.route(failedRead, route => route.fulfill({ status: 503 }), { times: 1 });
      await result.press("Enter");
      if (failedRead !== lateURL) await page.locator('[data-operation-loading][aria-busy="false"]').waitFor();
      await page.locator('[data-request-error="connection"]').waitFor();
      await page.waitForFunction(() => !document.querySelector("[data-navigating]"));
      assert.equal(await result.count(), 1, "manual recovery lost or duplicated the accepted job link");
      assert.equal(await result.getAttribute("href"), lateURL);
      assert.match(await page.locator("[data-submission-status]").textContent(), /^Operation accepted\./);
      assert(await stack.evaluate(node => node.open), "failed navigation collapsed the current stack");
      assert(await upgrade.isDisabled(), "failed manual result load allowed resubmission");
    }
    await result.click();
    await page.waitForURL(lateURL);
    await page.locator('[data-operation-url$="job=late"]').waitFor();
    await page.waitForFunction(() => !document.querySelector("[data-navigating]"));
    page.off("request", recordWrite);
    assert.deepEqual(writes, [], "opening an accepted result replayed the action");
    assert.equal(await result.count(), 0);
    assert(await upgrade.isEnabled(), "loading the accepted result did not unlock the host");

    assert(await page.locator("#operation-output").isVisible());
    await page.locator(".operation-summary").press("Enter");
    assert(await page.locator("#operation-output").isHidden());
    for (const failure of ["dashboard", "operation-panel"]) {
      const location = `${base}/?host=pi&job=accepted-${failure}`;
      await page.route(failure === "dashboard" ? location : `${base}/operation-panel?**`, route => route.fulfill({ status: 503 }), { times: 1 });
      const action = await holdUpgrade();
      action.respond({ json: { location } });
      await page.locator('[data-request-error="connection"]').waitFor();
      await result.waitFor();
      assert.equal(await result.getAttribute("href"), location, "failed read lost the accepted job URL");
      assert.match(await page.locator("[data-submission-status]").textContent(), /^Operation accepted\./);
      assert.equal(await page.locator("[data-ui-status]").textContent(), "", "the previous job announced success");
      assert(await upgrade.isDisabled(), "failed result load allowed resubmission");
      await result.click();
      await page.waitForURL(location);
      await page.waitForFunction(() => !document.querySelector("[data-navigating]"));
      assert(await upgrade.isEnabled());
    }

    for (const status of [409, 502]) {
      const action = await holdUpgrade();
      await page.getByLabel("Docker host").focus();
      // Exercise both orders: the next dashboard arrives before or after the error.
      if (status === 502) await page.evaluate(() => {
        const nativeFetch = window.fetch;
        window.fetch = async (...args) => {
          window.fetch = nativeFetch;
          const response = await nativeFetch(...args);
          await new Promise(resolve => { window.showHost = resolve; });
          return response;
        };
      });
      await page.getByLabel("Docker host").selectOption("local");
      if (status === 409) await assertLocalFailure();
      else await page.waitForFunction(() => !!window.showHost);
      action.respond({ status, body: '<p role="alert">Agent unavailable.</p>' });
      if (status === 502) {
        await page.waitForFunction(() => !document.querySelector('form[aria-busy="true"]'));
        await page.evaluate(() => window.showHost());
      }
      const notice = page.locator("[data-request-error]");
      await notice.waitFor();
      await page.waitForFunction(() => !document.querySelector("[data-navigating]"));
      await assertLocalFailure();
      assert.equal(page.url(), `${base}/?host=local`);
      assert.match(await notice.textContent(), /Request on pi: Agent unavailable/);
      assert.equal((await notice.textContent()).includes("Check host state before retrying"), status === 502);
      assert(await page.locator("#host:focus").isVisible(), "late failure stole focus");
      assert.equal(await page.locator('.container-actions button[value="start"]:disabled').count(), 0, "another host inherited the lock");
      await notice.getByRole("link", { name: "Open dashboard for pi" }).click();
      await page.waitForURL(`${base}/?host=pi`);
      await page.waitForFunction(() => !document.querySelector("[data-navigating]"));
      await openAfterHostChange();
      assert(await upgrade.isEnabled());
    }
    for (const rejectFirst of [true, false]) {
      let finish;
      const completion = new Promise(resolve => { finish = resolve; });
      await page.route(localPoll, async route => route.fulfill(await completion), { times: 1 });
      if (rejectFirst) await page.getByLabel("Docker host").selectOption("local");
      else await page.getByRole("button", { name: "Reconnect", exact: true }).click();
      await page.locator('[data-operation-url][data-status="running"]:not([open])').waitFor();
      if (rejectFirst) await openAfterHostChange();
      else assert(await stack.evaluate(node => node.open), "reconnect lost the current stack");
      const action = await holdUpgrade();
      const failed = { json: { Status: "failed", Output: "Local build failed" } };
      if (!rejectFirst) {
        finish(failed);
        await page.locator('[data-operation-url][data-status="failed"]').waitFor({ state: "attached" });
      }
      action.respond({ status: 502, headers: { "X-Docklight-Outcome": "rejected" }, body: '<p role="alert">Another operation is running.</p>' });
      const error = page.locator('[data-request-error="submission"]:focus');
      await error.waitFor();
      if (rejectFirst) finish(failed);
      await page.waitForFunction(() => document.querySelector("[data-ui-status]").textContent.includes("Inventory refreshed."));
      await assertLocalFailure();
      assert.match(await error.textContent(), /Another operation is running/);
      assert(await upgrade.isEnabled());
    }
    await page.route(`${base}/inventory?**`, route => route.abort("failed"), { times: 1 });
    await page.getByRole("button", { name: "Reconnect", exact: true }).click();
    await page.locator('[data-inventory-loading][aria-busy="false"]').waitFor();
    await assertLocalFailure();
    assert.match(await page.locator("[data-ui-status]").textContent(), /Operation failed\. Inventory unavailable/);
    assert(await page.locator('[data-request-error="connection"]').isVisible());
    await page.route(localPoll, route => route.fulfill({ status: 410 }), { times: 1 });
    await page.getByRole("button", { name: "Reconnect", exact: true }).click();
    await page.locator('[data-operation-url][data-status="unavailable"]').waitFor();
    const stopped = page.getByRole("form", { name: "Actions for web-stopped", exact: true });
    await stopped.locator(".secondary-actions summary").click();
    const consent = stopped.getByLabel("Confirm deletion for web-stopped");
    await consent.check();
    await stopped.getByLabel("Target for web-stopped").selectOption("stack");
    assert(!(await consent.isChecked()));
    assert.match(await page.locator("[data-ui-status]").textContent(), /Use Reconnect to check host state/);
    assert(await upgrade.isDisabled());
    await page.unroute(localPanel);
    await page.unroute(localPoll);
    await page.getByLabel("Docker host").selectOption("pi");
    await page.waitForURL(`${base}/?host=pi`);
    await page.waitForFunction(() => !document.querySelector("[data-navigating]"));
    await openAfterHostChange();
    await page.route(`${base}/action`, route => route.fulfill({
      status: 502, headers: { "X-Docklight-Outcome": "rejected" }, body: '<p role="alert">Agent rejected the action.</p>',
    }), { times: 1 });
    await form.getByRole("button", { name: "Upgrade web-running", exact: true }).press("Enter");
    const rejection = page.locator("[data-request-error]:focus");
    await rejection.waitFor();
    assert.equal(await rejection.locator("p").textContent(), "Agent rejected the action.");
    assert(await form.getByRole("button", { name: "Upgrade web-running", exact: true }).isEnabled());
    await page.route(`${base}/action`, route => route.abort("failed"));
    await form.getByRole("button", { name: "Upgrade web-running", exact: true }).click();
    await page.getByText(/Check host state before retrying/).waitFor();
    assert.equal(await form.getByRole("button", { name: "Upgrade web-running", exact: true }).isDisabled(), true, "uncertain submission can be replayed");
    assert(await page.locator("[data-request-error]:focus").isVisible(), "uncertain submission left the error out of reach");
    await page.unroute(`${base}/action`);
    await page.getByRole("button", { name: "Reconnect", exact: true }).click();
    await page.waitForFunction(() => document.querySelector('.container-actions button[value="upgrade"]')?.disabled === false);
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
    if (!(await stack.evaluate(node => node.open))) await stack.locator(":scope > summary").click();
    await form.locator(".secondary-actions summary").click();
    await form.getByRole("link", { name: "View logs for web-running" }).click();
    await page.locator("#container-output").filter({ hasText: "container message" }).waitFor();
    await page.getByRole("button", { name: "Close logs" }).click();
    const cached = await page.evaluate(async () => {
      const result = [];
      for (const key of await caches.keys()) for (const request of await (await caches.open(key)).keys()) result.push(request.url);
      return result;
    });
    assert.equal(cached.length, 7);
    assert(cached.every(url => url.startsWith(`${base}/static/`)), "private data entered service worker cache");
    for (const url of await page.evaluate(() => [document.querySelector('script[src*="/app.js"]').src, document.querySelector('script[src*="/pwa.js"]').src, document.querySelector('link[rel="stylesheet"]').href])) {
      assert.match(new URL(url).search, /^\?v=[a-f0-9]{64}$/, "an old worker can serve unversioned dashboard assets");
      assert(cached.includes(url), "service worker and document disagree on the current dashboard version");
    }
    await context.setOffline(true);
    await page.reload();
    await page.getByRole("heading", { name: "Docklight is offline", exact: true }).waitFor();
    await page.getByText("Reconnect to check current host state. No operations are queued or replayed offline.", { exact: true }).waitFor();
    await context.setOffline(false);
    await page.getByRole("link", { name: "Retry connection", exact: true }).click();
    await page.waitForFunction(() => window.initialHeld);
    await page.evaluate(() => window.releaseInitial());
    await page.locator("[data-inventory]").waitFor();
    // Simulate a tab whose script predates the full-commit disclosure.
    await page.evaluate(() => {
      const nativeFetch = window.fetch;
      window.fetch = (url, options) => {
        delete options.headers["X-Docklight-Build-Details"];
        return nativeFetch(url, options);
      };
    });
    await page.getByLabel("Docker host").selectOption("pi");
    await page.waitForURL(`${base}/?host=pi`);
    await page.locator(".build-info summary").press("Enter");
    assert.equal(await page.locator("[data-full-commit]").count(), 0, "legacy tab exposed unsynchronized hashes");
    await page.getByRole("link", { name: "Reload to view full build commits" }).click();
    await page.locator("[data-loading]").waitFor();
    await page.waitForFunction(() => window.initialHeld);
    await page.evaluate(() => window.releaseInitial());
    await page.locator("[data-inventory]").waitFor();
    await page.locator(".build-info summary").press("Enter");
    assert.equal(await page.locator('[data-full-commit="agent"]:visible').textContent(), "b".repeat(40));
    assert.deepEqual(errors, []);
    await context.close();

    const noJS = await browser.newContext({ javaScriptEnabled: false });
    const fallback = await noJS.newPage();
    await fallback.goto(`${base}/login`);
    await fallback.getByLabel("Admin password").fill("pw");
    await fallback.getByRole("button", { name: "Login", exact: true }).click();
    assert.equal(await fallback.getByRole("button", { name: "Retry connection" }).count(), 0, "inert Retry exposed without JS");
    await fallback.getByRole("link", { name: "Load the server-rendered dashboard", exact: true }).click();
    await fallback.locator("[data-inventory]").waitFor();
    await fallback.getByRole("link", { name: "cleanup", exact: true }).click();
    await fallback.locator("#volumes").waitFor();
    await fallback.getByLabel("Docker host").selectOption("pi");
    await fallback.getByRole("button", { name: "Reconnect", exact: true }).click();
    await fallback.locator("#volumes").waitFor();
    assert.equal(new URL(fallback.url()).searchParams.get("host"), "pi");
    const cleanup = fallback.getByRole("form", { name: "Remove all unused Volumes" });
    await cleanup.getByRole("checkbox").check();
    await cleanup.getByRole("button").click();
    await fallback.locator(".operation-bar[open]").waitFor();
    assert.equal(new URL(fallback.url()).searchParams.get("full"), "1");
    await noJS.close();
    console.log("PASS async/PWA: immediate shell, navigation/history/focus, stale host cancellation, duplicate and uncertain submission guards, background acceptance, static-only cache, offline fallback and no-JavaScript fallback");
  } finally { await browser.close(); }
})().catch(error => { console.error(error); process.exitCode = 1; });
