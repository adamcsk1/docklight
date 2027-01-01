const prefix = "docklight:" + self.registration.scope + ":";
const cacheName = prefix + "__ASSET_VERSION__";
const assets = ["app.css?v=__ASSET_VERSION__", "app.js?v=__ASSET_VERSION__", "pwa.js?v=__ASSET_VERSION__", "logo.ico", "icon-192.png", "icon-512.png", "offline.html"]
  .map(name => new URL("static/" + name, self.registration.scope).href);
const offlineURL = new URL("static/offline.html", self.registration.scope).href;

self.addEventListener("install", event => {
  event.waitUntil(caches.open(cacheName).then(cache => cache.addAll(assets)));
});
self.addEventListener("activate", event => {
  event.waitUntil((async () => {
    for (const key of await caches.keys()) {
      if (key.startsWith(prefix) && key !== cacheName) await caches.delete(key);
    }
    await self.clients.claim();
  })());
});
self.addEventListener("fetch", event => {
  const request = event.request;
  // Authenticated HTML, inventory, logs and mutations never enter a cache.
  if (request.method !== "GET") return;
  if (assets.includes(request.url)) {
    event.respondWith(caches.open(cacheName).then(async cache => (await cache.match(request)) || fetch(request)));
  } else if (request.mode === "navigate") {
    event.respondWith(fetch(request).catch(async () => {
      const cache = await caches.open(cacheName);
      return (await cache.match(offlineURL)) || Response.error();
    }));
  }
});
