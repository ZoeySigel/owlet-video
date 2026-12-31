// The Go browser test starts the local server and supplies a fresh test account.
import assert from "node:assert/strict";
import { createRequire } from "node:module";

const url = new URL(process.argv[2]);
assert.equal(url.hostname, "127.0.0.1");
const { chromium } = createRequire(import.meta.url)("playwright");
const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH || undefined });
try {
  const page = await browser.newPage({ viewport: { width: 1280, height: 920 } });
  page.setDefaultTimeout(15000);
  const errors = [];
  page.on("pageerror", e => errors.push(e.name));
  await page.route("**/*", route =>
    new URL(route.request().url()).origin === url.origin ? route.continue() : route.abort());
  await page.goto(url.href, { waitUntil: "domcontentloaded" });

  const bubbles = page.locator(".bubble");
  const older = page.locator(".thread-older");
  const list = page.locator(".thread-list");
  const note = i => "note " + String(i).padStart(3, "0");
  const bodies = () => bubbles.evaluateAll(nodes => nodes.map(n => n.firstChild.textContent));
  const waitForCount = count => page.waitForFunction(
    n => document.querySelectorAll(".bubble").length === n, count);
  await waitForCount(50);
  assert.deepEqual(await bodies(), Array.from({ length: 50 }, (_, i) => note(51 + i)));
  assert.ok(await list.evaluate(el => el.scrollHeight - el.scrollTop - el.clientHeight < 2));

  const query = /\/history\?before=/;
  await page.route(query, route => route.fulfill({ status: 503 }), { times: 1 });
  await older.click();
  await page.getByText("加载失败，点击重试").waitFor();
  assert.equal(await bubbles.count(), 50);
  const top = () => bubbles.filter({ hasText: note(51) }).evaluate(el => el.getBoundingClientRect().top);
  const before = await top();
  await older.click();
  await waitForCount(100);
  assert.ok(Math.abs(await top() - before) < 2, "reading position moved");

  // Delay the final history response until after a concurrent send completes.
  let release;
  const gate = new Promise(resolve => { release = resolve; });
  await page.route(query, async route => {
    await gate;
    await route.continue();
  }, { times: 1 });
  await Promise.all([page.waitForRequest(query), older.click()]);
  assert.ok(await older.isDisabled());
  await page.locator("#message").fill("sent while paging");
  await page.locator(".message-thread button[type=submit]").click();
  await waitForCount(101);
  release();
  await waitForCount(102);
  assert.deepEqual(await bodies(), [...Array.from({ length: 101 }, (_, i) => note(i)), "sent while paging"]);
  assert.equal(await older.count(), 0);

  await page.reload({ waitUntil: "domcontentloaded" });
  await waitForCount(50);
  const cancelled = page.waitForEvent("requestfailed", r => query.test(r.url()));
  await page.route(query, () => {}, { times: 1 });
  await Promise.all([page.waitForRequest(query), older.click()]);
  await page.locator(".contact-list button").filter({ hasText: "neighbor" }).click();
  await cancelled;
  await waitForCount(1);
  assert.deepEqual(await bodies(), ["separate thread"]);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(url.href, { waitUntil: "domcontentloaded" });
  await waitForCount(50);
  await older.click();
  await waitForCount(100);
  assert.equal((await bodies()).at(-1), "sent while paging");
  await page.getByRole("button", { name: "返回联系人" }).click();
  await page.locator(".contact-list button").filter({ hasText: "neighbor" }).waitFor();
  assert.deepEqual(errors, []);
} finally {
  await browser.close();
}
