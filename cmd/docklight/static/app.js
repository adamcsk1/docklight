function bindAccordions(signal) {
  const key = "docklight:accordion:" + dashboardPath;
  const scope = document.querySelector("[data-dashboard]").dataset.viewId + ":" + renderedHost;
  let choices = {};
  try {
    const saved = JSON.parse(sessionStorage.getItem(key));
    if (saved?.scope === scope && saved.groups && typeof saved.groups === "object" && !Array.isArray(saved.groups)) {
      choices = saved.groups;
    } else {
      sessionStorage.removeItem(key);
    }
  } catch {
    // Native disclosures still work with unavailable or malformed storage.
  }
  const save = () => {
    try {
      sessionStorage.setItem(key, JSON.stringify({ scope, groups: choices }));
    } catch {
      // Storage can also fail at write time.
    }
  };
  if (document.querySelector(".fleet-filters")) {
    const params = new URLSearchParams(location.search);
    const filter = JSON.stringify(["node", "status", "q"].map(field => params.get(field) || ""));
    if (choices.filter !== undefined && choices.filter !== filter) {
      for (const name of Object.keys(choices)) if (name.startsWith("match:")) delete choices[name];
      delete choices.filter;
      save();
    }
    choices.filter = filter;
  }
  const groupName = group => {
    const { project, fleetHost } = group.dataset;
    if (project !== undefined) return "stack:" + project;
    return (group.hasAttribute("data-filter-match") ? "match:" : "fleet:") + fleetHost;
  };
  // The native toggle event can arrive after a reload or navigation has started.
  const observer = new MutationObserver(records => {
    for (const { target } of records) choices[groupName(target)] = target.open;
    save();
  });
  signal.addEventListener("abort", () => observer.disconnect(), { once: true });
  return (root, states) => {
    for (const group of root.querySelectorAll("details.stack-group, details[data-fleet-host]")) {
      const id = group.dataset.fleetHost ?? group.dataset.project;
      const name = groupName(group);
      if (states?.has(id)) {
        group.open = states.get(id);
      } else if (states && group.hasAttribute("data-filter-match") && name in choices) {
        // A host that starts matching again follows the filter's expanded default.
        delete choices[name];
        save();
      } else if (typeof choices[name] === "boolean") {
        group.open = choices[name];
      }
      if (location.hash.startsWith("#container-") && group.querySelector("strong:target")) group.open = true;
      observer.observe(group, { attributeFilter: ["open"] });
    }
  };
}
const setText = (node, text) => {
  if (node.textContent !== text) node.textContent = text;
};
// Progress and form feedback can change before a recovery warning is resolved.
const showStatus = (text, warning) => {
  const status = document.querySelector("[data-ui-status]");
  if (warning !== undefined) status.dataset.warning = warning;
  setText(status, [text, status.dataset.warning].filter(Boolean).join(" "));
};
const activeJob = status => status === "running" || status === "updating";
const showSubmission = (host, text) => {
  const status = document.querySelector("[data-submission-status]");
  status.dataset.host = host;
  setText(status, text);
};
// A count is not an identity: two bulk selections of the same size can target different resources.
function confirmationKey(form) {
  const { host, kind, id, operation } = form.elements;
  // The update helper redeploys the whole service even though the POST names one container.
  const scope = operation.value === "update" ? "service" : form.elements.scope?.value;
  const group = form.closest(".stack-group");
  let targets = [form];
  if (operation.value === "delete-unused") {
    targets = [...form.closest("section").querySelectorAll(".resource-row form")];
  } else if (scope) {
    targets = [...group.querySelectorAll("form")].filter(item => scope === "stack" || item.dataset.service === form.dataset.service);
  }
  return JSON.stringify([host.value, kind.value, id.value, operation.value, scope, group?.dataset.project, form.elements.rollback_selection?.value,
    targets.map(item => [item.elements.id.value, item.dataset.service, item.getAttribute("aria-label")])]);
}
function restoreConfirmations(current, next) {
  const checked = current.querySelectorAll('[name="confirmed"]:checked');
  if (!checked.length) return false;
  const keys = new Set([...checked].map(field => confirmationKey(field.form)));
  for (const field of next.querySelectorAll('[name="confirmed"]:enabled')) {
    // Docker identifies volumes by reusable names, even in a bulk selection.
    if (field.form.elements.kind.value === "volume") continue;
    if (keys.delete(confirmationKey(field.form))) field.checked = true;
  }
  return keys.size > 0;
}
let submittingHost;
let deferredOutcome;
let navigating = false;
let pendingScroll;
let navigation;
let disposePage = () => {};
// Ordinary actions carry a request/job ID; coordinator submissions have no job.
const uncertainHosts = new Map();
const disabledControls = new Set();
// A failed navigation rebinds the same log. A replacement log must start fresh.
const pausedOutput = new WeakMap();
// Back/Forward can revisit older results while a newer job still needs checks.
const inventoryChecks = new Map();
function checksFor(host, id, remaining = 0) {
  if (!inventoryChecks.has(host)) inventoryChecks.set(host, new Map());
  const jobs = inventoryChecks.get(host);
  const checks = jobs.get(id) ?? { remaining };
  // Keep the most recently viewed results up to the agent's ordinary history limit.
  jobs.delete(id);
  jobs.set(id, checks);
  if (jobs.size > 100) jobs.delete(jobs.keys().next().value);
  return checks;
}
const readHeaders = { "X-Docklight-Fetch": "1", "X-Docklight-Operation-Bar": "1" };
const dashboardPath = document.querySelector(".host-form")?.getAttribute("action");
let renderedHost = document.querySelector(".host-form select")?.value;
// Retire only this installation's pre-session accordion preferences.
try {
  const legacy = "docklight:accordion:[" + JSON.stringify(dashboardPath.slice(0, -1)) + ",";
  for (const key of Object.keys(localStorage)) {
    if (key.startsWith(legacy)) localStorage.removeItem(key);
  }
} catch {
  // Persistent storage is optional.
}
// A POST can finish while the destination dashboard is still being fetched.
const reportOutcome = show => {
  if (navigating) deferredOutcome = show;
  else show();
};
function showAccepted(host, destination) {
  // A failed dashboard read leaves the existing link (and its focus) intact.
  if (document.querySelector("[data-accepted-operation]")) return;
  const link = document.createElement("a");
  link.dataset.acceptedOperation = host;
  link.href = destination;
  link.textContent = host === renderedHost ? "View accepted operation and refresh controls" : "View accepted operation on " + host;
  showSubmission(host, (host === renderedHost ? "Operation accepted." : "Operation accepted on " + host + ".") + " Use the link below to inspect the result.");
  document.querySelector("[data-submission-status]").after(link);
}
const showRequestError = (text, focus = false, host) => {
  const kind = host ? "submission" : "connection";
  document.querySelector(`[data-request-error="${kind}"]`)?.remove();
  const alert = document.createElement("section");
  alert.className = "alert alert-danger";
  alert.dataset.requestError = kind;
  alert.setAttribute("role", "alert");
  const title = document.createElement("h2");
  title.textContent = "Request failed";
  const message = document.createElement("p");
  message.textContent = text;
  const link = document.createElement("a");
  link.href = dashboardPath + "?host=" + encodeURIComponent(host || renderedHost);
  link.textContent = host && host !== renderedHost ? "Open dashboard for " + host : "Return to dashboard";
  alert.append(title, message, link);
  document.querySelector("[data-ui-status]").after(alert);
  if (host) showSubmission(host, "");
  if (focus) {
    alert.tabIndex = -1;
    alert.focus();
  }
};
function clearFieldError(root = document) {
  const error = root.querySelector("#field-error");
  if (!error) return;
  const field = root.querySelector('[aria-describedby~="field-error"]');
  field.removeAttribute("aria-invalid");
  const description = field.getAttribute("aria-describedby").replace("field-error", "").trim();
  if (description) field.setAttribute("aria-describedby", description);
  else field.removeAttribute("aria-describedby");
  error.remove();
}
function fieldError(field, text) {
  clearFieldError();
  const error = document.createElement("p");
  error.id = "field-error";
  error.className = "alert alert-danger";
  error.textContent = text;
  field.closest("label").before(error);
  field.setAttribute("aria-invalid", "true");
  field.setAttribute("aria-describedby", ("field-error " + (field.getAttribute("aria-describedby") || "")).trim());
  field.focus({ preventScroll: true });
  error.scrollIntoView({ block: "center" });
}
const incompatibleScope = button => {
  if (button.hasAttribute("data-container-only")) return Boolean(button.form.elements.scope?.value);
  if (!button.hasAttribute("data-compose")) return false;
  const scope = button.form.elements.scope?.value;
  return !scope || (button.dataset.compose === "stack" && scope !== "stack");
};
const mutationsLocked = () => submittingHost || navigating || uncertainHosts.has(renderedHost) ||
  document.querySelector('[data-reconnect-required], [data-operation-loading], [data-inventory-loading], [data-reconnecting], [data-operation-url][data-status="unavailable"]');
