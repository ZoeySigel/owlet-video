"use client";

import { useEffect, useRef, useState } from "react";
import {
  Button,
  Empty,
  ErrorState,
  Icon,
  PageHeading,
  errorMessage,
} from "./ui";
import type { User } from "./api";
import { MAX_VIDEO_BYTES, publishVideo, type PublishRetry } from "./publishVideo";

export default function Publish({
  user,
  navigate,
  alert,
}: {
  user: User | null;
  navigate: (
    view: "account" | "watch",
    params?: Record<string, string>,
  ) => void;
  alert: (message: string) => void;
}) {
  const [file, setFile] = useState<File | null>(null);
  const [cover, setCover] = useState<File | null>(null);
  const [title, setTitle] = useState("");
  const [description, setDescription] = useState("");
  const [progress, setProgress] = useState(0);
  const [phase, setPhase] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const retry = useRef<PublishRetry>({});
  const active = useRef<AbortController | null>(null);
  useEffect(() => () => active.current?.abort(), []);
  const publish = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!file || !user || active.current) return;
    if (file.size > MAX_VIDEO_BYTES || file.size < 1 || !/\.mp4$/i.test(file.name)) {
      alert("请选择不超过 200 MB 的 MP4 视频");
      return;
    }
    const controller = new AbortController();
    active.current = controller;
    setBusy(true);
    setError("");
    try {
      const video = await publishVideo(
        { file, cover, title, description, viewerId: user.id }, controller.signal,
        (phase, percent) => {
          if (controller.signal.aborted) return;
          setPhase(phase);
          setProgress(percent);
        },
        retry.current,
      );
      if (controller.signal.aborted) return;
      setProgress(100);
      alert("发布成功");
      navigate("watch", { id: String(video.id) });
    } catch (err) {
      if (controller.signal.aborted) return;
      setError(errorMessage(err));
      if (err instanceof Error && err.message === "idempotency_conflict") {
        setPhase("请核对已发布的视频");
      } else {
        setPhase(retry.current.pending ? "发布结果待确认" : "上传中断，重新提交可续传");
      }
    } finally {
      active.current = null;
      setBusy(false);
    }
  };
  if (!user)
    return (
      <section>
        <PageHeading title="发布视频" />
        <Empty
          title="请先登录"
          body="登录后即可发布视频。注册需要邀请码。"
          action="登录 / 注册"
          onAction={() => navigate("account")}
        />
      </section>
    );
  return (
    <section className="publish-page">
      <PageHeading
        title="发布视频"
        description="上传视频，填写标题和简介后发布。"
      />
      {error && <ErrorState message={error} />}
      <form className="publish-layout" onSubmit={publish}>
        <div className="upload-area">
          <label className="dropzone">
            <span className="dropzone-symbol">
              <Icon name="upload" />
            </span>
            <strong>{file ? file.name : "选择视频文件"}</strong>
            <small>MP4 · 最大 200 MB · 支持断点续传</small>
            <input
              disabled={busy}
              type="file"
              accept="video/mp4,.mp4"
              required
              onChange={(e) => {
                setFile(e.target.files?.[0] || null);
                setProgress(0);
                setPhase("");
                setError("");
              }}
            />
          </label>
          {file && (
            <div className="file-meta">
              <span>{(file.size / 1024 / 1024).toFixed(1)} MB</span>
              <span role="status">{phase || "准备上传"}</span>
            </div>
          )}
          {(busy || progress > 0) && (
            <div
              className="progress"
              role="progressbar"
              aria-label="视频上传进度"
              aria-valuemin={0}
              aria-valuemax={100}
              aria-valuenow={progress}
            >
              <span style={{ width: progress + "%" }} />
            </div>
          )}
        </div>
        <div className="publish-fields">
          <label>
            视频标题
            <input
              disabled={busy}
              required
              maxLength={160}
              value={title}
              onChange={(e) => setTitle(e.target.value)}
              placeholder="输入视频标题"
            />
          </label>
          <label>
            视频简介
            <textarea
              disabled={busy}
              maxLength={2000}
              value={description}
              onChange={(e) => setDescription(e.target.value)}
              placeholder="介绍视频内容，可使用 #话题 添加标签"
            />
          </label>
          <label>
            封面图（可选）
            <input
              disabled={busy}
              type="file"
              accept="image/jpeg,image/png,image/webp"
              onChange={(e) => setCover(e.target.files?.[0] || null)}
            />
          </label>
          <p className="publish-note">请发布你有权分享的内容。</p>
          {busy && (phase === "正在上传" || phase === "正在校验视频") && (
            <Button type="button" variant="secondary" onClick={() => {
              active.current?.abort();
              setPhase("上传已取消");
              setProgress(0);
            }}>取消上传</Button>
          )}
          <Button type="submit" disabled={busy || !file}>
            <Icon name="upload" />
            {busy ? `${phase} · ${progress}%` : "发布视频"}
          </Button>
        </div>
      </form>
    </section>
  );
}
