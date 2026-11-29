function initGroups(root, states = new Map(), signal) {
  for (const group of root.querySelectorAll("details.stack-group")) {
    const key = "docklight:accordion:" + JSON.stringify([
      group.dataset.base,
      group.dataset.host,
      group.dataset.project,
    ]);
    try {
      group.open = localStorage.getItem(key) === "open";
    } catch {
      // Browser storage can be disabled; native accordions still work.
    }
    if (states.has(group.dataset.project)) group.open = states.get(group.dataset.project);
    group.addEventListener("toggle", () => {
      try {
        localStorage.setItem(key, group.open ? "open" : "closed");
      } catch {
        // Keep the current page usable when persistence is unavailable.
      }
    }, { signal });
  }
}
const showStatus = text => {
  const uiStatus = document.querySelector("[data-ui-status]");
  if (!uiStatus) return;
  uiStatus.textContent = text;
  uiStatus.hidden = !text;
};
let submitting = false;
let navigating = false;
let pendingScroll;
let navigation;
let disposePage = () => {};
const uncertainHosts = new Set();
const disabledControls = new Map();
const dashboardPath = document.querySelector(".host-form")?.getAttribute("action");
let renderedHost = document.querySelector(".host-form select")?.value;
const showRequestError = text => {
  document.querySelector("[data-request-error]")?.remove();
  const alert = document.createElement("section");
  alert.className = "alert alert-danger";
  alert.dataset.requestError = "";
  alert.setAttribute("role", "alert");
  const title = document.createElement("h2");
  title.textContent = "Request failed";
  const message = document.createElement("p");
  message.textContent = text;
  const link = document.createElement("a");
  link.href = dashboardPath + "?host=" + encodeURIComponent(renderedHost);
  link.textContent = "Return to dashboard";
  alert.append(title, message, link);
  document.querySelector("[data-ui-status]").after(alert);
  showStatus("");
};
const updateControls = () => {
  for (const [control, disabled] of disabledControls) {
    control.disabled = disabled;
  }
  disabledControls.clear();
  if (!(submitting || navigating || uncertainHosts.has(renderedHost) || document.querySelector("[data-operation-loading], [data-inventory-loading]"))) return;
  for (const control of document.querySelectorAll(".container-actions button, .cleanup-actions button")) {
    disabledControls.set(control, control.disabled);
    control.disabled = true;
  }
};
const parsePage = text => new DOMParser().parseFromString(text, "text/html");
const loginRedirect = response => {
  if (response.redirected && new URL(response.url).pathname.endsWith("/login")) {
    window.location.replace(response.url);
    return true;
  }
  return false;
};
const preserveMaintenance = (current, next) => {
  if (!current || !next) return null;
  const details = [...current.querySelectorAll("details")];
  [...next.querySelectorAll("details")].forEach((item, index) => { item.open = details[index]?.open || false; });
  const focusedDetail = [...current.querySelectorAll("details > summary")].indexOf(document.activeElement);
  if (focusedDetail >= 0) return next.querySelectorAll("details > summary")[focusedDetail];
  const focused = document.activeElement;
  if (current.contains(focused) && focused.name) {
    return [...next.querySelectorAll("[name]")].find(item => item.name === focused.name && item.type === focused.type && item.value === focused.value);
  }
  return null;
};

