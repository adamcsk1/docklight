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
const setText = (node, text) => {
  if (node.textContent !== text) node.textContent = text;
};
const showStatus = text => setText(document.querySelector("[data-ui-status]"), text);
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
  return JSON.stringify([host.value, kind.value, id.value, operation.value, scope, group?.dataset.project,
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
const uncertainHosts = new Set();
const disabledControls = new Set();
// A failed navigation rebinds the same log. A replacement log must start fresh.
const pausedOutput = new WeakMap();
const dashboardPath = document.querySelector(".host-form")?.getAttribute("action");
let renderedHost = document.querySelector(".host-form select")?.value;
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
  if (!button.hasAttribute("data-compose")) return false;
  const scope = button.form.elements.scope?.value;
  return !scope || (button.dataset.compose === "stack" && scope !== "stack");
};
const mutationsLocked = () => submittingHost || navigating || uncertainHosts.has(renderedHost) ||
  document.querySelector("[data-operation-loading], [data-inventory-loading]");
const updateControls = () => {
  for (const control of disabledControls) {
    control.disabled = false;
    control.removeAttribute("aria-disabled");
  }
  disabledControls.clear();
  const frozen = submittingHost || uncertainHosts.has(renderedHost);
  const locked = mutationsLocked();
  for (const control of document.querySelectorAll(':is(.container-actions, .cleanup-actions) :is(button, select, input[type="checkbox"]):enabled')) {
    const button = control.matches("button");
    const disable = button ? locked || incompatibleScope(control) : frozen;
    if (!disable) continue;
    disabledControls.add(control);
    // Disabling the focused submitter sends focus to body. The submit guard also blocks repeats.
    if (button && control === document.activeElement) control.setAttribute("aria-disabled", "true");
    else control.disabled = true;
  }
};
const parsePage = text => new DOMParser().parseFromString(text, "text/html");
const loginRedirect = response => {
  if (response.status === 401 && response.headers.has("Location")) {
    window.location.replace(response.headers.get("Location") + "?expired=1");
    return true;
  }
  if (response.redirected && new URL(response.url).pathname.endsWith("/login")) {
    window.location.replace(response.url);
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

async function navigate(destination, { replace = false, restore = false, refresh = false, position, acceptedHost } = {}) {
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
        "X-Docklight-Page": "1", "X-Docklight-Fetch": "1", "X-Docklight-Build-Details": "1",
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
    const restoreMaintenance = refresh ? preserveMaintenance(next) : null;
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
    if (pendingHost !== renderedHost && !unavailable) uncertainHosts.delete(renderedHost);
    if (acceptedHost && main.querySelector("[data-operation-loading]")) showAccepted(acceptedHost, destination);
  } catch (error) {
    if (controller.signal.aborted) return;
    navigating = false;
    const select = document.querySelector(".host-form select");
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
      showStatus("Selection changed. Confirm the new selection before proceeding.");
    }
  }
});
document.addEventListener("click", event => {
  if (event.target.closest("[data-retry]")) { navigate(location.href, { replace: true }); return; }
  const link = event.target.closest("a[href]");
  if (!link || event.defaultPrevented || event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey || link.target || link.hasAttribute("download") || link.hasAttribute("data-operation-toggle")) return;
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
    navigate(destination.href);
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
  uncertainHosts.add(host);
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
    if (navigation === startedOn && document.activeElement === caller) {
      submittingHost = null;
      showSubmission(host, "Operation accepted.");
      return navigate(destination.href, { acceptedHost: host });
    }
    reportOutcome(() => showAccepted(host, destination.href));
  } catch (error) {
    if (!rejected) uncertainHosts.add(host);
    const samePage = navigation === startedOn;
    const message = (samePage ? "" : "Request on " + host + ": ") + error.message + (rejected ? "" : " Check host state before retrying; no automatic resubmission.");
    reportOutcome(() => showRequestError(message, samePage && document.activeElement === caller, host));
  } finally {
    submittingHost = null;
    form.removeAttribute("aria-busy");
    updateControls();
  }
});

