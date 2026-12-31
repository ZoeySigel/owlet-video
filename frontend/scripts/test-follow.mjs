// Invoked by TestFollowBrowser with an isolated local account pair.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";

const [origin, author, viewer] = process.argv.slice(2);
assert.equal(new URL(origin).hostname, "127.0.0.1");
const [first, second] = JSON.parse(readFileSync(0, "utf8"));
const { chromium } = createRequire(import.meta.url)("playwright");
const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH || undefined });
try {
  const page = await browser.newPage({ viewport: { width: 1280, height: 900 } });
  page.setDefaultTimeout(15000);
  const errors = [];
  page.on("pageerror", e => errors.push(e.name));
  await page.route("**/*", route =>
    new URL(route.request().url()).origin === origin ? route.continue() : route.abort());
  const profile = origin + "/?view=profile&id=" + author;
  const path = origin + "/api/v1/users/" + author + "/follow";
  const signIn = value => page.context().addCookies([{ name: "owlet_access", value, url: origin, httpOnly: true }]);
  const button = name => page.locator(".profile-buttons, .author-block").getByRole("button", { name, exact: true });
  const expectCount = count => page.locator(".profile-stats button").filter({ hasText: count + "粉丝" }).waitFor();
  const open = url => page.goto(url, { waitUntil: "domcontentloaded" });
  const click = async (name, method, status = 200) => {
    await button(name).waitFor();
    const [response] = await Promise.all([
      page.waitForResponse(r => r.url() === path && r.request().method() === method),
      button(name).click(),
    ]);
    assert.equal(response.status(), status);
  };

  await signIn(first);
  // A failed read offers a read-only retry, never an assumed follow action.
  await page.route(path, route => route.fulfill({ status: 503 }), { times: 1 });
  await open(profile);
  await click("重试关注状态", "GET");
  await page.locator(".profile-stats button").filter({ hasText: "粉丝" }).click();
  await click("关注", "PUT");
  await expectCount(1);
  await page.locator(".relation-list button").waitFor();
  await page.reload({ waitUntil: "domcontentloaded" });
  await page.locator(".account-pill").waitFor();
  await expectCount(1);
  await button("取消关注").waitFor();
  await page.locator(".video-card").first().click();
  await click("取消关注", "DELETE");
  await button("关注").waitFor();
  await page.locator(".author-row").click();
  await expectCount(0);

  // An older tab must not act on the replacement session's behalf.
  await button("关注").waitFor();
  await signIn(second);
  await click("关注", "PUT", 409);
  await page.getByText("登录账号已切换，请刷新页面后再操作。").waitFor();
  await page.reload({ waitUntil: "domcontentloaded" });
  await page.locator(".account-pill").waitFor();
  await expectCount(0);
  await click("关注", "PUT");
  await expectCount(1);
  await signIn(first);
  await page.reload({ waitUntil: "domcontentloaded" });
  await page.locator(".account-pill").waitFor();
  await button("关注").waitFor();
  await expectCount(1);

  // Simulate losing the response after MySQL commits. Read back the result
  // instead of blindly sending another write or displaying a stale toggle.
  let committed = false;
  await page.route(path, async route => {
    const res = await route.fetch();
    committed = route.request().method() === "PUT" && res.status() === 200;
    await route.abort();
  }, { times: 1 });
  await button("关注").click();
  await expectCount(2);
  await button("取消关注").waitFor();
  assert.ok(committed);
  await click("取消关注", "DELETE");
  await expectCount(1);

  await open(origin + "/?view=profile&id=" + viewer);
  await button("编辑资料").waitFor();
  assert.equal(await button("关注").count(), 0);
  await page.context().clearCookies();
  await open(profile);
  await button("关注").click();
  await page.locator(".account-content").waitFor();
  assert.deepEqual(errors, []);
} finally {
  await browser.close();
}
