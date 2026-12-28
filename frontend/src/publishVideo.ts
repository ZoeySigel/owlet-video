import SparkMD5 from "spark-md5";
import { api, json, sessionSnapshot, type Video } from "./api";
import { uploadChunk, uploadProgress } from "./upload";

const CHUNK = 5 * 1024 * 1024;
export const MAX_VIDEO_BYTES = 200 * 1024 * 1024;

type Draft = { file: File; title: string; description: string; cover: File | null };
type Progress = (phase: string, percent: number) => void;
type Status = { uploaded: number[]; completed: boolean; published: boolean };

async function hashFile(file: File, signal: AbortSignal, report: Progress) {
  const digest = new SparkMD5.ArrayBuffer();
  for (let start = 0; start < file.size; start += CHUNK) {
    signal.throwIfAborted();
    const bytes = await file.slice(start, start + CHUNK).arrayBuffer();
    signal.throwIfAborted();
    digest.append(bytes);
    report("正在校验视频", Math.round(((start + bytes.byteLength) / file.size) * 15));
  }
  return digest.end();
}

async function sendMissing(
  file: File, path: string, uploaded: number[], signal: AbortSignal, report: Progress,
) {
  const confirmed = new Set(uploaded);
  const inFlight = new Map<number, number>();
  const update = () => report("正在上传", uploadProgress(file.size, CHUNK, confirmed, inFlight));
  const count = Math.ceil(file.size / CHUNK);
  const siblings = new AbortController();
  const active = AbortSignal.any([signal, siblings.signal]);
  let cursor = 0;
  async function worker() {
    while (cursor < count) {
      active.throwIfAborted();
      const index = cursor++;
      if (confirmed.has(index)) continue;
      const part = file.slice(index * CHUNK, (index + 1) * CHUNK);
      const bytes = await part.arrayBuffer();
      active.throwIfAborted();
      await uploadChunk(
        path + "/chunks/" + index, part, SparkMD5.ArrayBuffer.hash(bytes), active,
        (loaded) => { inFlight.set(index, loaded); update(); },
      );
      active.throwIfAborted();
      confirmed.add(index);
      inFlight.delete(index);
      update();
    }
  }
  update();
  try {
    await Promise.all(Array.from({ length: Math.min(3, count) }, worker));
  } catch (error) {
    siblings.abort();
    throw error;
  }
}

// The API finds an unexpired session by owner, digest, size and chunk count.
// Init may return a partially uploaded or already assembled file.
async function preparePublication(
  { file, title, description, cover }: Draft, signal: AbortSignal, report: Progress,
) {
  function deadline(ms = 30000) {
    signal.throwIfAborted();
    return AbortSignal.any([signal, AbortSignal.timeout(ms)]);
  }

  report("正在校验视频", 0);
  const md5 = await hashFile(file, signal, report);
  report("正在准备上传", 15);
  const { id } = await api<{ id: string }>("/uploads", {
    method: "POST",
    signal: deadline(),
    body: json({ md5, size: file.size, chunks: Math.ceil(file.size / CHUNK) }),
  });
  const path = "/uploads/" + id;
  const status = await api<Status>(path, { signal: deadline() });
  if (status.published) throw new Error("already_published");
  if (!status.completed) {
    await sendMissing(file, path, status.uploaded, signal, report);
    report("正在处理视频", 85);
    await api(path + "/complete", { method: "POST", signal: deadline(120000) });
  }
  let coverId = "";
  if (cover) {
    report("正在上传封面", 90);
    const form = new FormData();
    form.set("file", cover);
    const result = await api<{ coverId: string }>("/covers", {
      method: "POST", signal: deadline(120000), body: form,
    });
    coverId = result.coverId;
  }
  return { id, body: json({ uploadId: id, title, description, coverId }) };
}

// Keep the final request only in this form. Repeating /uploads after a lost
// success response could allocate a second upload for the same file.
export type PublishRetry = {
  pending?: { draft: Draft; accountVersion: number; id: string; body: string };
};

function uncertainResult(error: unknown) {
  // A truncated 2xx response can also fail while reading or parsing JSON.
  return error instanceof TypeError || error instanceof SyntaxError ||
    (error instanceof Error && (error.name === "TimeoutError" ||
      error.message === "HTTP 502" || error.message === "HTTP 504"));
}

export async function publishVideo(
  draft: Draft, signal: AbortSignal, report: Progress, retry: PublishRetry = {},
): Promise<Video> {
  const { accountVersion } = sessionSnapshot();
  const pending = retry.pending;
  retry.pending = undefined;
  if (pending && pending.accountVersion !== accountVersion) throw new Error("viewer_changed");
  const resume = pending && pending.draft.file === draft.file && pending.draft.cover === draft.cover &&
    pending.draft.title === draft.title && pending.draft.description === draft.description;
  const { id, body } = resume ? pending : await preparePublication(draft, signal, report);

  for (let attempt = 0; attempt < 2; attempt++) {
    signal.throwIfAborted();
    if (sessionSnapshot().accountVersion !== accountVersion) throw new Error("viewer_changed");
    report(attempt || resume ? "正在确认发布结果" : "正在发布", 95);
    try {
      return await api<Video>("/videos", {
        method: "POST", headers: { "Idempotency-Key": id }, body,
        signal: AbortSignal.any([signal, AbortSignal.timeout(30000)]),
      });
    } catch (error) {
      signal.throwIfAborted();
      // A failed COMMIT acknowledgement doesn't tell us whether MySQL committed.
      // A transient outage while confirming an earlier attempt can't tell us either.
      // Keep the original request for manual confirmation without looping on 5xx.
      if (error instanceof Error) {
        if (error.message === "publish_failed" || error.message === "HTTP 500") break;
        if ((attempt || resume) && ["auth_unavailable", "service_busy", "HTTP 503"].includes(error.message)) break;
      }
      if (!uncertainResult(error)) throw error;
    }
  }
  if (sessionSnapshot().accountVersion !== accountVersion) throw new Error("viewer_changed");
  retry.pending = { draft: { ...draft }, accountVersion, id, body };
  throw new Error("publish_unconfirmed");
}