function initPage(states) {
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
    const response = await window.fetch(url, { ...options, headers: { ...options.headers, "X-Docklight-Fetch": "1" }, signal });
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
  initGroups(document, states, signal);
  const uiStatus = document.querySelector("[data-ui-status]");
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
        for (const selector of ['p[role="status"]', "[data-maintenance-verification]", "[data-maintenance-error]", "[data-image-check-status]"]) {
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
    const submission = document.querySelector("[data-submission-status]");
    // Failed navigation rebinds this panel after polling has changed its visible text.
    const firstBinding = !message.hasAttribute("data-running-message");
    if (firstBinding) {
      message.dataset.runningMessage = operation.dataset.status === "running"
        ? message.textContent.trim()
        : "Operation running. Output updates every three seconds; inventory refreshes when finished.";
    }
    const setMessage = text => {
      if (signal.aborted) return;
      setText(message, text);
      if (submission.dataset.host === renderedHost && (uncertainHosts.has(renderedHost) || operation.hasAttribute("data-superseded"))) return;
      showStatus(text);
    };
    const follow = operation.querySelector("[data-follow] input");
    follow.parentElement.hidden = false;
    operation.querySelector("#follow-hint").hidden = false;
    let followedTop = output.scrollTop;
    const scrollToEnd = () => window.requestAnimationFrame(() => {
      if (signal.aborted || !follow.checked || operation.hidden) return;
      output.scrollTop = output.scrollHeight;
      followedTop = output.scrollTop;
    });
    output.addEventListener("scroll", () => {
      // A resize can move the bottom before the last automatic scroll event arrives.
      if (output.scrollTop < followedTop && output.scrollHeight - output.clientHeight - output.scrollTop > 2) follow.checked = false;
    }, { signal });
    const followOutput = () => {
      if (!follow.checked) return;
      if (pausedOutput.has(output)) {
        setText(output, pausedOutput.get(output));
        pausedOutput.delete(output);
      }
      scrollToEnd();
    };
    follow.addEventListener("change", followOutput, { signal });
    followOutput();
    window.addEventListener("pageshow", scrollToEnd, { signal });
    observer = new ResizeObserver(scrollToEnd);
    observer.observe(output);
    const reopen = document.querySelector("[data-operation-reopen]");
    const acknowledgement = operation.querySelector("[data-operation-acknowledge]");
    const acknowledgementError = operation.querySelector("#acknowledgement-error");
    acknowledgement.addEventListener("submit", async event => {
      event.preventDefault();
      const button = acknowledgement.querySelector("button");
      if (button.hasAttribute("aria-disabled")) return;
      button.setAttribute("aria-disabled", "true");
      try {
        const response = await fetch(acknowledgement.action, { method: "POST", headers: { Accept: "application/json" }, body: new URLSearchParams(new FormData(acknowledgement)) });
        if (loginRedirect(response)) return;
        if (response.status !== 204) throw new Error("Acknowledgement failed");
        if (signal.aborted) return;
        setText(acknowledgementError, "");
        const moveFocus = operation.contains(document.activeElement);
        operation.hidden = true;
        reopen.hidden = false;
        const destination = new URL(reopen.querySelector("a").href);
        destination.searchParams.set("output", "hidden");
        window.history.replaceState(null, "", destination);
        lastPageURL = location.href;
        if (moveFocus) reopen.querySelector("a").focus();
      } catch {
        if (signal.aborted) return;
        setText(acknowledgementError, "Cannot confirm output acknowledgement. Output remains visible; try again.");
      } finally {
        button.removeAttribute("aria-disabled");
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
        acknowledgement.querySelector("button").focus();
        scrollToEnd();
      }, { signal });
    }
    const refreshInventory = async (remaining = 3) => {
      const result = "Operation " + operation.dataset.status;
      const current = document.querySelector("[data-inventory]");
      if (!current && !document.querySelector('[data-inventory-loading][aria-busy="true"]')) {
        setMessage(result + ". Inventory unavailable. Use Reconnect to retry.");
        return;
      }
      if (submittingHost || !current) {
        setMessage(result + ". Waiting to refresh inventory.");
        later(() => refreshInventory(remaining), 3000);
        return;
      }
      if (current.contains(document.activeElement) && document.activeElement.closest("form, .image-update-detail")) {
        setMessage(result + ". Inventory refresh paused while controls have focus.");
        later(() => refreshInventory(remaining), 3000);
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
        if (submittingHost) { later(() => refreshInventory(remaining), 3000); return; }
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
        const focused = document.activeElement;
        const focusedStack = focused.closest("summary.stack-summary")?.parentElement.dataset.project;
        const focusedLink = current.contains(focused) && focused.getAttribute("href");
        const reset = restoreConfirmations(current, next);
        setBuildCommit("agent", next.dataset.agentCommit);
        setBuildCommit("ui", next.dataset.uiCommit);
        current.replaceWith(next);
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
        if (focusedLink) [...next.querySelectorAll("nav a")].find(link => link.getAttribute("href") === focusedLink)?.focus({ preventScroll: true });
        setMessage(result + ". Inventory refreshed." + (reset ? " Targets changed or could not be verified. Review and confirm again." : ""));
      } catch {
        if (signal.aborted) return;
        if (!submittingHost) setBuildCommit("agent", "unavailable");
        setMessage(remaining > 1
          ? result + "; inventory temporarily unavailable. Retrying automatically."
          : result + "; inventory could not be refreshed. Reload to check current host state.");
      } finally {
        current.removeAttribute("aria-busy");
      }
      if (remaining > 1) later(() => refreshInventory(remaining - 1), 3000);
    };
    const poll = async () => {
      try {
        const response = await fetch(operation.dataset.operationUrl, { cache: "no-store" });
        if (loginRedirect(response)) return;
        if (!response.ok) throw new Error("Operation unavailable");
        const job = await response.json();
        if (signal.aborted) return;
        if (!["running", "updating", "success", "failed"].includes(job.Status) || typeof job.Output !== "string") {
          throw new Error("Invalid operation response");
        }
        if (!follow.checked) {
          pausedOutput.set(output, job.Output);
        } else if (output.textContent !== job.Output) {
          output.textContent = job.Output;
          scrollToEnd();
        }
        if (operation.dataset.status !== job.Status) {
          badge.textContent = job.Status;
          badge.className = "badge badge-" + job.Status;
          operation.dataset.status = job.Status;
        }
        if (!activeJob(job.Status)) {
          await refreshInventory();
          return;
        }
        setMessage(job.Status === "updating"
          ? "Management update running. Reconnecting automatically if the agent briefly disconnects."
          : message.dataset.runningMessage + (job.Output.trim() ? "" : " Waiting for output."));
      } catch {
        if (signal.aborted) return;
        if (!submittingHost) setBuildCommit("agent", "unavailable");
        setMessage("Reconnecting to agent. Retrying automatically; do not resubmit.");
      }
      later(poll, 3000);
    };
    if (activeJob(operation.dataset.status)) {
      if (firstBinding) setMessage(message.textContent.trim() + (output.textContent.trim() ? "" : " Waiting for output."));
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
updateControls();
if (document.querySelector("[data-loading]")) navigate(location.href, { replace: true });
