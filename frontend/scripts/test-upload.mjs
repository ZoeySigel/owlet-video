import { test, afterEach, after } from "node:test";
import assert from "node:assert/strict";
import { compile } from "./test-modules.mjs";

const load = compile("api", "upload", "publishVideo");
const { uploadChunk, uploadProgress } = load("upload");
const { publishVideo } = load("publishVideo");
const { bindViewer } = load("api");
const originalXHR = globalThis.XMLHttpRequest;
const originalFetch = globalThis.fetch;
class XHR {
  static requests = [];
  upload = {};
  headers = {};
  status = 0;
  responseText = "";
  open(method, url) { this.method = method; this.url = url; }
  setRequestHeader(key, value) { this.headers[key] = value; }
  send(body) { this.body = body; XHR.requests.push(this); }
  abort() { this.aborted = true; this.onabort?.(); }
  respond(status, body = {}) { this.status = status; this.responseText = JSON.stringify(body); this.onload(); }
}
globalThis.XMLHttpRequest = XHR;
afterEach(() => { bindViewer(); XHR.requests = []; globalThis.fetch = originalFetch; });
after(() => { globalThis.XMLHttpRequest = originalXHR; });
const part = new Blob([new Uint8Array(100)]);

test("resume includes confirmed bytes and partial final chunk", () => {
  assert.equal(uploadProgress(13, 5, new Set([0, 1]), new Map()), 68);
  assert.equal(uploadProgress(13, 5, new Set([0, 1, 2]), new Map()), 85);
  assert.equal(uploadProgress(20, 5, new Set([0]), new Map([[0, 5], [1, 2]])), 39);
});
test("byte progress does not acknowledge a chunk before the server", async () => {
  let bytes = 0, resolved = false;
  const request = uploadChunk("/uploads/id/chunks/0", part, "md5", new AbortController().signal, n => bytes = n).then(() => resolved = true);
  const xhr = XHR.requests[0];
  assert.equal(xhr.method, "PUT");
  assert.equal(xhr.headers["X-Chunk-MD5"], "md5");
  xhr.upload.onprogress({ loaded: 100 });
  await Promise.resolve();
  assert.equal(bytes, 100);
  assert.equal(resolved, false);
  xhr.respond(200);
  await request;
  assert.equal(resolved, true);
});
test("network errors and timeouts reject with actionable codes", async () => {
  for (const [event, code] of [["onerror", "upload_network_error"], ["ontimeout", "upload_timeout"]]) {
    const request = uploadChunk("/uploads/id/chunks/0", part, "md5", new AbortController().signal, () => {});
    XHR.requests.at(-1)[event]();
    await assert.rejects(request, new RegExp(code));
  }
});
test("failure cancellation interrupts all in-flight peers", async () => {
  const controller = new AbortController();
  const requests = [0, 1, 2].map(i => uploadChunk(`/uploads/id/chunks/${i}`, part, "md5", controller.signal, () => {}));
  const settled = Promise.allSettled(requests);
  controller.abort();
  assert.ok(XHR.requests.every(xhr => xhr.aborted));
  assert.ok((await settled).every(r => r.status === "rejected"));
});
test("a stalled connection is aborted after the idle deadline", async () => {
  const originalTimer = globalThis.setTimeout;
  let expire;
  globalThis.setTimeout = (fn, ms, ...args) => {
    if (ms === 120000) expire = fn;
    return originalTimer(fn, ms, ...args);
  };
  let request;
  try {
    request = uploadChunk("/uploads/id/chunks/0", part, "md5", new AbortController().signal, () => {});
  } finally { globalThis.setTimeout = originalTimer; }
  assert.equal(typeof expire, "function");
  expire();
  await assert.rejects(request, /upload_timeout/);
  assert.equal(XHR.requests[0].aborted, true);
});
test("401 refreshes once, resets byte progress, then sends the same chunk", async () => {
  let refreshes = 0;
  globalThis.fetch = async () => { refreshes++; return { ok: true }; };
  const progress = [];
  const request = uploadChunk("/uploads/id/chunks/0", part, "md5", new AbortController().signal, n => progress.push(n));
  XHR.requests[0].respond(401, { error: "invalid_session" });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(refreshes, 1);
  assert.equal(XHR.requests.length, 2);
  assert.deepEqual(progress, [0]);
  assert.equal(XHR.requests[1].body, part);
  XHR.requests[1].respond(200);
  await request;
});
test("a rejected refreshed session stops instead of refreshing indefinitely", async () => {
  globalThis.fetch = async () => ({ ok: true });
  const request = uploadChunk("/uploads/id/chunks/0", part, "md5", new AbortController().signal, () => {});
  XHR.requests[0].respond(401);
  await new Promise(resolve => setImmediate(resolve));
  XHR.requests[1].respond(401, { error: "invalid_session" });
  await assert.rejects(request, /invalid_session/);
  assert.equal(XHR.requests.length, 2);
});

