const CACHE_NAME = 'folder-sync-web-v3';
const APP_ROOT = new URL('./', self.registration.scope);
const APP_SHELL = ['./', './index.html', './classic.html', './manifest.webmanifest', './icon.svg', './favicon.ico']
  .map(path => new URL(path, APP_ROOT).href);

self.addEventListener('install', event => {
  event.waitUntil(
    caches.open(CACHE_NAME)
      .then(cache => cache.addAll(APP_SHELL))
      .then(() => self.skipWaiting())
  );
});

self.addEventListener('activate', event => {
  event.waitUntil(
    caches.keys()
      .then(names => Promise.all(
        names.filter(name => name.startsWith('folder-sync-') && name !== CACHE_NAME)
          .map(name => caches.delete(name))
      ))
      .then(() => self.clients.claim())
  );
});

self.addEventListener('fetch', event => {
  const request = event.request;
  const url = new URL(request.url);
  if (request.method !== 'GET' || url.origin !== self.location.origin) return;

  if (request.mode === 'navigate') {
    event.respondWith(
      fetch(request).catch(() => caches.match(request)
        .then(cached => cached || caches.match(new URL('./index.html', APP_ROOT))))
    );
    return;
  }

  if (APP_SHELL.includes(request.url)) {
    event.respondWith(caches.match(request).then(cached => cached || fetch(request)));
  }
});