const setControlDisabled = (control, disabled) => {
  // Native disabling drops button focus. Its handler must also guard activation.
  if (disabled && control === document.activeElement && control.matches("button")) {
    control.setAttribute("aria-disabled", "true");
  } else {
    control.removeAttribute("aria-disabled");
    control.disabled = disabled;
  }
};
const updateControls = () => {
  for (const control of disabledControls) setControlDisabled(control, false);
  disabledControls.clear();
  const frozen = submittingHost || uncertainHosts.has(renderedHost);
  const locked = mutationsLocked();
  for (const control of document.querySelectorAll(':is(.container-actions, .cleanup-actions) :is(button, select, input[type="checkbox"]):enabled')) {
    const button = control.matches("button");
    const disable = button ? locked || incompatibleScope(control) : frozen;
    if (!disable) continue;
    disabledControls.add(control);
    setControlDisabled(control, true);
  }
};
const parsePage = text => new DOMParser().parseFromString(text, "text/html");
function validateOperationMarkup(root) {
  if ((root.matches("main[data-dashboard]") && !root.querySelector("[data-submission-status]")) ||
      root.querySelector("[data-operation-url]:not(details.operation-bar)")) {
    throw new Error("Docklight version changed. Reload this tab to view the operation");
  }
}
const loginRedirect = response => {
  if (response.status === 401 && response.headers.has("Location")) {
    window.location.replace(response.headers.get("Location") + "?expired=1");
    return true;
  }
  if (response.redirected && new URL(response.url).pathname.endsWith("/login")) {
    window.location.replace(response.url);
    return true;
  }
  // Another tab can log out and back in between polls without a 401 here.
  const view = response.headers.get("X-Docklight-View");
  if (view && view !== document.querySelector("[data-dashboard]").dataset.viewId) {
    navigate(location.href, { replace: true });
    return true;
  }
  return false;
};
const matchingStep = (section, step) => [...section.querySelectorAll("details[data-service]")].find(item =>
  item.dataset.host === step.dataset.host && item.dataset.service === step.dataset.service);