const draft = (size = 100) => ({
  file: new File([new Uint8Array(size)], "test.mp4"),
  title: "test", description: "sample", cover: null,
});
const result = data => ({ ok: true, status: 200, json: async () => data });
function serveUpload(status, publish) {
  const requests = [];
  globalThis.fetch = async (path, init) => {
    const route = path.slice("/api/v1".length);
    requests.push([init.method || "GET", route]);
    switch (route) {
      case "/uploads": return result({ id: "resumed" });
      case "/uploads/resumed": return result(status);
      case "/uploads/resumed/complete": return result({});
      case "/covers": return result({ coverId: "staged.jpg" });
      case "/videos":
        assert.equal(JSON.parse(init.body).uploadId, "resumed");
        if (publish) return publish(init);
        return result({ id: 7 });
      default: throw new Error("unexpected " + route);
    }
  };
  return requests;
}

test("an assembled session returned by init goes straight to publish without browser storage", async () => {
  const requests = serveUpload({ uploaded: [], completed: true, published: false });
  const video = await publishVideo(draft(), new AbortController().signal, () => {});
  assert.equal(video.id, 7);
  assert.deepEqual(requests, [["POST", "/uploads"], ["GET", "/uploads/resumed"], ["POST", "/videos"]]);
  assert.equal(XHR.requests.length, 0);
});

test("resumption sends only missing chunks and waits for their acknowledgement", async () => {
  const requests = serveUpload({ uploaded: [0], completed: false, published: false });
  bindViewer(42);
  const progress = [];
  const video = publishVideo(draft(5 * 1024 * 1024 + 1), new AbortController().signal,
    (_, value) => progress.push(value));
  await waitForChunks(1);
  assert.equal(XHR.requests[0].url, "/api/v1/uploads/resumed/chunks/1");
  assert.equal(XHR.requests[0].headers["X-Owlet-Viewer"], "42");
  assert.equal(XHR.requests[0].body.size, 1);
  assert.equal(requests.length, 2);
  XHR.requests[0].respond(200);
  assert.equal((await video).id, 7);
  assert.deepEqual(requests.slice(2), [["POST", "/uploads/resumed/complete"], ["POST", "/videos"]]);
  assert.deepEqual(progress, [...progress].sort((a, b) => a - b));
});

async function waitForChunks(count) {
  const until = Date.now() + 5000;
  while (XHR.requests.length < count && Date.now() < until) {
    await new Promise(resolve => setTimeout(resolve, 5));
  }
  assert.equal(XHR.requests.length, count);
}

test("leaving the page aborts active chunks and prevents completion or publish", async () => {
  const requests = serveUpload({ uploaded: [], completed: false, published: false });
  const controller = new AbortController();
  const video = publishVideo(draft(), controller.signal, () => {});
  await waitForChunks(1);
  controller.abort();
  await assert.rejects(video, /upload_cancelled/);
  assert.equal(XHR.requests[0].aborted, true);
  assert.equal(requests.length, 2);
});

test("the first failed chunk cancels siblings without hiding the cause", async () => {
  const requests = serveUpload({ uploaded: [], completed: false, published: false });
  const video = publishVideo(draft(5 * 1024 * 1024 + 1), new AbortController().signal, () => {});
  await waitForChunks(2);
  XHR.requests[1].respond(400, { error: "chunk_checksum_mismatch" });
  await assert.rejects(video, /chunk_checksum_mismatch/);
  assert.equal(XHR.requests[0].aborted, true);
  assert.equal(requests.length, 2);
});

test("a publish race stops before creating another video", async () => {
  const requests = serveUpload({ uploaded: [], completed: true, published: true });
  await assert.rejects(publishVideo(draft(), new AbortController().signal, () => {}), /already_published/);
  assert.equal(requests.length, 2);
});

const assembled = { uploaded: [], completed: true, published: false };
test("lost publish response retries the same request without staging another cover or video", async () => {
  bindViewer(42);
  const attempts = [];
  const requests = serveUpload(assembled, init => {
    attempts.push(init);
    if (attempts.length === 1) throw new TypeError("connection lost");
    return result({ id: 7 });
  });
  const video = await publishVideo({ ...draft(), cover: new File(["img"], "cover.jpg") },
    new AbortController().signal, () => {});
  assert.equal(video.id, 7);
  assert.deepEqual(requests.map(r => r[1]), ["/uploads", "/uploads/resumed", "/covers", "/videos", "/videos"]);
  for (const { headers } of attempts) {
    assert.equal(headers.get("Idempotency-Key"), "resumed");
    assert.equal(headers.get("X-Owlet-Viewer"), "42");
  }
  assert.equal(JSON.parse(attempts[0].body).coverId, "staged.jpg");
  assert.equal(attempts[0].body, attempts[1].body);
  assert.notEqual(attempts[0].signal, attempts[1].signal);
});

