import { useRef, useState } from "react";
import { api, json, type Comment, type Video } from "./api";
import type { Common, Capabilities } from "./navigation";
import { Avatar, Button, Empty, ErrorState, Icon, Loading, date, errorMessage } from "./ui";
import { useResource } from "./useResource";
import CorePlayback from "./CorePlayback";
import { FollowButton } from "./Profile";

export function Watch({
  id,
  navigate,
  alert,
  user,
  requireUser,
  capabilities,
}: Common & { id?: string; capabilities: Capabilities | null }) {
  const favoriteState = useResource<{ favorited: boolean }>(
    id && user && capabilities?.favorites
      ? "/videos/" + id + "/favorite"
      : null,
  );
  const video = useResource<Video>(id ? "/videos/" + id : null);
  const comments = useResource<Comment[]>(
    id ? "/videos/" + id + "/comments" : null,
  );
  const likeState = useResource<{ liked: boolean }>(
    id && user ? "/videos/" + id + "/like" : null,
  );
  const [draft, setDraft] = useState({ viewer: user?.id, text: "" });
  const text = draft.viewer === user?.id ? draft.text : "";
  const pendingComment = useRef<{ viewer: number; video: string; body: string; key: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const [sending, setSending] = useState(false);
  const [deleting, setDeleting] = useState<number | null>(null);
  const [playerError, setPlayerError] = useState(false);
  const [playerKey, setPlayerKey] = useState(0);
  if (!id)
    return (
      <Empty
        title="未指定视频"
        body="请从视频列表选择要播放的视频。"
        action="返回发现"
        onAction={() => navigate("home")}
      />
    );
  if (video.error)
    return <ErrorState message={video.error} retry={video.reload} />;
  if (!video.data) return <Loading />;
  const v = video.data;
  const liked = likeState.data?.liked || false;
  const like = async () => {
    if (!requireUser() || busy) return;
    setBusy(true);
    try {
      const result = await api<{ liked: boolean; likesCount: number }>("/videos/" + id + "/like", {
        method: liked ? "DELETE" : "PUT",
      });
      likeState.setData(result);
      video.setData((old) =>
        old
          ? {
              ...old,
              likesCount: result.likesCount,
            }
          : old,
      );
    } catch (e) {
      alert(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  const comment = async (e: React.FormEvent) => {
    e.preventDefault();
    if (
      !requireUser() ||
      !user ||
      !text.trim() ||
      sending ||
      comments.loading ||
      comments.error
    )
      return;
    setSending(true);
    try {
      // Keep the key after an ambiguous response. A successful submission
      // ends the draft, even if the next comment has identical text.
      const body = text.trim();
      const pending = pendingComment.current;
      if (!pending || pending.viewer !== user.id || pending.video !== id || pending.body !== body) {
        pendingComment.current = { viewer: user.id, video: id, body, key: crypto.randomUUID() };
      }
      const result = await api<Comment & { commentsCount: number }>("/videos/" + id + "/comments", {
        method: "POST",
        headers: { "Idempotency-Key": pendingComment.current!.key },
        body: json({ body }),
      });
      pendingComment.current = null;
      comments.setData((old) =>
        old?.some((item) => item.id === result.id) ? old : [...(old || []), result],
      );
      video.setData((old) =>
        old ? { ...old, commentsCount: result.commentsCount } : old,
      );
      setDraft({ viewer: user.id, text: "" });
    } catch (err) {
      if (err instanceof Error && err.message === "comment_idempotency_conflict") {
        pendingComment.current = null;
        alert("提交记录与当前评论不一致，请核对内容后重新发送。");
      } else {
        alert(errorMessage(err));
      }
    } finally {
      setSending(false);
    }
  };
  return (
    <section className="watch">
      <Button
        variant="ghost"
        className="back-link"
        onClick={() => navigate("home")}
      >
        <Icon name="arrow" />
        返回发现
      </Button>
      <div className="watch-layout">
        <div className="watch-main">
          <div className="player">
            <CorePlayback
              key={playerKey}
              videoId={v.id}
              enabled={!!user && !!capabilities?.recommendation}
              src={v.playUrl}
              poster={v.coverUrl || undefined}
              controls
              playsInline
              autoPlay
              preload="metadata"
              onError={() => setPlayerError(true)}
            />
            {playerError && (
              <div className="player-error">
                <Icon name="video" />
                <p>视频暂时无法播放</p>
                <Button
                  variant="secondary"
                  onClick={() => {
                    setPlayerError(false);
                    setPlayerKey((k) => k + 1);
                  }}
                >
                  重新加载
                </Button>
              </div>
            )}
          </div>
          <div className="watch-title">
            <div className="watch-meta">
              <span>视频详情</span>
              <time>{date(v.publishedAt)}</time>
            </div>
            <h1>{v.title}</h1>
            <p>
              {v.description.split(/(#[\p{L}\p{N}_]+)/u).map((part, i) =>
                part.startsWith("#") ? (
                  <button
                    className="inline-tag"
                    key={i}
                    onClick={() => navigate("tag", { tag: part.slice(1) })}
                  >
                    {part}
                  </button>
                ) : (
                  part
                ),
              )}
            </p>
            <div className="watch-actions">
              <Button
                variant="secondary"
                className={liked ? "is-liked" : ""}
                aria-pressed={liked}
                disabled={
                  busy || (!!user && (likeState.loading || !!likeState.error))
                }
                onClick={like}
              >
                <Icon name="heart" />
                {v.likesCount} 点赞
              </Button>
              {capabilities?.favorites && (
                <Button
                  variant="secondary"
                  aria-pressed={!!favoriteState.data?.favorited}
                  disabled={
                    busy ||
                    (!!user && (favoriteState.loading || !!favoriteState.error))
                  }
                  onClick={async () => {
                    if (!requireUser() || busy) return;
                    setBusy(true);
                    try {
                      const result = await api<{
                        favorited: boolean;
                        favoritesCount: number;
                      }>("/videos/" + id + "/favorite", {
                        method: favoriteState.data?.favorited
                          ? "DELETE"
                          : "PUT",
                      });
                      favoriteState.setData(result);
                      video.setData((old) =>
                        old
                          ? { ...old, favoritesCount: result.favoritesCount }
                          : old,
                      );
                    } catch (error) {
                      alert(errorMessage(error));
                    } finally {
                      setBusy(false);
                    }
                  }}
                >
                  {favoriteState.data?.favorited ? "已收藏" : "收藏"} ·{" "}
                  {v.favoritesCount || 0}
                </Button>
              )}
              <Button
                variant="secondary"
                onClick={async () => {
                  try {
                    await navigator.clipboard.writeText(window.location.href);
                    alert("链接已复制");
                  } catch {
                    alert("复制失败，请从地址栏复制链接");
                  }
                }}
              >
                <Icon name="share" />
                分享
              </Button>
            </div>
            {favoriteState.error && (
              <ErrorState message="收藏状态加载失败" retry={favoriteState.reload} />
            )}
            {likeState.error && (
              <ErrorState message="点赞状态加载失败" retry={likeState.reload} />
            )}
          </div>
        </div>
        <aside className="watch-side">
          <div className="panel-title">
            <Icon name="message" />
            评论<span>{v.commentsCount}</span>
          </div>
          <div className="author-block">
            <button
              className="author-row"
              onClick={() => navigate("profile", { id: String(v.userId) })}
            >
              <Avatar user={v.author} />
              <span>
                <strong>{v.author?.username || "创作者"}</strong>
                <small>查看个人主页</small>
              </span>
            </button>
            <FollowButton
              id={v.userId}
              user={user}
              requireUser={requireUser}
              alert={alert}
            />
          </div>
          <div className="comment-list">
            {comments.loading ? (
              <Loading />
            ) : comments.error ? (
              <ErrorState message={comments.error} retry={comments.reload} />
            ) : comments.data?.length ? (
              comments.data.map((item) => (
                <div className="comment" key={item.id}>
                  <Avatar user={item.author} />
                  <div>
                    <strong>{item.author?.username}</strong>
                    <p>{item.body}</p>
                    <div className="comment-foot">
                      <time>{date(item.createdAt)}</time>
                      {user?.id === item.userId && (
                        <button
                          disabled={deleting !== null}
                          onClick={async () => {
                            setDeleting(item.id);
                            try {
                              await api("/comments/" + item.id, {
                                method: "DELETE",
                              });
                              comments.setData((old) =>
                                (old || []).filter((c) => c.id !== item.id),
                              );
                              video.setData((old) =>
                                old
                                  ? {
                                      ...old,
                                      commentsCount: Math.max(
                                        0,
                                        old.commentsCount - 1,
                                      ),
                                    }
                                  : old,
                              );
                            } catch (e) {
                              alert(errorMessage(e));
                            } finally {
                              setDeleting(null);
                            }
                          }}
                        >
                          删除
                        </button>
                      )}
                    </div>
                  </div>
                </div>
              ))
            ) : (
              <div className="quiet-state">
                <Icon name="message" />
                <p>暂无评论</p>
                <span>发表你的看法。</span>
              </div>
            )}
          </div>
          <form className="comment-compose" onSubmit={comment}>
            <label className="sr-only" htmlFor="comment">
              评论内容
            </label>
            <textarea
              id="comment"
              placeholder="输入评论…"
              value={text}
              disabled={sending}
              onChange={(e) => setDraft({ viewer: user?.id, text: e.target.value })}
              maxLength={1000}
            />
            <Button
              type="submit"
              disabled={
                sending || !text.trim() || comments.loading || !!comments.error
              }
            >
              {sending ? "发送中…" : "发表评论"}
            </Button>
          </form>
        </aside>
      </div>
    </section>
  );
}