function preserveMaintenance(next) {
  const current = document.querySelector("[data-maintenance]");
  const section = next.querySelector("[data-maintenance]");
  const focused = document.activeElement;
  const positions = new Map();
  let target;
  next.querySelector(".build-info").open = document.querySelector(".build-info").open;
  if (current && section && current.dataset.run === section.dataset.run) {
    for (const step of current.querySelectorAll("details[data-service]")) {
      const fresh = matchingStep(section, step);
      if (!fresh) continue;
      if (step.open) {
        fresh.open = true;
        positions.set(fresh.querySelector("pre"), step.querySelector("pre").scrollTop);
      }
      if (step.contains(focused)) target = fresh.querySelector(focused.localName);
    }
  }
  if (focused.closest(".build-info")) target = next.querySelector(".build-info summary");
  if (focused.matches("a")) {
    const links = focused.closest(".topbar") ? ".topbar a" : "main a";
    target = [...next.querySelectorAll(links)].find(a => a.getAttribute("href") === focused.getAttribute("href") && a.textContent === focused.textContent);
  }
  if (focused.matches("button")) target = [...next.querySelectorAll("button:enabled")].find(b =>
    b.form.getAttribute("action") === focused.form.getAttribute("action") && b.getAttribute("formaction") === focused.getAttribute("formaction"));
  if (focused.matches('input[type="checkbox"]')) target = [...next.querySelectorAll('input[type="checkbox"]:enabled')].find(item =>
    item.name === focused.name && item.value === focused.value);
  return () => {
    for (const [log, position] of positions) log.scrollTop = position;
    if (!focused.isConnected) (target || document.querySelector("h1")).focus({ preventScroll: true });
  };
}

