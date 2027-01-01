import { createRequire } from "node:module";
import { randomBytes } from "node:crypto";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import assert from "node:assert/strict";

// This test creates a real account and video. Use an isolated local stack.
function testOrigin(value) {
  if (!value) throw new Error("E2E_ORIGIN is required");
  const url = new URL(value);
  if (!["127.0.0.1", "localhost"].includes(url.hostname) ||
      !["http:", "https:"].includes(url.protocol) ||
      url.username || url.password || url.pathname !== "/" || url.search || url.hash) {
    throw new Error("E2E_ORIGIN must be a local HTTP(S) origin on 127.0.0.1 or localhost");
  }
  return url.origin;
}

const origin = testOrigin(process.env.E2E_ORIGIN);
const invite = process.env.INVITE?.trim();
if (!invite) throw new Error("INVITE is required");
delete process.env.INVITE;

// Resolve Playwright from the local development environment (or NODE_PATH).
// CI and ordinary production builds do not need a browser dependency.
const require = createRequire(import.meta.url);
let chromium;
try {
  ({ chromium } = require("playwright"));
} catch (error) {
  if (error.code !== "MODULE_NOT_FOUND") throw error;
  throw new Error("Install Playwright locally or expose it via NODE_PATH to run this test.");
}
const suffix = randomBytes(6).toString("hex");
const username = "owlet_" + suffix;
const password = randomBytes(24).toString("hex");
const title = "Browser smoke " + suffix;
const comment = "Browser comment " + suffix;
const fixture = fileURLToPath(new URL("../../backend/testdata/seed/clip-0.mp4", import.meta.url));
const direct = process.env.E2E_OBJECT_UPLOAD === "1";
const free = Buffer.alloc(5 * 1024 * 1024);
free.writeUInt32BE(free.length);
free.write("free", 4);
const source = direct ? Buffer.concat([readFileSync(fixture), free]) : readFileSync(fixture);
const browser = await chromium.launch({
  headless: true,
  executablePath: process.env.CHROMIUM_PATH || undefined,
});
const page = await browser.newPage({ viewport: { width: 1400, height: 980 }, serviceWorkers: "block" });
page.setDefaultTimeout(direct ? 60000 : 15000);
const calls = [];
const errors = [];
let step = "open account";
page.on("pageerror", error => errors.push(error.name));
page.on("response", response => {
  const path = new URL(response.url()).pathname;
  if (path.startsWith("/api/") || path.startsWith("/owlet-staging/")) calls.push([response.request().method(), path, response.status()]);
});
await page.route("**/*", route => new URL(route.request().url()).origin === origin ? route.continue() : route.abort());

async function submit(button, method, path) {
  const [response] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname === "/api/v1" + path && r.request().method() === method),
    button.click(),
  ]);
  if (!response.ok()) throw new Error("HTTP " + response.status() + " at " + path);
  return response;
}