test("one automatic retry, then manual retry of an unchanged draft reuses the pending request", async () => {
  const retry = {}, input = draft();
  const send = () => publishVideo({ ...input }, new AbortController().signal, () => {}, retry);
  const attempts = [];
  const requests = serveUpload(assembled, init => {
    attempts.push(init.body);
    if (attempts.length <= 2) throw new DOMException("timeout", "TimeoutError");
    return result({ id: 7 });
  });
  await assert.rejects(send(), /publish_unconfirmed/);
  assert.equal(attempts.length, 2);
  assert.equal((await send()).id, 7);
  assert.equal(new Set(attempts).size, 1);
  assert.deepEqual(requests.slice(2), Array(3).fill(["POST", "/videos"]));
  assert.equal(retry.pending, undefined);
});

test("editing the draft discards an uncertain request", async () => {
  const retry = {}, input = draft();
  const send = () => publishVideo({ ...input }, new AbortController().signal, () => {}, retry);
  serveUpload(assembled, () => { throw new TypeError("offline"); });
  await assert.rejects(send(), /publish_unconfirmed/);
  input.title = "revised";
  const requests = serveUpload(assembled, init => {
    assert.equal(JSON.parse(init.body).title, "revised");
    return result({ id: 8 });
  });
  assert.equal((await send()).id, 8);
  assert.deepEqual(requests[0], ["POST", "/uploads"]);
});

test("cancellation, account changes and explicit conflicts never retry a publish", async () => {
  for (const reason of ["cancel", "switch", "conflict"]) {
    bindViewer(42);
    const controller = new AbortController();
    const requests = serveUpload(assembled, () => {
      if (reason === "conflict") return { ok: false, status: 409, json: async () => ({ error: "idempotency_conflict" }) };
      if (reason === "cancel") controller.abort();
      if (reason === "switch") bindViewer(43);
      throw new TypeError("offline");
    });
    await assert.rejects(publishVideo(draft(), controller.signal, () => {}),
      { cancel: /AbortError/, switch: /viewer_changed/, conflict: /idempotency_conflict/ }[reason]);
    assert.equal(requests.length, 3);
  }
});

test("a proxy failure or truncated success can leave a publication unconfirmed", async () => {
  for (const response of [new Response("<html>", { status: 502 }), new Response("", { status: 504 }), new Response("{")]) {
    let first = true;
    const requests = serveUpload(assembled, () => {
      if (first) { first = false; return response; }
      return result({ id: 7 });
    });
    assert.equal((await publishVideo(draft(), new AbortController().signal, () => {})).id, 7);
    assert.deepEqual(requests.slice(2), Array(2).fill(["POST", "/videos"]));
  }
});

test("switching accounts after a timeout cannot replay the prior draft", async () => {
  bindViewer(42);
  const retry = {}, input = draft();
  const send = () => publishVideo(input, new AbortController().signal, () => {}, retry);
  const requests = serveUpload(assembled, () => { throw new TypeError("offline"); });
  await assert.rejects(send(), /publish_unconfirmed/);
  bindViewer(43);
  await assert.rejects(send(), /viewer_changed/);
  assert.equal(requests.length, 4);
  assert.equal(retry.pending, undefined);
});

test("ambiguous commit or unavailable confirmation preserves the request for a manual retry", async () => {
  for (const code of ["publish_failed", "auth_unavailable"]) {
    const retry = {}, input = draft(), attempts = [];
    const send = () => publishVideo(input, new AbortController().signal, () => {}, retry);
    const requests = serveUpload(assembled, init => {
      attempts.push(init.body);
      if (code === "auth_unavailable" && attempts.length === 1) throw new TypeError("connection lost");
      return { ok: false, status: code === "publish_failed" ? 500 : 503, json: async () => ({ error: code }) };
    });
    await assert.rejects(send(), /publish_unconfirmed/);
    assert.equal(attempts.length, code === "publish_failed" ? 1 : 2);
    assert.equal(requests.filter(([, path]) => path === "/uploads").length, 1);
    const confirmation = serveUpload(assembled, init => {
      assert.equal(init.body, attempts[0]);
      return result({ id: 7 });
    });
    assert.equal((await send()).id, 7);
    assert.deepEqual(confirmation, [["POST", "/videos"]]);
  }
});
