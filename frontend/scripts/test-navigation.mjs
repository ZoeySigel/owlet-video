import { test, afterEach } from "node:test";
import assert from "node:assert/strict";
import { compile } from "./test-modules.mjs";

const load = compile("api", "navigation");
const { api, bindViewer, cachedPublic, clearPublicCache, readResource, rememberVideo } = load("api");
const { parseRoute } = load("navigation");
const originalFetch = globalThis.fetch;
const originalNow = Date.now;
const response = value => ({ ok: true, status: 200, json: async () => value });
afterEach(() => { bindViewer(); globalThis.fetch = originalFetch; Date.now = originalNow; clearPublicCache(); });

test("concurrent public reads and immediate revisits require one request", async () => {
  let requests = 0, release;
  globalThis.fetch = () => { requests++; return new Promise(resolve => release = resolve); };
  const one = readResource("/videos?sort=latest"), two = readResource("/videos?sort=latest");
  assert.equal(requests, 1);
  release(response({ items: [{ id: 1 }] }));
  await Promise.all([one, two]);
  assert.deepEqual(await readResource("/videos?sort=latest"), { items: [{ id: 1 }] });
  assert.equal(requests, 1);
});
test("public cache expires and explicit reload bypasses it", async () => {
  let now = 10000, requests = 0;
  Date.now = () => now;
  globalThis.fetch = async () => response({ id: ++requests });
  await readResource("/videos/1");
  now += 15001;
  assert.equal(cachedPublic("/videos/1"), null);
  await readResource("/videos/1");
  await readResource("/videos/1", true);
  assert.equal(requests, 3);
});
test("private resources and following feed are never cached", async () => {
  let requests = 0;
  globalThis.fetch = async () => { requests++; return response({}); };
  for (const path of ["/messages", "/notifications", "/auth/me", "/videos/1/like", "/videos?sort=following", "/me/likes", "/videos?sort=recommend", "/videos/1/favorite"]) {
    await readResource(path); await readResource(path);
    assert.equal(cachedPublic(path), null);
  }
  assert.equal(requests, 16);
});
test("follow status is private and pinned to the current viewer on every read", async () => {
  const path = "/users/71/follow";
  const viewers = [];
  globalThis.fetch = async (url, init) => {
    assert.equal(url, "/api/v1" + path);
    assert.equal(init.credentials, "same-origin");
    const viewer = init.headers.get("X-Owlet-Viewer");
    viewers.push(viewer);
    return response({ following: viewer === "42" });
  };
  for (const id of [42, 43, 42]) {
    bindViewer(id);
    assert.deepEqual(await readResource(path), { following: id === 42 });
    assert.equal(cachedPublic(path), null);
  }
  assert.deepEqual(viewers, ["42", "43", "42"]);
});
test("mutations invalidate cached content and fence older in-flight reads", async () => {
  let release;
  globalThis.fetch = (path, options) => options.method === "PUT"
    ? Promise.resolve(response({ liked: true }))
    : new Promise(resolve => release = resolve);
  rememberVideo({ id: 1, title: "before" });
  const old = readResource("/videos/2");
  await api("/videos/1/like", { method: "PUT" });
  assert.equal(cachedPublic("/videos/1"), null);
  release(response({ id: 2 }));
  await old;
  assert.equal(cachedPublic("/videos/2"), null);
});
test("list video data opens detail without another metadata round trip", async () => {
  globalThis.fetch = async () => { throw new Error("unexpected network request"); };
  const video = { id: 7, title: "existing list data", playUrl: "/media/test.mp4" };
  rememberVideo(video);
  assert.deepEqual(await readResource("/videos/7"), video);
});
test("failed reads are retryable and the cache has a fixed entry bound", async () => {
  globalThis.fetch = async () => { throw new Error("offline"); };
  await assert.rejects(readResource("/videos/1"), /offline/);
  globalThis.fetch = async () => response({ id: 1 });
  await readResource("/videos/1");
  for (let id = 2; id <= 65; id++) rememberVideo({ id });
  assert.equal(cachedPublic("/videos/1"), null);
  assert.deepEqual(cachedPublic("/videos/65"), { id: 65 });
});

test("shared video and conversation links accept only numeric path segments", () => {
  assert.equal(parseRoute("?view=watch&id=42").id, "42");
  assert.equal(parseRoute("?view=messages&peer=71").peer, "71");
  assert.equal(parseRoute("?view=home&sort=following").sort, "following");
  assert.equal(parseRoute("?view=constructor&sort=obsolete").view, "home");
  for (const invalid of ["0", "-1", "1.2", "1%2Flike", "..%2Fmessages", "1%3Fsort=hot"]) {
    assert.equal(parseRoute("?view=watch&id=" + invalid).id, undefined);
    assert.equal(parseRoute("?view=messages&peer=" + invalid).peer, undefined);
  }
});

test("fresh reload only replaces its own request and ignores late stale data", async () => {
  const pending = [];
  globalThis.fetch = () => new Promise(resolve => pending.push(resolve));
  rememberVideo({ id: 2 });
  const first = readResource("/videos/1");
  const second = readResource("/videos/1", true);
  pending[1](response({ title: "fresh" }));
  await second;
  pending[0](response({ title: "stale" }));
  await first;
  assert.deepEqual(cachedPublic("/videos/1"), { title: "fresh" });
  assert.deepEqual(cachedPublic("/videos/2"), { id: 2 });
});

