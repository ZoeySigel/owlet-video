import Uppy from "@uppy/core";
import AwsS3, { type AwsBody } from "@uppy/aws-s3";
import { api, json } from "./api";

type Session = {
  uploadId: string;
  key: string;
  state: "uploading" | "checking" | "ready" | "published" | "invalid" | "cancelled";
  videoId: number;
  failure: string;
};

const chunkSize = 5 * 1024 * 1024;

function wait(ms: number, signal: AbortSignal) {
  return new Promise<void>((resolve, reject) => {
    if (signal.aborted) {
      reject(signal.reason);
      return;
    }
    const onAbort = () => {
      window.clearTimeout(timer);
      reject(signal.reason);
    };
    const timer = window.setTimeout(() => {
      signal.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal.addEventListener("abort", onAbort, { once: true });
  });
}

function sessionStatus(id: string, signal: AbortSignal) {
  return api<Session>(`/object-uploads/${id}`, {
    cache: "no-store",
    signal: AbortSignal.any([signal, AbortSignal.timeout(30000)]),
  });
}

async function transfer(file: File, session: Session, onProgress: (n: number) => void, signal: AbortSignal) {
  signal.throwIfAborted();
  const uppy = new Uppy<Record<string, never>, AwsBody>({
    restrictions: { maxNumberOfFiles: 1, maxFileSize: 200 * 1024 * 1024 },
  }).use(AwsS3, {
    companionEndpoint: `${window.location.origin}/api/v1`,
    shouldUseMultipart: true,
    getChunkSize: () => chunkSize,
  });
  const cancel = () => uppy.cancelAll();
  signal.addEventListener("abort", cancel, { once: true });
  try {
    const fileId = uppy.addFile({ name: file.name, type: "video/mp4", data: file });
    // Restore the multipart state Uppy itself uses to resume after reloads.
    uppy.setFileState(fileId, { s3Multipart: { uploadId: session.uploadId, key: session.key } });
    uppy.on("upload-progress", (_, progress) => {
      onProgress(15 + Math.round(70 * (progress.bytesUploaded / file.size)));
    });
    const result = await uppy.upload();
    signal.throwIfAborted();
    if (result?.successful?.length !== 1) {
      throw new Error("upload_network_error");
    }
  } finally {
    signal.removeEventListener("abort", cancel);
    uppy.destroy();
  }
}

export async function uploadVideoObject(
  file: File, hash: string, storageKey: string, canCreate: boolean,
  onProgress: (n: number) => void, onPhase: (phase: string) => void, signal: AbortSignal,
): Promise<Session | undefined> {
  let session: Session | undefined;
  try {
    const remembered = localStorage.getItem(storageKey);
    if (remembered) {
      try {
        session = await sessionStatus(remembered, signal);
        if (session.state === "cancelled" || session.state === "invalid") session = undefined;
      } catch (err) {
        if (!(err instanceof Error) || !["upload_expired", "upload_not_found", "invalid_upload", "HTTP 404"].includes(err.message)) throw err;
      }
      if (!session) localStorage.removeItem(storageKey);
    }
    if (!session) {
      if (!canCreate) return undefined;
      session = await api<Session>("/s3/multipart", {
        method: "POST", body: json({ metadata: { md5: hash, size: String(file.size) } }),
        signal: AbortSignal.any([signal, AbortSignal.timeout(30000)]),
      });
      localStorage.setItem(storageKey, session.uploadId);
    }

    onPhase("正在上传");
    for (let attempt = 0; session.state === "uploading"; attempt++) {
      try {
        await transfer(file, session, onProgress, signal);
      } catch (err) {
        signal.throwIfAborted();
        session = await sessionStatus(session.uploadId, signal);
        if (session.state === "uploading") {
          if (attempt >= 2) throw err;
          await wait(800 * 2 ** attempt, signal);
        }
        continue;
      }
      session = await sessionStatus(session.uploadId, signal);
      if (session.state === "uploading") throw new Error("upload_network_error");
    }

    onPhase("正在校验视频");
    onProgress(87);
    const deadline = Date.now() + 180000;
    while (session.state === "checking") {
      if (Date.now() > deadline) throw new Error("upload_timeout");
      await wait(1500, signal);
      session = await sessionStatus(session.uploadId, signal);
    }
    if (session.state === "invalid") throw new Error(session.failure || "invalid_upload");
    if (session.state === "cancelled") throw new Error("invalid_upload");
    return session;
  } catch (err) {
    if (signal.aborted && session && session.state !== "published") {
      try {
        await api(`/s3/multipart/${session.uploadId}`, { method: "DELETE", signal: AbortSignal.timeout(30000) });
        localStorage.removeItem(storageKey);
      } catch {
        // Retain the session ID if disposal could not be confirmed.
      }
    }
    throw err;
  }
}
