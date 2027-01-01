const scope = new URL("../", document.currentScript.src);
// The login page is the common destination for logout and session expiry.
if (document.body.classList.contains("login-body")) {
  try {
    sessionStorage.removeItem("docklight:accordion:" + scope.pathname);
  } catch {
    // Browser storage can be disabled.
  }
}
if (window.isSecureContext && "serviceWorker" in navigator) {
  // Do not force activation or reload while an administrator may be submitting work.
  navigator.serviceWorker.register(new URL("sw.js", scope), { scope: scope.pathname, updateViaCache: "none" })
    .catch(() => { /* Installation is optional; the online application still works. */ });
}