async function navigate(destination, { replace = false, restore = false, refresh = false, position, acceptedHost, reconnect = false } = {}) {
  // A read started before acceptance cannot establish the post-submission state.
  const pendingHost = submittingHost;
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
    const response = await fetch(destination, {
      headers: {
        ...readHeaders, "X-Docklight-Page": "1", "X-Docklight-Build-Details": "1",
        ...(refresh ? { "X-Docklight-Full": "1" } : { "X-Docklight-Sections": "1" }),
      },
      cache: "no-store", signal: controller.signal,
    });
    if (controller.signal.aborted || loginRedirect(response)) return;
    const next = parsePage(await response.text());
    if (controller.signal.aborted) return;
    if (!response.ok) throw new Error(next.querySelector('[role="alert"]')?.textContent.trim() || "Page unavailable");
    const main = next.querySelector("main[data-dashboard]");
    const header = next.querySelector(".topbar");
    if (!main || !header || main.hasAttribute("data-loading")) throw new Error("Invalid dashboard response");
    validateOperationMarkup(main);
    const restoreMaintenance = refresh ? preserveMaintenance(next) : null;
    if (refresh) scroll = [window.scrollX, window.scrollY];
    main.setAttribute("data-navigating", "");
    // Keep the original log node and its paused buffer until the agent responds.
    const previous = reconnect && document.querySelector("[data-operation-url]");
    const pending = main.querySelector("[data-operation-loading]");
    if (previous && pending && main.querySelector(".host-form select").value === renderedHost) {
      previous.hidden = true;
      pending.append(previous);
    }
    document.querySelector(".topbar").replaceWith(header);
    document.querySelector("#main").replaceWith(main);
    document.title = next.title;
    renderedHost = document.querySelector(".host-form select").value;
    if (!restore) window.history[replace ? "replaceState" : "pushState"](null, "", response.url + new URL(destination, location.href).hash);
    lastPageURL = location.href;
    navigating = false;
    disposePage = initPage(refresh ? states : undefined, acceptedHost === renderedHost);
    updateControls();
    restoreMaintenance?.();
    if (!refresh && !restore) {
      if (focusHost) main.querySelector(".host-form select").focus({ preventScroll: true });
      else main.querySelector("h1").focus({ preventScroll: true });
      window.scrollTo(0, 0);
    } else if (refresh) window.scrollTo(...scroll);
    await disposePage.ready;
    if (controller.signal.aborted) return;
    if (scrollRestore?.position) window.scrollTo(...scrollRestore.position);
    // A warning about another maintenance host does not make this dashboard incomplete.
    const unavailable = main.hasAttribute("data-dashboard-error") || main.querySelector('[data-operation-loading], [data-inventory-loading], [data-request-error="connection"]');
    if (pendingHost !== renderedHost && !unavailable && uncertainHosts.has(renderedHost)) {
      const expected = uncertainHosts.get(renderedHost);
      const requested = new URL(response.url).searchParams.get("job");
      const operation = main.querySelector("[data-operation-url]");
      const matches = operation && new URL(operation.dataset.operationUrl, location.href).searchParams.get("job") === expected;
      if (expected === null || (main.querySelector("[data-inventory]") && main.querySelector("[data-operation-region]") && (!requested || matches))) {
        uncertainHosts.delete(renderedHost);
      } else if (!submittingHost && !main.querySelector("[data-accepted-operation]")) {
        showSubmission(renderedHost, "Open Containers and use Reconnect to verify the last operation before making changes.");
      }
    }
    if (acceptedHost && main.querySelector("[data-operation-loading]")) showAccepted(acceptedHost, destination);
  } catch (error) {
    if (controller.signal.aborted) return;
    navigating = false;
    const select = document.querySelector(".host-form select");
    if (reconnect && new URL(destination, location.href).searchParams.get("host") === renderedHost) {
      document.querySelector("#main").setAttribute("data-reconnect-required", "");
    }
    if (select) select.value = renderedHost;
    showStatus("");
    if (acceptedHost) showAccepted(acceptedHost, destination);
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
document.addEventListener("invalid", event => {
  if (!event.target.matches(".delete-action input")) return;
  event.preventDefault();
  if (submittingHost || navigating) return;
  fieldError(event.target, "Confirm deletion before choosing Delete stopped.");
}, true);
document.addEventListener("change", event => {
  const field = event.target;
  if (field.matches(".host-form select")) field.form.requestSubmit();
  if (field.matches('[name="scope"]')) updateControls();
  if (field.matches('[aria-invalid="true"], [name="selected"]:checked')) clearFieldError(field.form);
  if (field.matches('[name="scope"], [name="selected"], [name="skip_offline"]')) {
    const confirmation = field.form.elements.confirmed;
    if (confirmation?.checked) {
      confirmation.checked = false;
      if (!mutationsLocked()) showStatus("Selection changed. Confirm the new selection before proceeding.");
    }
  }
});
document.addEventListener("click", event => {
  if (event.target.closest("[data-retry]")) { navigate(location.href, { replace: true }); return; }
  const link = event.target.closest("a[href]");
  if (!link || event.defaultPrevented || event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey || link.target || link.hasAttribute("download")) return;
  const destination = new URL(link.href);
  if (link.getAttribute("href").startsWith("#") && pendingScroll) pendingScroll.position = null;
  if (destination.origin !== location.origin || destination.pathname !== dashboardPath || link.getAttribute("href").startsWith("#")) return;
  event.preventDefault();
  navigate(destination.href, { acceptedHost: link.dataset.acceptedOperation });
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
  const button = event.submitter;
  if (form.matches(".host-form")) {
    const destination = new URL(form.action);
    destination.search = new URLSearchParams(new FormData(form)).toString();
    navigate(destination.href, { reconnect: true });
    return;
  }
  if (!button?.matches("button:enabled") || incompatibleScope(button) || mutationsLocked()) return;
  const body = new URLSearchParams(new FormData(form, button));
  const firstHost = form.querySelector('input[type="checkbox"][name="selected"]:enabled');
  if (firstHost && !body.has("selected")) {
    fieldError(firstHost, "Select at least one host.");
    return;
  }
  clearFieldError();
  for (const notice of document.querySelectorAll("[data-request-error], [data-accepted-operation]")) notice.remove();
  const startedOn = navigation;
  const host = renderedHost;
  const previous = document.querySelector("[data-operation-url]");
  // A rejection leaves a running job current, even if it finishes during the POST.
  if (previous && !activeJob(previous.dataset.status)) previous.dataset.superseded = "";
  submittingHost = host;
  const requestID = form.closest("[data-maintenance]") ? null : body.get("request_id") || "";
  uncertainHosts.set(host, requestID);
  showStatus("");
  showSubmission(host, "Submitting " + button.textContent.trim() + "… Waiting for agent acceptance; do not resubmit.");
  form.setAttribute("aria-busy", "true");
  updateControls();
  const caller = document.activeElement;
  let rejected = false;
  try {
    // Never abort or automatically replay a mutation when navigation changes.
    const response = await fetch(button.hasAttribute("formaction") ? button.formAction : form.action, {
      method: "POST", headers: { "X-Docklight-Page": "1", "X-Docklight-Fetch": "1" }, body, cache: "no-store",
    });
    if (loginRedirect(response)) return;
    if (!response.ok) {
      rejected = response.status < 500 || response.headers.get("X-Docklight-Outcome") === "rejected";
      if (rejected) uncertainHosts.delete(host);
      const error = parsePage(await response.text()).querySelector('[role="alert"]')?.textContent.trim() || "Submission failed";
      throw new Error(error);
    }
    const result = await response.json();
    const destination = new URL(result.location, location.href);
    if (destination.origin !== location.origin || destination.pathname !== dashboardPath) throw new Error("Invalid operation destination");
    const job = destination.searchParams.get("job");
    // A concurrent Reconnect may already have seen this job before the POST returned.
    if (job) {
      uncertainHosts.set(host, job);
      checksFor(host, job).remaining = 3;
    }
    if (navigation === startedOn && document.activeElement === caller) {
      submittingHost = null;
      showSubmission(host, "Operation accepted.");
      return navigate(destination.href, { acceptedHost: host });
    }
    reportOutcome(() => showAccepted(host, destination.href));
  } catch (error) {
    // The agent may have accepted the request and finished before Reconnect.
    if (!rejected && requestID) checksFor(host, requestID).remaining = 3;
    const samePage = navigation === startedOn;
    const message = (samePage ? "" : "Request on " + host + ": ") + error.message + (rejected ? "" : " Check host state before retrying; no automatic resubmission.");
    reportOutcome(() => showRequestError(message, samePage && document.activeElement === caller, host));
  } finally {
    submittingHost = null;
    form.removeAttribute("aria-busy");
    updateControls();
  }
});

function focusInventoryLink(href, options) {
  // A refresh can remove the container or move its log link into a closed disclosure.
  const link = [...document.querySelectorAll("[data-inventory] a")].find(item => item.href === href);
  link?.focus(options);
  if (document.activeElement !== link) document.querySelector("#containers-title")?.focus();
}

function initLogs(signal) {
  const panel = document.querySelector("[data-container-logs]");
  if (!panel) return;
  const output = panel.querySelector("pre");
  const status = panel.querySelector("[data-log-status]");
  const copyStatus = panel.querySelector("[data-copy-status]");
  const tail = panel.querySelector("[name=tail]");
  const timestamps = panel.querySelector("[name=timestamps]");
  const filter = panel.querySelector("[type=search]");
  const follow = panel.querySelector("[data-log-follow]");
  const copy = panel.querySelector("[data-log-copy]");
  const download = panel.querySelector("[data-log-download]");
  let url, snapshot, truncated, applied, request, timer, paused, failed, loading;
  const exportsDisabled = () => loading || !output.textContent;
  const stop = () => {
    window.clearTimeout(timer);
    request?.abort();
    loading = false;
  };
  const render = () => {
    const term = filter.value.toLowerCase();
    const text = term && snapshot ? snapshot.split("\n").filter(line => line.toLowerCase().includes(term)).join("\n") : snapshot || "";
    if (output.textContent !== text) setText(copyStatus, "");
    setText(output, text);
    for (const button of [copy, download]) setControlDisabled(button, exportsDisabled());
    setText(follow, paused ? "Jump to latest" : "Pause logs");
    let message = paused ? "Paused." : "Following every 3 seconds.";
    if (loading) {
      message = snapshot ? "Refreshing logs. Showing the last successful snapshot." : "Loading logs…";
    } else if (failed) {
      message = "Logs unavailable. Check the agent, container and Docker logging driver. Jump to latest to retry.";
      if (snapshot) message += " Showing the last successful snapshot.";
    } else if (!text && snapshot !== null) {
      message += snapshot ? " No matching lines." : " No log output.";
    }
    if (truncated) message += " Earlier output truncated (256 KiB limit).";
    setText(status, message);
    if (!paused) output.scrollTop = output.scrollHeight;
  };
  const refresh = async (manual = false) => {
    stop();
    if (manual) {
      loading = true;
      render();
    }
    request = new AbortController();
    const { signal } = request;
    const target = new URL(url);
    target.searchParams.set("tail", tail.value);
    target.searchParams.set("timestamps", timestamps.checked);
    try {
      const response = await fetch(target, { headers: readHeaders, cache: "no-store", signal });
      if (signal.aborted || loginRedirect(response)) return;
      if (response.status !== 200 || !/^text\/plain(?:;|$)/i.test(response.headers.get("Content-Type"))) throw new Error();
      const text = await response.text();
      if (signal.aborted) return;
      snapshot = text;
      truncated = response.headers.get("X-Docklight-Log-Truncated") === "1";
      applied = target.searchParams;
      failed = false;
      if (!paused) timer = window.setTimeout(refresh, 3000);
    } catch {
      if (signal.aborted) return;
      failed = true;
      return pause();
    }
    loading = false;
    render();
  };
  const pause = () => {
    if (loading && applied) {
      tail.value = applied.get("tail");
      timestamps.checked = applied.get("timestamps") === "true";
    }
    stop();
    paused = true;
    render();
  };
  const close = () => {
    stop();
    panel.hidden = true;
    url = snapshot = applied = null;
    truncated = false;
    output.textContent = copyStatus.textContent = filter.value = "";
  };
  const dismiss = () => {
    const href = url.href;
    close();
    focusInventoryLink(href);
  };
  signal.addEventListener("abort", close);
  window.addEventListener("pagehide", close, { signal });
  document.addEventListener("click", event => {
    const link = event.target.closest("[data-view-logs]");
    if (!link || event.defaultPrevented || event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    close();
    url = new URL(link.href);
    setText(panel.querySelector("[data-log-name]"), link.dataset.viewLogs);
    setText(panel.querySelector("[data-log-id]"), url.searchParams.get("id"));
    tail.value = "500";
    timestamps.checked = failed = paused = false;
    panel.hidden = false;
    refresh(true);
    panel.querySelector("h2").focus({ preventScroll: true });
    panel.scrollIntoView({ block: "start" });
  }, { signal });
  panel.querySelector("[data-log-close]").addEventListener("click", dismiss, { signal });
  panel.addEventListener("keydown", event => {
    if (event.key === "Escape" && !(event.target === filter && filter.value)) dismiss();
  }, { signal });
  for (const field of [tail, timestamps]) field.addEventListener("change", () => refresh(true), { signal });
  filter.addEventListener("input", render, { signal });
  output.addEventListener("scroll", () => {
    if (!paused && !panel.hidden && output.scrollHeight - output.clientHeight - output.scrollTop > 2) pause();
  }, { signal });
  follow.addEventListener("click", () => {
    if (!paused) return pause();
    paused = false;
    refresh(true);
  }, { signal });
  copy.addEventListener("click", async () => {
    if (exportsDisabled()) return;
    const source = url;
    const text = output.textContent;
    setText(copyStatus, "");
    let message;
    try {
      await navigator.clipboard.writeText(text);
      message = "Visible logs copied.";
    } catch {
      message = "Clipboard unavailable. Select and copy the text manually.";
    }
    if (source === url && text === output.textContent) setText(copyStatus, message);
  }, { signal });
  download.addEventListener("click", () => {
    if (exportsDisabled()) return;
    const link = document.createElement("a");
    link.href = URL.createObjectURL(new Blob([output.textContent], { type: "text/plain;charset=utf-8" }));
    link.download = "docklight-" + url.searchParams.get("id").slice(0, 12) + ".log";
    link.click();
    URL.revokeObjectURL(link.href);
  }, { signal });
}

function initPage(states, accepted = false) {
  if (submittingHost) showSubmission(submittingHost, "Waiting for agent acceptance on " + submittingHost + "; do not resubmit.");
  deferredOutcome?.();
  deferredOutcome = null;
  const controller = new AbortController();
  const signal = controller.signal;
  const timers = new Set();
  const later = (callback, delay) => {
    if (signal.aborted) return;
    const timer = window.setTimeout(() => { timers.delete(timer); if (!signal.aborted) callback(); }, delay);
    timers.add(timer);
  };
  const fetch = async (url, options = {}) => {
    const response = await window.fetch(url, { ...options, headers: { ...options.headers, ...readHeaders }, signal });
    if (signal.aborted) throw new DOMException("Page changed", "AbortError");
    return response;
  };
  let observer;
  const dispose = () => {
    controller.abort();
    for (const timer of timers) window.clearTimeout(timer);
    observer?.disconnect();
  };
  if (document.querySelector("[data-loading]")) {
    document.querySelector("[data-retry]").hidden = false;
    return dispose;
  }
  const initGroups = bindAccordions(signal);
  initGroups(document, states);
  initLogs(signal);
  const uiStatus = document.querySelector("[data-ui-status]");
  const fleet = document.querySelector("[data-fleet-results]");
  if (fleet) {
    const refresh = async () => {
      try {
        if (document.hidden || fleet.contains(document.activeElement)) return;
        const response = await fetch(location.href, { cache: "no-store" });
        if (loginRedirect(response)) return;
        const page = parsePage(await response.text());
        const next = page.querySelector("[data-fleet-results]");
        if (signal.aborted || fleet.contains(document.activeElement)) return;
        if (!response.ok || !next) throw new Error();
        const previous = document.querySelector("[data-master-conflict]");
        const conflict = page.querySelector("[data-master-conflict]");
        if (previous?.textContent !== conflict?.textContent) {
          previous?.remove();
          if (conflict) document.querySelector(".fleet-filters").before(conflict);
          fleet.closest("[data-dashboard]").toggleAttribute("data-dashboard-error", !!conflict);
          const link = document.querySelector("[data-maintenance-link]");
          const nextLink = page.querySelector("[data-maintenance-link]");
          if (link === document.activeElement) document.querySelector("h1").focus({ preventScroll: true });
          link?.remove();
          if (nextLink) document.querySelector(".nav").append(nextLink);
        }
        const expanded = new Map([...fleet.querySelectorAll("[data-fleet-host]")].map(host => [host.dataset.fleetHost, host.open]));
        initGroups(next, expanded);
        fleet.replaceChildren(...next.childNodes);
        showStatus("");
      } catch {
        if (!signal.aborted) showStatus("Fleet refresh failed. Showing the previous snapshot.");
      } finally {
        later(refresh, Number(fleet.dataset.interval));
      }
    };
    later(refresh, Number(fleet.dataset.interval));
    return dispose;
  }
  const setBuildCommit = (component, commit) => {
    if (signal.aborted) return;
    commit ||= "unknown";
    const label = document.querySelector(`[data-build-component="${component}"]`);
    setText(label, commit === "unavailable" ? commit : commit.slice(0, 7));
    const full = document.querySelector(`[data-full-commit="${component}"]`);
    if (full) setText(full, commit);
  };
  if (document.querySelector("[data-maintenance]")) {
    const refreshMaintenance = async () => {
      if (submittingHost) { later(refreshMaintenance, 5000); return; }
      const current = document.querySelector("[data-maintenance]");
      try {
        const response = await fetch(current.dataset.maintenanceUrl, { cache: "no-store" });
        if (loginRedirect(response)) return;
        if (response.status === 409) { navigate(location.href, { replace: true, refresh: true }); return; }
        if (!response.ok) throw new Error("Maintenance status unavailable");
        const next = new DOMParser().parseFromString(await response.text(), "text/html").querySelector("[data-maintenance]");
        if (!next) throw new Error("Invalid maintenance status");
        if (signal.aborted) return;
        if (submittingHost) { later(refreshMaintenance, 5000); return; }
        if (current.dataset.run !== next.dataset.run || current.dataset.runStatus !== next.dataset.runStatus) {
          navigate(location.href, { replace: true, refresh: true });
          return;
        }
        // Keep the log, disclosure and form nodes intact while readers navigate.
        for (const step of current.querySelectorAll("details[data-service]")) {
          const fresh = matchingStep(next, step);
          if (!fresh) continue;
          for (const child of step.children) {
            const text = fresh.querySelector(child.localName).textContent;
            if (child.textContent === text) continue;
            const position = child.scrollTop;
            child.textContent = text;
            child.scrollTop = position;
          }
        }
        for (const status of current.querySelectorAll("[data-maintenance-host-status]")) {
          const fresh = [...next.querySelectorAll("[data-maintenance-host-status]")].find(item => item.dataset.maintenanceHostStatus === status.dataset.maintenanceHostStatus);
          if (fresh && status.innerHTML !== fresh.innerHTML) status.replaceChildren(...fresh.childNodes);
        }
        for (const selector of ['p[role="status"]', ".maintenance-features", "[data-maintenance-verification]", "[data-maintenance-error]", "[data-image-check-status]"]) {
          const status = current.querySelector(selector);
          const fresh = next.querySelector(selector);
          if (status && fresh && status.innerHTML !== fresh.innerHTML) status.replaceChildren(...fresh.childNodes);
        }
        const imageButton = current.querySelector('button[formaction]');
        if (imageButton) imageButton.disabled = !next.querySelector('button[formaction]:enabled');
        setBuildCommit("agent", next.dataset.agentCommit);
        updateControls();
        if (uiStatus.textContent.startsWith("Reconnecting to maintenance coordinator.")) showStatus("");
      } catch {
        if (signal.aborted) return;
        setBuildCommit("agent", "unavailable");
        for (const status of current.querySelectorAll("[data-maintenance-host-status]")) {
          const transport = status.querySelector("[data-transport]");
          const dot = document.createElement("span");
          dot.className = "maintenance-dot pending";
          dot.setAttribute("aria-hidden", "true");
          status.replaceChildren(dot, " Status unavailable · refresh failed");
          if (transport) status.append(transport);
        }
        showStatus("Reconnecting to maintenance coordinator. Do not resubmit updates.");
      }
      later(refreshMaintenance, 5000);
    };
    later(refreshMaintenance, 5000);
  }

  const resolveTarget = () => {
    const target = document.querySelector("[data-operation-container]");
    if (!target) return;
    const name = document.querySelector(`[data-container-id="${CSS.escape(target.dataset.operationContainer)}"]`);
    if (name) setText(target, name.textContent);
  };
  const initOperation = (concurrent = false) => {
    const operation = document.querySelector("[data-operation-url]");
    if (!operation || operation.hidden) return;
    if (accepted) operation.open = true;
    const output = operation.querySelector(".operation-output");
    const badge = operation.querySelector("[data-operation-status]");
    const submission = document.querySelector("[data-submission-status]");
    // Announce changes once, outside the disclosure, even while it is closed.
    const setMessage = (text, inventoryWarning) => {
      if (signal.aborted) return;
      if (submission.dataset.host === renderedHost && (uncertainHosts.has(renderedHost) || operation.hasAttribute("data-superseded"))) {
        if (inventoryWarning !== undefined) showStatus("", inventoryWarning);
        return;
      }
      showStatus(text, inventoryWarning);
    };
    const reportProgress = log => {
      if (operation.dataset.status === "updating") {
        setMessage("Management update running. Reconnecting automatically if the agent briefly disconnects.");
        return;
      }
      const progress = operation.dataset.action === "build"
        ? "Build running; other changes on this host are blocked. Builds may take up to two hours."
        : "Operation running.";
      setMessage(progress + (log.trim() ? "" : " Waiting for output."));
    };
    const follow = operation.querySelector("[data-follow]");
    const state = operation.querySelector("[data-output-state]");
    const updateFollow = () => {
      const paused = pausedOutput.has(output);
      const active = activeJob(operation.dataset.status);
      // Do not remove a focused control when a job finishes.
      follow.hidden = !active && !paused && document.activeElement !== follow;
      setText(follow, paused || !active ? "Jump to latest" : "Pause output");
      setText(state, paused ? "Output paused." : "");
    };
    const pause = () => {
      if (pausedOutput.has(output)) return;
      pausedOutput.set(output, output.textContent);
      updateFollow();
    };
    let followedTop = output.scrollTop;
    const scrollToEnd = () => window.requestAnimationFrame(() => {
      if (signal.aborted || pausedOutput.has(output) || !operation.open) return;
      output.scrollTop = output.scrollHeight;
      followedTop = output.scrollTop;
    });
    output.addEventListener("scroll", () => {
      // A resize can move the bottom before the last automatic scroll event arrives.
      if (operation.open && output.scrollTop < followedTop && output.scrollHeight - output.clientHeight - output.scrollTop > 2) pause();
    }, { signal });
    follow.addEventListener("click", () => {
      if (activeJob(operation.dataset.status) && !pausedOutput.has(output)) return pause();
      if (pausedOutput.has(output)) {
        setText(output, pausedOutput.get(output));
        pausedOutput.delete(output);
      }
      if (!activeJob(operation.dataset.status)) output.focus();
      updateFollow();
      scrollToEnd();
    }, { signal });
    updateFollow();
    scrollToEnd();
    operation.addEventListener("toggle", scrollToEnd, { signal });
    window.addEventListener("pageshow", scrollToEnd, { signal });
    observer = new ResizeObserver(scrollToEnd);
    observer.observe(output);
    const url = operation.dataset.operationUrl;
    const checks = checksFor(renderedHost, new URL(url, location.href).searchParams.get("job"), concurrent ? 1 : 0);
    const refreshInventory = async () => {
      const { remaining } = checks;
      const result = "Operation " + operation.dataset.status;
      const current = document.querySelector("[data-inventory]");
      if (!current && !document.querySelector('[data-inventory-loading][aria-busy="true"]')) {
        setMessage(result + ".", "Inventory unavailable. Use Reconnect to retry.");
        return;
      }
      if (submittingHost || !current) {
        setMessage(result + ". Waiting to refresh inventory.");
        later(refreshInventory, 3000);
        return;
      }
      if (current.contains(document.activeElement) && document.activeElement.closest("form, .image-update-detail, .container-ports")) {
        setMessage(result + ". Inventory refresh paused while controls have focus.");
        later(refreshInventory, 3000);
        return;
      }
      if (remaining === 3) setMessage(result + ". Refreshing containers…");
      current.setAttribute("aria-busy", "true");
      try {
        const response = await fetch(current.dataset.inventoryUrl, { cache: "no-store" });
        if (loginRedirect(response)) return;
        if (!response.ok) throw new Error("Inventory unavailable");
        const next = new DOMParser().parseFromString(await response.text(), "text/html").querySelector("[data-inventory]");
        if (!next) throw new Error("Invalid inventory response");
        if (signal.aborted) return;
        if (submittingHost) { later(refreshInventory, 3000); return; }
        if (current.contains(document.activeElement) && document.activeElement.closest("form, .image-update-detail, .container-ports")) {
          later(refreshInventory, 3000);
          return;
        }
        const states = new Map([...current.querySelectorAll("details.stack-group")].map(group => [group.dataset.project, group.open]));
        initGroups(next, states);
        const actionKey = item => {
          const fields = item.closest("form").elements;
          return JSON.stringify([fields.id.value, fields.rollback_selection?.value]);
        };
        const expanded = new Set([...current.querySelectorAll(".secondary-actions[open]")].map(actionKey));
        for (const item of next.querySelectorAll(".secondary-actions")) item.open = expanded.has(actionKey(item));
        const imageKey = item => JSON.stringify([item.closest("section").id, item.dataset.imageUpdateKey]);
        const imageDetails = new Set([...current.querySelectorAll(".image-update-detail[open]")].map(imageKey));
        for (const item of next.querySelectorAll(".image-update-detail")) item.open = imageDetails.has(imageKey(item));
        const ports = new Set([...current.querySelectorAll(".container-ports[open]")].map(item => item.dataset.portsId));
        for (const item of next.querySelectorAll(".container-ports")) item.open = ports.has(item.dataset.portsId);
        const scopes = new Map([...current.querySelectorAll('select[name="scope"]')].map(select => [select.form.elements.id.value, select.value]));
        for (const select of next.querySelectorAll('select[name="scope"]')) {
          if ([...select.options].some(option => option.value === scopes.get(select.form.elements.id.value))) select.value = scopes.get(select.form.elements.id.value);
        }
        const focused = document.activeElement;
        const focusedStack = focused.closest("summary.stack-summary")?.parentElement.dataset.project;
        const focusedLink = current.contains(focused) && focused.href;
        const reset = restoreConfirmations(current, next);
        setBuildCommit("agent", next.dataset.agentCommit);
        setBuildCommit("ui", next.dataset.uiCommit);
        current.replaceWith(next);
        resolveTarget();
        const metric = document.querySelector(".metric-line");
        metric.textContent = next.dataset.containers + " containers · " + next.dataset.resources + " resources";
        updateControls();
        if (focusedStack !== undefined) {
          const summary = next.querySelector(`details.stack-group[data-project="${CSS.escape(focusedStack)}"] > summary`);
          if (summary) summary.focus({ preventScroll: true });
          else next.querySelector("#containers-title").focus();
        } else if (focused.id === "containers-title") {
          next.querySelector("#containers-title").focus({ preventScroll: true });
        }
        if (focusedLink) focusInventoryLink(focusedLink, { preventScroll: true });
        setMessage(result + ". Inventory refreshed.", reset ? "Targets changed or could not be verified. Review and confirm again." : "");
      } catch {
        if (signal.aborted) return;
        if (!submittingHost) setBuildCommit("agent", "unavailable");
        setMessage(result + ".", remaining > 1
          ? "Inventory temporarily unavailable. Retrying automatically."
          : "Inventory could not be refreshed. Reload to check current host state.");
      } finally {
        current.removeAttribute("aria-busy");
      }
      checks.remaining--;
      if (checks.remaining > 0) later(refreshInventory, 3000);
    };
    const reconnecting = "Reconnecting to agent. Retrying automatically; do not resubmit.";
    const expired = "Operation result unavailable or expired. Use Reconnect to check host state.";
    const poll = async () => {
      try {
        const response = await fetch(url, { cache: "no-store" });
        if (loginRedirect(response)) return;
        if (response.status === 410) {
          operation.dataset.status = "unavailable";
          badge.textContent = "unavailable";
          badge.className = "badge badge-unknown";
          updateFollow();
          updateControls();
          showStatus("", expired);
          return;
        }
        if (!response.ok) throw new Error("Operation unavailable");
        const job = await response.json();
        if (signal.aborted) return;
        if (!["running", "updating", "success", "failed"].includes(job.Status) || typeof job.Output !== "string") {
          throw new Error("Invalid operation response");
        }
        if (operation.dataset.reconnecting) {
          delete operation.dataset.reconnecting;
          showStatus("", "");
          updateControls();
        }
        if (pausedOutput.has(output)) {
          pausedOutput.set(output, job.Output);
        } else if (output.textContent !== job.Output) {
          output.textContent = job.Output;
          scrollToEnd();
        }
        if (operation.dataset.status !== job.Status) {
          badge.textContent = job.Status;
          badge.className = "badge badge-" + job.Status;
          operation.dataset.status = job.Status;
          updateFollow();
        }
        if (!activeJob(job.Status)) {
          await refreshInventory();
          return;
        }
        reportProgress(job.Output);
      } catch {
        if (signal.aborted) return;
        if (!submittingHost) setBuildCommit("agent", "unavailable");
        operation.dataset.reconnecting = "true";
        updateControls();
        showStatus("", reconnecting);
      }
      later(poll, 3000);
    };
    if (activeJob(operation.dataset.status)) {
      checks.remaining = 3;
      if (operation.dataset.reconnecting) showStatus("", reconnecting);
      else reportProgress(pausedOutput.get(output) ?? output.textContent);
      later(poll, 3000);
    } else if (operation.dataset.status === "unavailable") {
      showStatus("", expired);
    } else {
      if (checks.remaining) {
        setMessage("Operation " + operation.dataset.status + ". Checking container state…");
        later(refreshInventory, 3000);
      }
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
      validateOperationMarkup(section);
      placeholder.replaceWith(section);
      ready(section);
    } catch (error) {
      if (signal.aborted) return;
      const previous = placeholder.querySelector("[data-operation-url]");
      placeholder.setAttribute("aria-busy", "false");
      placeholder.textContent = "Section unavailable. Use Reconnect to retry.";
      if (previous) {
        placeholder.textContent = "Showing the last known operation. Use Reconnect to verify host status.";
        placeholder.after(previous);
        previous.hidden = false;
        initOperation();
      }
      showRequestError(error.message + ". Retry using Reconnect; no automatic resubmission.");
    }
    updateControls();
  };
  dispose.ready = Promise.all([
    loadSection(document.querySelector("[data-inventory-loading]"), "[data-inventory]", inventory => {
      initGroups(inventory, states);
      setBuildCommit("agent", inventory.dataset.agentCommit);
      setBuildCommit("ui", inventory.dataset.uiCommit);
      document.querySelector(".metric-line").textContent = inventory.dataset.containers + " containers · " + inventory.dataset.resources + " resources";
    }),
    loadSection(document.querySelector('[data-operation-loading][aria-busy="true"]'), "[data-operation-region]", () => initOperation(true)),
  ]).then(() => {
    if (!signal.aborted) resolveTarget();
  });
  return dispose;
}
disposePage = initPage();
updateControls();
if (document.querySelector("[data-loading]")) navigate(location.href, { replace: true });
