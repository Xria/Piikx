import assert from "node:assert/strict";

// Vite can place shared build metadata in an eagerly loaded dependency. Check
// the modules named by the served HTML, not an unrelated file in the image.
// Vite's relative base writes ./assets/ URLs that resolve through <base>; the
// image serves them at the root.
export async function checkWebSourceIdentity(html, revision, readScript) {
  const main = html.match(/<script\b[^>]*\bsrc="\.?(\/assets\/index-[A-Za-z0-9_-]+\.js)"/)?.[1];
  assert.ok(main, "Server must embed the Web UI");
  const preloads = [...html.matchAll(/<link\b[^>]*\brel="modulepreload"[^>]*\bhref="\.?(\/assets\/[A-Za-z0-9_-]+\.js)"/g)]
    .map(match => match[1]);
  const scripts = await Promise.all([...new Set([main, ...preloads])].map(asset => readScript(asset)));
  assert.ok(scripts.some(script => script.includes(revision)), "Web and Server must have the same source identity");
}