test("playback telemetry does not evict the public feed", async () => {
  let reads = 0;
  globalThis.fetch = async (_, init) => {
    if (!init.method) reads++;
    return response({ items: [] });
  };
  await readResource("/videos?sort=latest");
  await api("/video-view-events", { method: "POST" });
  await api("/playback-qos-reports", { method: "POST" });
  await readResource("/videos?sort=latest");
  assert.equal(reads, 1);
});

const expired = { ok: false, status: 401, json: async () => ({ error: "invalid_session" }) };
test("bootstrap and late 401s reuse a single cookie rotation", async () => {
  let refreshes = 0, release;
  const seen = new Set();
  globalThis.fetch = async path => {
    if (path.endsWith("/auth/refresh")) {
      refreshes++;
      return response({});
    }
    if (seen.has(path)) return response({ ok: true });
    seen.add(path);
    if (path.endsWith("/messages")) return new Promise(resolve => release = resolve);
    return expired;
  };
  const late = api("/messages");
  await Promise.all([api("/auth/me"), api("/notifications/unread")]);
  release(expired);
  assert.deepEqual(await late, { ok: true });
  assert.equal(refreshes, 1);
});

test("a private request cancelled before a 401 cannot trigger refresh", async () => {
  const controller = new AbortController();
  let requests = 0;
  globalThis.fetch = async () => {
    requests++;
    controller.abort();
    return expired;
  };
  await assert.rejects(readResource("/messages", false, controller.signal), { name: "AbortError" });
  assert.equal(requests, 1);
});

test("unmounting a public reader does not cancel another reader", async () => {
  const controller = new AbortController();
  let release;
  globalThis.fetch = (_, init) => {
    assert.equal(init.signal, undefined);
    return new Promise(resolve => release = resolve);
  };
  const one = readResource("/videos/4", false, controller.signal);
  const two = readResource("/videos/4");
  controller.abort();
  release(response({ id: 4 }));
  assert.equal(one, two);
  assert.deepEqual(await two, { id: 4 });
});

test("a late private mutation cannot retry with a different login", async () => {
  let release;
  const paths = [];
  globalThis.fetch = path => {
    paths.push(path);
    return path.endsWith("/auth/login") ? Promise.resolve(response({ id: 2 })) : new Promise(resolve => release = resolve);
  };
  const old = api("/messages/7", { method: "POST", body: "{}" });
  await api("/auth/login", { method: "POST" });
  release(expired);
  await assert.rejects(old, /invalid_session/);
  assert.deepEqual(paths, ["/api/v1/messages/7", "/api/v1/auth/login"]);
});

test("login waits for rotation and blocks replay during the account switch", async () => {
  const paths = [];
  let finish;
  globalThis.fetch = async path => {
    paths.push(path);
    if (path.endsWith("/auth/refresh")) return new Promise(resolve => finish = resolve);
    return path.endsWith("/auth/login") ? response({ id: 2 }) : expired;
  };
  const old = assert.rejects(api("/messages/7"), /invalid_session/);
  await new Promise(resolve => setImmediate(resolve));
  const login = api("/auth/login", { method: "POST" });
  assert.equal(paths.length, 2);
  finish(response({}));
  await Promise.all([login, old]);
  assert.deepEqual(paths, ["/api/v1/messages/7", "/api/v1/auth/refresh", "/api/v1/auth/login"]);
});

test("private reads and comment writes stay bound to the viewer even after cookie rotation", async () => {
  const viewers = [];
  bindViewer(9);
  globalThis.fetch = async (path, init) => {
    if (path.endsWith("/auth/refresh")) return response({});
    viewers.push(init.headers.get("X-Owlet-Viewer"));
    if (init.method !== "POST") return response([]);
    if (viewers.length === 3) return expired;
    return { ok: false, status: 409, json: async () => ({ error: "viewer_changed" }) };
  };
  await readResource("/messages/7");
  await readResource("/videos/2/comments");
  await assert.rejects(api("/videos/2/comments", { method: "POST", body: "{}" }), /viewer_changed/);
  assert.deepEqual(viewers, ["9", null, "9", "9"]);
});

test("a late successful private read from the previous viewer cannot update state", async () => {
  let release;
  bindViewer(12);
  globalThis.fetch = () => new Promise(resolve => release = resolve);
  const old = readResource("/notifications");
  bindViewer(15);
  release(response([{ id: 11 }]));
  await assert.rejects(old, /invalid_session/);
});

test("public GETs omit revoked cookies and never initiate a refresh", async () => {
  bindViewer(9);
  const requests = [];
  globalThis.fetch = async (url, init) => {
    requests.push([url, init.credentials, init.headers?.get("X-Owlet-Viewer")]);
    return expired;
  };
  const paths = [
    "/videos?sort=latest", "/videos?sort=hot&cursor=page2", "/tags/topic/videos",
    "/videos/1", "/videos/1/comments", "/users/2", "/users/2/videos", "/capabilities",
  ];
  for (const path of paths) await assert.rejects(readResource(path), /invalid_session/);
  assert.deepEqual(requests, paths.map(path => ["/api/v1" + path, "omit", null]));
});

test("personalized feeds and mutations on public resources still send credentials", async () => {
  bindViewer(9);
  const requests = [];
  globalThis.fetch = async (_, init) => {
    requests.push([init.credentials, init.headers.get("X-Owlet-Viewer")]);
    return response({});
  };
  await readResource("/videos?sort=following");
  await readResource("/videos?sort=recommend");
  await api("/videos/1/comments", { method: "POST", body: "{}" });
  assert.deepEqual(requests, Array(3).fill(["same-origin", "9"]));
});
