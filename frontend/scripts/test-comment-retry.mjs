// Run by TestCommentRetryBrowser against the local Go server and static export.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";

const [origin, video] = process.argv.slice(2);
assert.equal(new URL(origin).hostname, "127.0.0.1");
const { chromium } = createRequire(import.meta.url)("playwright");
const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH || undefined });
try {
  const page = await browser.newPage();
  page.setDefaultTimeout(15000);
  await page.context().addCookies([
    { name: "owlet_access", value: readFileSync(0, "utf8"), url: origin, httpOnly: true },
  ]);
  await page.route("**/*", route =>
    new URL(route.request().url()).origin === origin ? route.continue() : route.abort());
  const path = origin + "/api/v1/videos/" + video + "/comments";
  const isPost = request => request.url() === path && request.method() === "POST";
  const keys = [];
  page.on("request", request => {
    if (isPost(request)) keys.push(request.headers()["idempotency-key"]);
  });
  await page.goto(origin + "/?view=watch&id=" + video, { waitUntil: "domcontentloaded" });
  await page.locator(".account-pill").waitFor();
  await page.getByText("暂无评论", { exact: true }).waitFor();
  const input = page.locator("#comment");
  const submit = page.locator(".comment-compose button");
  const send = async () => {
    const [response] = await Promise.all([
      page.waitForResponse(r => isPost(r.request())), submit.click(),
    ]);
    assert.equal(response.status(), 201);
    return response.json();
  };
  const expectCount = async count => {
    await page.locator(".watch-side .panel-title span").filter({ hasText: String(count) }).waitFor();
    assert.equal(await page.locator(".comment").count(), count);
    assert.equal(await input.inputValue(), "");
  };

  // Commit through Gin and MySQL, then drop the response before the page sees it.
  let committed;
  await page.route(path, async route => {
    committed = await route.fetch();
    await route.abort();
  }, { times: 1 });
  await input.fill("retry me");
  await Promise.all([page.waitForEvent("requestfailed", isPost), submit.click()]);
  assert.equal(committed.status(), 201);
  assert.equal(await input.inputValue(), "retry me");
  const replay = await send();
  assert.ok(keys[0]);
  assert.equal(keys[1], keys[0]);
  assert.equal(replay.id, (await committed.json()).id);
  await expectCount(1);

  // An intentional second submission of the same text gets a new key.
  await input.fill("retry me");
  assert.notEqual((await send()).id, replay.id);
  assert.notEqual(keys[2], keys[0]);
  await expectCount(2);

  await page.route(path, route => route.abort(), { times: 1 });
  await input.fill("discarded");
  await Promise.all([page.waitForEvent("requestfailed", isPost), submit.click()]);
  await input.fill("edited");
  assert.equal((await send()).body, "edited");
  assert.notEqual(keys[4], keys[3]);
  await expectCount(3);
  await page.reload({ waitUntil: "domcontentloaded" });
  await page.locator(".comment").nth(2).waitFor();
  await expectCount(3);
} finally {
  await browser.close();
}
