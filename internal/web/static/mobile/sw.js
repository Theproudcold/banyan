'use strict';
const cacheName='banyan-mobile-shell-1';
const assets=['./','./app.css','./app.js','./manifest.webmanifest','./icon.png','./mark.svg'];
const staticURLs=new Set(assets.map(name=>new URL(name,self.registration.scope).href));
self.addEventListener('install',event=>event.waitUntil((async()=>{
  const cache=await caches.open(cacheName);
  await cache.addAll(assets);
  await self.skipWaiting();
})()));
self.addEventListener('activate',event=>event.waitUntil((async()=>{
  for (const key of await caches.keys()) {
    if (key.startsWith('banyan-mobile-shell-') && key!==cacheName) await caches.delete(key);
  }
  await self.clients.claim();
})()));
self.addEventListener('fetch',event=>{
  const req=event.request;
  // Never intercept API, event stream, invite redemption or mutating calls.
  if(req.method!=='GET' || !staticURLs.has(req.url)) return;
  event.respondWith((async()=>{
    const cache=await caches.open(cacheName);
    try {
      const response=await fetch(req);
      if(response.ok) await cache.put(req,response.clone());
      return response;
    } catch {return (await cache.match(req)) || Response.error();}
  })());
});