try {
  await page.goto(origin + "/?view=account", { waitUntil: "domcontentloaded" });
  await page.locator(".swap-mode").click();
  step = "register";
  const signup = page.locator(".account-content form");
  await signup.locator("input[autocomplete=username]").fill(username);
  await signup.locator("input[type=password]").fill(password);
  await signup.getByPlaceholder("输入管理员提供的邀请码").fill(invite);
  const registration = await submit(signup.locator("button[type=submit]"), "POST", "/auth/register");
  const account = await registration.json();
  assert.ok(account.id > 0);
  await page.locator(".account-pill").filter({ hasText: username }).waitFor();
  console.log("PASS browser registration and authenticated session, user", account.id);

  step = "publish";
  await page.locator("header .button").first().click();
  await page.locator(".dropzone input").setInputFiles(direct
    ? { name: "two-parts.mp4", mimeType: "video/mp4", buffer: source }
    : fixture);
  if (direct) {
    await page.locator(".publish-fields input[type=file]").setInputFiles({
      name: "cover.png", mimeType: "image/png",
      buffer: Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=", "base64"),
    });
  }
  await page.getByPlaceholder("输入视频标题").fill(title);
  await page.locator(".publish-fields textarea").fill("Local smoke #owlet");
  // Let the real API commit, then hide the first response from the browser.
  // Only the retry reaches waitForResponse. Keep it on the normal network path.
  let dropped;
  if (process.env.E2E_DROP_PUBLISH_RESPONSE === "1") {
    await page.route(origin + "/api/v1/videos", async route => {
      const request = route.request();
      if (request.method() !== "POST" || dropped) return route.continue();
      const response = await route.fetch({ maxRedirects: 0 });
      if (response.status() !== 201) return route.fulfill({ response });
      dropped = { id: (await response.json()).id, body: request.postData(), key: request.headers()["idempotency-key"] };
      await route.abort("connectionreset");
    });
  }
  const publication = await submit(page.locator(".publish-layout button[type=submit]"), "POST", "/videos");
  const video = await publication.json();
  assert.ok(video.id > 0);
  if (process.env.E2E_DROP_PUBLISH_RESPONSE === "1") {
    assert.ok(dropped?.key);
    assert.equal(publication.status(), 200);
    assert.equal(publication.request().headers()["idempotency-key"], dropped.key);
    assert.equal(publication.request().postData(), dropped.body);
    assert.equal(video.id, dropped.id);
    assert.equal(calls.filter(([m, p]) => m === "POST" && p === (direct ? "/api/v1/s3/multipart" : "/api/v1/uploads")).length, 1);
    console.log("PASS dropped HTTP 201, replayed identical publish as HTTP 200, same video", video.id);
  } else {
    assert.equal(publication.status(), 201);
  }
  if (direct) {
    assert.equal(publication.request().postDataJSON().uploadBackend, "object");
    assert.equal(calls.filter(([m, p, s]) => m === "PUT" && p.startsWith("/owlet-staging/pending/") && s === 200).length, 2);
    assert.ok(video.coverUrl.startsWith("/media/covers/"));
    const cover = await page.request.get(origin + video.coverUrl, { maxRedirects: 1 });
    assert.equal(cover.status(), 200);
    assert.equal(cover.headers()["content-type"], "image/png");
  } else {
    assert.ok(calls.some(([m, p, s]) => m === "PUT" && p.endsWith("/chunks/0") && s === 200));
  }
  assert.ok(calls.some(([m, p, s]) => m === "POST" && p.endsWith("/complete") && s === 200));
  await page.waitForURL(origin + "/?view=watch&id=" + video.id);
  await page.getByRole("heading", { name: title }).waitFor();
  console.log("PASS chunk, complete, publish and watch navigation, video", video.id);

  step = "range";
  const player = page.locator(".player video");
  const media = new URL(await player.getAttribute("src"), origin);
  assert.equal(media.origin, origin);
  assert.ok(media.pathname.startsWith("/media/"));
  if (direct) {
    const head = await page.request.head(media.href, { maxRedirects: 1 });
    assert.equal(head.status(), 200);
    assert.equal(Number(head.headers()["content-length"]), source.length);
  }
  const range = await page.request.get(media.href, { headers: { Range: "bytes=0-63" }, maxRedirects: direct ? 1 : 0 });
  assert.equal(range.status(), 206);
  assert.equal(range.headers()["content-range"], "bytes 0-63/" + source.byteLength);
  assert.ok((await range.body()).equals(source.subarray(0, 64)));
  console.log("PASS browser media Range 206, verified content range and bytes");
  step = "decode H.264";
  await player.evaluate(async el => {
    el.muted = true;
    if (el.ended) el.currentTime = 0;
    await el.play();
  }, undefined, { timeout: 8000 });
  await page.waitForFunction(() => {
    const el = document.querySelector(".player video");
    return el && el.videoWidth > 0 && el.currentTime > 0 && !el.error;
  });
  console.log("PASS H.264 playback advances");

  step = "like";
  const actions = page.locator(".watch-actions");
  const like = actions.getByRole("button", { name: /点赞/ });
  const favorite = actions.getByRole("button", { name: /收藏/ });
  const endpoint = "/videos/" + video.id;
  const liked = await submit(like, "PUT", endpoint + "/like");
  assert.equal(liked.request().headers()["x-owlet-viewer"], String(account.id));
  assert.equal((await liked.json()).liked, true);
  await actions.locator("button[aria-pressed=true]").filter({ hasText: /1\s*点赞/ }).waitFor();
  step = "favorite";
  const favorited = await submit(favorite, "PUT", endpoint + "/favorite");
  assert.equal((await favorited.json()).favorited, true);
  await actions.locator("button[aria-pressed=true]").filter({ hasText: "已收藏" }).waitFor();

  step = "comment";
  await page.locator("#comment").fill(comment);
  const posted = await submit(page.locator(".comment-compose button[type=submit]"), "POST", endpoint + "/comments");
  assert.equal(posted.request().headers()["x-owlet-viewer"], String(account.id));
  assert.equal((await posted.json()).body, comment);
  await page.locator(".comment-list").getByText(comment, { exact: true }).waitFor();
  console.log("PASS like, favorite, comment and viewer guard header");

  step = "reload";
  await page.reload({ waitUntil: "domcontentloaded" });
  await actions.locator("button[aria-pressed=true]").filter({ hasText: /点赞/ }).waitFor();
  await actions.locator("button[aria-pressed=true]").filter({ hasText: "已收藏" }).waitFor();
  await page.locator(".comment-list").getByText(comment, { exact: true }).waitFor();
  assert.deepEqual(errors, []);
  console.log("PASS interactions persist after full reload, no page exceptions");
} catch (error) {
  let reason = String(error.message).split("\n")[0];
  for (const secret of [invite, password]) reason = reason.replaceAll(secret, "[redacted]");
  console.error("FAIL", step, reason, "recent requests", calls.slice(-16), "page errors", errors);
  process.exitCode = 1;
} finally {
  await browser.close();
}
