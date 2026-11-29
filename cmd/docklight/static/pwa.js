if (window.isSecureContext && "serviceWorker" in navigator) {
  const scope = new URL("../", document.currentScript.src);
  // Do not force activation or reload while an administrator may be submitting work.
  navigator.serviceWorker.register(new URL("sw.js", scope), { scope: scope.pathname, updateViaCache: "none" })
    .catch(() => { /* Installation is optional; the online application still works. */ });
}