async function navigate(destination, { replace = false, restore = false, refresh = false, position } = {}) {
  navigation?.abort();
  const controller = new AbortController();
  navigation = controller;
  const scrollRestore = restore ? { position: position || [0, 0] } : null;
  pendingScroll = scrollRestore;
  disposePage();
  navigating = true;
  updateControls();
  let scroll = [window.scrollX, window.scrollY];
  const focusHost = Boolean(document.activeElement?.closest(".host-controls"));
  const states = refresh ? new Map([...document.querySelectorAll("details.stack-group")].map(group => [group.dataset.project, group.open])) : new Map();
  showStatus("Connecting to " + (document.querySelector(".host-form select")?.selectedOptions[0]?.textContent || "agent") + "…");
  document.querySelector("#main")?.setAttribute("data-navigating", "");
  // Leave the live status outside the busy region so connection feedback is announced.
  document.querySelector("[data-inventory]")?.setAttribute("aria-busy", "true");
  try {
    const response = await fetch(destination, { headers: { "X-Docklight-Page": "1", ...(refresh ? { "X-Docklight-Full": "1" } : { "X-Docklight-Sections": "1" }) }, cache: "no-store", signal: controller.signal });
    if (controller.signal.aborted || loginRedirect(response)) return;
    const next = parsePage(await response.text());
    if (controller.signal.aborted) return;
    if (!response.ok) throw new Error(next.querySelector('[role="alert"]')?.textContent.trim() || "Page unavailable");
    const main = next.querySelector("main[data-dashboard]");
    const header = next.querySelector(".topbar");
    if (!main || !header || main.hasAttribute("data-loading")) throw new Error("Invalid dashboard response");
    const focused = document.activeElement;
    const maintenanceFocus = refresh ? preserveMaintenance(document.querySelector("[data-maintenance]"), main.querySelector("[data-maintenance]")) : null;
    if (refresh) scroll = [window.scrollX, window.scrollY];
    main.setAttribute("data-navigating", "");
    document.querySelector(".topbar").replaceWith(header);
    document.querySelector("#main").replaceWith(main);
    document.title = next.title;
    renderedHost = document.querySelector(".host-form select").value;
    if (!restore) window.history[replace ? "replaceState" : "pushState"](null, "", response.url + new URL(destination, location.href).hash);
    lastPageURL = location.href;
    navigating = false;
    disposePage = initPage(refresh ? states : undefined);
    updateControls();
    if (refresh && !focused.isConnected) (maintenanceFocus || main.querySelector("h1")).focus({ preventScroll: true });
    if (!refresh && !restore) {
      if (focusHost) main.querySelector(".host-form select").focus({ preventScroll: true });
      else main.querySelector("h1").focus({ preventScroll: true });
      window.scrollTo(0, 0);
    } else if (refresh) window.scrollTo(...scroll);
    await disposePage.ready;
    if (controller.signal.aborted) return;
    if (scrollRestore?.position) window.scrollTo(...scrollRestore.position);
    if (!main.querySelector('[role="alert"], [data-operation-loading], [data-inventory-loading]')) uncertainHosts.delete(renderedHost);
  } catch (error) {
    if (controller.signal.aborted) return;
    navigating = false;
    const select = document.querySelector(".host-form select");
    if (select) select.value = renderedHost;
    showRequestError("Connection failed. " + error.message + ". Retry using " + (document.querySelector("[data-coordinator]") ? "Refresh maintenance status." : "Reconnect."));
    document.querySelector("[data-loading-panel]")?.setAttribute("aria-busy", "false");
    // Keep the address paired with visible controls if a Back/Forward load fails.
    if (restore) window.history.replaceState(null, "", lastPageURL);
    disposePage = initPage();
  } finally {
    if (!controller.signal.aborted) {
      navigating = false;
      pendingScroll = null;
      if (restore) window.history.replaceState({ position: [window.scrollX, window.scrollY] }, "", location.href);
      lastPageURL = location.href;
      document.querySelector("#main")?.removeAttribute("data-navigating");
      document.querySelector("[data-inventory]")?.removeAttribute("aria-busy");
      updateControls();
    }
  }
}
let lastPageURL = location.href;
document.addEventListener("change", event => {
  if (event.target.matches(".host-form select")) event.target.form.requestSubmit();
});
document.addEventListener("click", event => {
  if (event.target.closest("[data-retry]")) { navigate(location.href, { replace: true }); return; }
  const link = event.target.closest("a[href]");
  if (!link || event.defaultPrevented || event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey || link.target || link.hasAttribute("download") || link.hasAttribute("data-operation-toggle")) return;
  const destination = new URL(link.href);
  if (link.getAttribute("href").startsWith("#") && pendingScroll) pendingScroll.position = null;
  if (destination.origin !== location.origin || destination.pathname !== dashboardPath || link.getAttribute("href").startsWith("#")) return;
  event.preventDefault();
  navigate(destination.href);
});
window.history.scrollRestoration = "manual";
const cancelScrollRestore = () => { if (pendingScroll) pendingScroll.position = null; };
window.addEventListener("wheel", cancelScrollRestore, { passive: true });
window.addEventListener("touchmove", cancelScrollRestore, { passive: true });
window.addEventListener("keydown", event => {
  if (event.key === "Tab" || (["ArrowUp", "ArrowDown", "PageUp", "PageDown", "Home", "End", " "].includes(event.key) && !event.target.closest("input, textarea, select, [contenteditable]"))) cancelScrollRestore();
});
window.addEventListener("scroll", () => {
  if (!navigating && !pendingScroll?.position) window.history.replaceState({ position: [window.scrollX, window.scrollY] }, "", location.href);
}, { passive: true });
window.addEventListener("popstate", event => {
  const previous = new URL(lastPageURL);
  if (!navigating && location.pathname === previous.pathname && location.search === previous.search) {
    lastPageURL = location.href;
    if (pendingScroll) pendingScroll.position = event.state?.position || null;
    if (event.state?.position) window.scrollTo(...event.state.position);
    return;
  }
  navigate(location.href, { restore: true, position: event.state?.position });
});
document.addEventListener("submit", async event => {
  const form = event.target;
  if (!form.matches(".host-form, .container-actions, .cleanup-actions")) return;
  event.preventDefault();
  const button = event.submitter || form.querySelector('button[type="submit"]');
  const body = new URLSearchParams(new FormData(form));
  if (button?.name) body.append(button.name, button.value);
  if (form.matches(".host-form")) {
    const destination = new URL(form.action);
    destination.search = body.toString();
    navigate(destination.href);
    return;
  }
  if (submitting || navigating || uncertainHosts.has(renderedHost) || document.querySelector("[data-operation-loading], [data-inventory-loading]")) return;
  submitting = true;
  document.querySelector("[data-request-error]")?.remove();
  const startedOn = navigation;
  const host = renderedHost;
  uncertainHosts.add(host);
  showStatus("Submitting " + button.textContent.trim() + "… Waiting for agent acceptance; do not resubmit.");
  form.setAttribute("aria-busy", "true");
  updateControls();
  let rejected = false;
  try {
    // Never abort or automatically replay a mutation when navigation changes.
    const response = await fetch(button.hasAttribute("formaction") ? button.formAction : form.action, {
      method: "POST", headers: { "X-Docklight-Page": "1" }, body, cache: "no-store",
    });
    if (loginRedirect(response)) return;
    if (!response.ok) {
      rejected = response.status < 500;
      const error = parsePage(await response.text()).querySelector('[role="alert"]')?.textContent.trim() || "Submission failed";
      if (rejected) uncertainHosts.delete(host);
      throw new Error(error);
    }
    const result = await response.json();
    const destination = new URL(result.location, location.href);
    if (destination.origin !== location.origin || destination.pathname !== dashboardPath) throw new Error("Invalid operation destination");
    submitting = false;
    if (navigation === startedOn) await navigate(destination.href);
    else showStatus("Operation accepted on " + host + ". Reconnect that host to inspect its output; current screen unchanged.");
  } catch (error) {
    if (!rejected) uncertainHosts.add(host);
    if (navigation === startedOn) showRequestError(error.message + " Check host state before retrying; no automatic resubmission.");
  } finally {
    submitting = false;
    form.removeAttribute("aria-busy");
    updateControls();
  }
});

function initPage(states) {
  const controller = new AbortController();
  const signal = controller.signal;
  const timers = new Set();
  const later = (callback, delay) => {
    if (signal.aborted) return;
    const timer = window.setTimeout(() => { timers.delete(timer); if (!signal.aborted) callback(); }, delay);
    timers.add(timer);
  };
  const fetch = async (url, options = {}) => {
    const response = await window.fetch(url, { ...options, signal });
    if (signal.aborted) throw new DOMException("Page changed", "AbortError");
    return response;
  };
  let observer;
  const dispose = () => {
    controller.abort();
    for (const timer of timers) window.clearTimeout(timer);
    observer?.disconnect();
  };
  if (document.querySelector("[data-loading]")) return dispose;
  initGroups(document, states, signal);
  const uiStatus = document.querySelector("[data-ui-status]");
  const setBuildCommit = (component, commit) => {
    if (signal.aborted) return;
    commit ||= "unknown";
    const label = document.querySelector(`[data-build-component="${component}"]`);
    label.textContent = commit === "unavailable" ? commit : commit.slice(0, 7);
    label.title = commit;
    label.setAttribute("aria-label", (component === "ui" ? "UI" : "Agent") + " build commit " + commit);
  };
  if (document.querySelector("[data-maintenance]")) {
    const refreshMaintenance = async () => {
      if (submitting) { later(refreshMaintenance, 5000); return; }
      const current = document.querySelector("[data-maintenance]");
      try {
        const response = await fetch(current.dataset.maintenanceUrl, { cache: "no-store" });
        if (response.redirected) { window.location.replace(response.url); return; }
        if (response.status === 409) { navigate(location.href, { replace: true, refresh: true }); return; }
        if (!response.ok) throw new Error("Maintenance status unavailable");
        const next = new DOMParser().parseFromString(await response.text(), "text/html").querySelector("[data-maintenance]");
        if (!next) throw new Error("Invalid maintenance status");
        if (signal.aborted) return;
        if (submitting) { later(refreshMaintenance, 5000); return; }
        if (current.dataset.running === "true" && next.dataset.running !== "true") {
          navigate(location.href, { replace: true, refresh: true });
          return;
        }
        if (current.dataset.running === "true" || next.dataset.running === "true") {
          const focused = preserveMaintenance(current, next);
          current.replaceWith(next);
          focused?.focus({ preventScroll: true });
        } else {
          // Keep form nodes intact: polling must preserve edits and keyboard focus.
          for (const status of current.querySelectorAll("[data-maintenance-host-status]")) {
            const fresh = [...next.querySelectorAll("[data-maintenance-host-status]")].find(item => item.dataset.maintenanceHostStatus === status.dataset.maintenanceHostStatus);
            if (fresh) status.replaceChildren(...fresh.childNodes);
          }
          const verification = current.querySelector("[data-maintenance-verification]");
          verification.replaceChildren(...next.querySelector("[data-maintenance-verification]").childNodes);
          const imageStatus = current.querySelector("[data-image-check-status]");
          const nextImageStatus = next.querySelector("[data-image-check-status]");
          if (imageStatus.innerHTML !== nextImageStatus.innerHTML) imageStatus.replaceChildren(...nextImageStatus.childNodes);
          const imageButton = current.querySelector('button[formaction]');
          if (imageButton) imageButton.disabled = next.querySelector('button[formaction]').disabled;
        }
        setBuildCommit("agent", next.dataset.agentCommit);
        updateControls();
        if (uiStatus.textContent.startsWith("Reconnecting to maintenance coordinator.")) showStatus("");
      } catch {
        if (signal.aborted) return;
        setBuildCommit("agent", "unavailable");
        for (const status of current.querySelectorAll("[data-maintenance-host-status]")) {
          const dot = document.createElement("span");
          dot.className = "maintenance-dot pending";
          dot.setAttribute("aria-hidden", "true");
          status.replaceChildren(dot, " Status unavailable · refresh failed");
        }
        showStatus("Reconnecting to maintenance coordinator. Do not resubmit updates.");
      }
      later(refreshMaintenance, 5000);
    };
    later(refreshMaintenance, 5000);
  }

  const initOperation = () => {
    const operation = document.querySelector("[data-operation-url]");
    if (!operation) return;
    const output = operation.querySelector(".operation-output");
    const badge = operation.querySelector("[data-operation-status]");
    const message = operation.querySelector("[data-operation-message]");
    const runningMessage = operation.dataset.status === "running"
      ? message.textContent
      : "Operation running. Output updates every three seconds; inventory refreshes when finished.";
    const setMessage = text => {
      if (signal.aborted) return;
      message.textContent = text;
      if (!submitting) showStatus(text);
    };
    const scrollToEnd = () => window.requestAnimationFrame(() => {
      if (signal.aborted) return;
      output.scrollTop = output.scrollHeight;
    });
    scrollToEnd();
    window.addEventListener("pageshow", scrollToEnd, { signal });
    observer = new ResizeObserver(scrollToEnd);
    observer.observe(output);
    const reopen = document.querySelector("[data-operation-reopen]");
    const acknowledgement = operation.querySelector("[data-operation-acknowledge]");
    acknowledgement.addEventListener("submit", async event => {
      event.preventDefault();
      const button = acknowledgement.querySelector("button");
      button.disabled = true;
      try {
        const response = await fetch(acknowledgement.action, { method: "POST", headers: { Accept: "application/json" }, body: new URLSearchParams(new FormData(acknowledgement)) });
        if (response.redirected && new URL(response.url).pathname.endsWith("/login")) {
          window.location.replace(response.url);
          return;
        }
        if (response.status !== 204) throw new Error("Acknowledgement failed");
        if (signal.aborted) return;
        if (uiStatus.textContent.startsWith("Cannot confirm output acknowledgement.")) showStatus("");
        operation.hidden = true;
        reopen.hidden = false;
        const destination = new URL(reopen.querySelector("a").href);
        destination.searchParams.set("output", "hidden");
        window.history.replaceState(null, "", destination);
        lastPageURL = location.href;
        reopen.querySelector("a").focus({ preventScroll: true });
      } catch {
        if (signal.aborted) return;
        showStatus("Cannot confirm output acknowledgement. Output remains visible; try again.");
      } finally {
        button.disabled = false;
      }
    }, { signal });
    for (const link of document.querySelectorAll("[data-operation-toggle]")) {
      link.addEventListener("click", event => {
        if (event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
        event.preventDefault();
        operation.hidden = false;
        reopen.hidden = true;
        window.history.replaceState(null, "", link.href);
        lastPageURL = location.href;
        operation.querySelector("button").focus({ preventScroll: true });
        scrollToEnd();
      }, { signal });
    }
    const active = status => status === "running" || status === "updating";
    const refreshInventory = async (remaining = 3) => {
      if (submitting) { later(() => refreshInventory(remaining), 3000); return; }
      const current = document.querySelector("[data-inventory]");
      if (!current) { later(() => refreshInventory(remaining), 3000); return; }
      if (current.contains(document.activeElement) && document.activeElement.closest("form, .image-update-detail")) {
        setMessage("Operation " + operation.dataset.status + ". Inventory refresh paused while controls have focus.");
        later(() => refreshInventory(remaining), 3000);
        return;
      }
      setMessage("Operation " + operation.dataset.status + ". Refreshing containers…");
      document.querySelector("[data-inventory]").setAttribute("aria-busy", "true");
      try {
        const response = await fetch(current.dataset.inventoryUrl, { cache: "no-store" });
        if (response.redirected) { window.location.replace(response.url); return; }
        if (!response.ok) throw new Error("Inventory unavailable");
        const next = new DOMParser().parseFromString(await response.text(), "text/html").querySelector("[data-inventory]");
        if (!next) throw new Error("Invalid inventory response");
        if (signal.aborted) return;
        if (submitting) { later(() => refreshInventory(remaining), 3000); return; }
        if (current.contains(document.activeElement) && document.activeElement.closest("form, .image-update-detail")) {
          later(() => refreshInventory(remaining), 3000);
          return;
        }
        const states = new Map([...current.querySelectorAll("details.stack-group")].map(group => [group.dataset.project, group.open]));
        initGroups(next, states, signal);
        const expanded = new Set([...current.querySelectorAll(".secondary-actions[open]")].map(item => item.closest("form").elements.id.value));
        for (const item of next.querySelectorAll(".secondary-actions")) item.open = expanded.has(item.closest("form").elements.id.value);
        const imageKey = item => JSON.stringify([item.closest("section").id, item.dataset.imageUpdateKey]);
        const imageDetails = new Set([...current.querySelectorAll(".image-update-detail[open]")].map(imageKey));
        for (const item of next.querySelectorAll(".image-update-detail")) item.open = imageDetails.has(imageKey(item));
        const scopes = new Map([...current.querySelectorAll('select[name="scope"]')].map(select => [select.form.elements.id.value, select.value]));
        for (const select of next.querySelectorAll('select[name="scope"]')) {
          if ([...select.options].some(option => option.value === scopes.get(select.form.elements.id.value))) select.value = scopes.get(select.form.elements.id.value);
        }
        const focusedStack = document.activeElement.closest("summary.stack-summary")?.parentElement.dataset.project;
        setBuildCommit("agent", next.dataset.agentCommit);
        setBuildCommit("ui", next.dataset.uiCommit);
        current.replaceWith(next);
        const metric = document.querySelector(".metric-line");
        metric.textContent = next.dataset.containers + " containers · " + next.dataset.resources + " resources";
        updateControls();
        if (focusedStack !== undefined) next.querySelector(`details.stack-group[data-project="${CSS.escape(focusedStack)}"] > summary`)?.focus({ preventScroll: true });
        setMessage("Operation " + operation.dataset.status + ". Inventory refreshed.");
      } catch {
        if (signal.aborted) return;
        if (!submitting) setBuildCommit("agent", "unavailable");
        setMessage(remaining > 1
          ? "Operation finished; inventory temporarily unavailable. Retrying automatically."
          : "Operation finished; inventory could not be refreshed. Reload to check current host state.");
      } finally {
        current.removeAttribute("aria-busy");
      }
      if (remaining > 1) later(() => refreshInventory(remaining - 1), 3000);
    };
    const poll = async () => {
      try {
        const response = await fetch(operation.dataset.operationUrl, { cache: "no-store" });
        if (response.redirected) {
          window.location.replace(response.url);
          return;
        }
        if (!response.ok) throw new Error("Operation unavailable");
        const job = await response.json();
        if (signal.aborted) return;
        if (!["running", "updating", "success", "failed"].includes(job.Status) || typeof job.Output !== "string") {
          throw new Error("Invalid operation response");
        }
        if (output.textContent !== job.Output) {
          output.textContent = job.Output;
        }
        badge.textContent = job.Status;
        badge.className = "badge badge-" + job.Status;
        operation.dataset.status = job.Status;
        if (!active(job.Status)) {
          scrollToEnd();
          await refreshInventory();
          return;
        }
        setMessage(job.Status === "updating"
          ? "Management update running. Reconnecting automatically if the agent briefly disconnects."
          : runningMessage + (job.Output.trim() ? "" : " Waiting for output."));
      } catch {
        if (signal.aborted) return;
        if (!submitting) setBuildCommit("agent", "unavailable");
        setMessage("Reconnecting to agent. Retrying automatically; do not resubmit.");
      }
      scrollToEnd();
      later(poll, 3000);
    };
    if (active(operation.dataset.status)) {
      setMessage((message.textContent.trim() || runningMessage) + (output.textContent.trim() ? "" : " Waiting for output."));
      later(poll, 3000);
    } else {
      setMessage("Operation " + operation.dataset.status + ". Checking container state…");
      later(() => refreshInventory(), 3000);
    }
  };
  initOperation();
  const loadSection = async (placeholder, selector, ready) => {
    if (!placeholder) return;
    try {
      const response = await fetch(placeholder.dataset.inventoryUrl || placeholder.dataset.operationPanelUrl, { cache: "no-store" });
      if (loginRedirect(response)) return;
      const next = parsePage(await response.text());
      if (signal.aborted) return;
      if (!response.ok) throw new Error(next.querySelector('[role="alert"]')?.textContent.trim() || "Section unavailable");
      const section = next.querySelector(selector);
      if (!section) throw new Error("Invalid section response");
      placeholder.replaceWith(section);
      ready(section);
    } catch (error) {
      if (signal.aborted) return;
      placeholder.setAttribute("aria-busy", "false");
      placeholder.textContent = "Section unavailable. Use Reconnect to retry.";
      showRequestError(error.message + ". Retry using Reconnect; no automatic resubmission.");
    }
    updateControls();
  };
  dispose.ready = Promise.all([
    loadSection(document.querySelector("[data-inventory-loading]"), "[data-inventory]", inventory => {
      initGroups(inventory, states, signal);
      setBuildCommit("agent", inventory.dataset.agentCommit);
      setBuildCommit("ui", inventory.dataset.uiCommit);
      document.querySelector(".metric-line").textContent = inventory.dataset.containers + " containers · " + inventory.dataset.resources + " resources";
    }),
    loadSection(document.querySelector("[data-operation-loading]"), "[data-operation-region]", initOperation),
  ]);
  return dispose;
}
disposePage = initPage();
if (document.querySelector("[data-loading]")) navigate(location.href, { replace: true });
