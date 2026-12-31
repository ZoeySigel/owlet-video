import { useEffect, useRef, useState } from "react";
import { api, type User, type Video } from "./api";
import type { Common } from "./navigation";
import { Avatar, Button, Empty, ErrorState, Icon, Loading, PageHeading, VideoGrid, errorMessage } from "./ui";
import { useResource } from "./useResource";

type FollowProps = Pick<Common, "user" | "requireUser" | "alert"> & {
  id: number;
  onChange?: (followers?: number) => void;
};

export function FollowButton(props: FollowProps) {
  if (props.id === props.user?.id) return null;
  // Neither a pending write nor a previous viewer's status may follow a route change.
  return <FollowControl key={`${props.user?.id ?? "guest"}:${props.id}`} {...props} />;
}

function FollowControl({ id, user, requireUser, alert, onChange }: FollowProps) {
  const path = `/users/${id}/follow`;
  const status = useResource<{ following: boolean }>(user ? path : null);
  const pending = useRef<AbortController | null>(null);
  const [busy, setBusy] = useState(false);
  useEffect(() => () => pending.current?.abort(), []);

  if (status.error) {
    return (
      <Button variant="secondary" title={status.error} onClick={status.reload}>
        重试关注状态
      </Button>
    );
  }

  const following = status.data?.following;
  const change = async () => {
    if (!requireUser() || following === undefined || pending.current) return;
    const request = new AbortController();
    pending.current = request;
    setBusy(true);
    try {
      const result = await api<{ following: boolean; followers: number }>(path, {
        method: following ? "DELETE" : "PUT",
        signal: request.signal,
      });
      if (request.signal.aborted) return;
      status.setData(result);
      onChange?.(result.followers);
      alert(result.following ? "已关注" : "已取消关注");
    } catch (err) {
      if (request.signal.aborted) return;
      // The response may have been lost after commit. Re-read before another write.
      status.setData(null);
      status.reload();
      onChange?.();
      alert(err instanceof TypeError || err instanceof SyntaxError
        ? "未收到确认，正在重新查询关注状态。"
        : errorMessage(err));
    } finally {
      pending.current = null;
      if (!request.signal.aborted) setBusy(false);
    }
  };

  const loading = !!user && following === undefined;
  return (
    <Button
      variant="secondary"
      aria-pressed={following}
      disabled={busy || loading}
      onClick={change}
    >
      <Icon name={following ? "check" : "plus"} />
      {busy ? "处理中…" : loading ? "加载中…" : following ? "取消关注" : "关注"}
    </Button>
  );
}

export type ProfileData = {
  user: User;
  videos: number;
  followers: number;
  following: number;
  likes: number;
};
export function Profile({
  id,
  navigate,
  user,
  alert,
  requireUser,
}: Common & { id?: string }) {
  const profile = useResource<ProfileData>(id ? "/users/" + id : null);
  const videos = useResource<Video[]>(id ? "/users/" + id + "/videos" : null);
  const [relation, setRelation] = useState<"followers" | "following" | null>(
    null,
  );
  const relations = useResource<User[]>(
    relation && id ? "/users/" + id + "/" + relation : null,
  );
  if (!id)
    return (
      <Empty
        title="未指定用户"
        body="请从视频或评论中打开用户主页。"
        action="返回发现"
        onAction={() => navigate("home")}
      />
    );
  if (profile.error)
    return <ErrorState message={profile.error} retry={profile.reload} />;
  if (!profile.data) return <Loading />;
  const p = profile.data;
  return (
    <section>
      <div className="profile-hero">
        <div className="profile-portrait">
          <Avatar user={p.user} />
        </div>
        <div className="profile-info">
          <span className="eyebrow">个人主页</span>
          <h1>{p.user.username}</h1>
          <p>{p.user.bio || "暂无简介"}</p>
          <div className="profile-stats">
            <span>
              <strong>{p.videos}</strong>作品
            </span>
            <button onClick={() => setRelation("followers")}>
              <strong>{p.followers}</strong>粉丝
            </button>
            <button onClick={() => setRelation("following")}>
              <strong>{p.following}</strong>关注
            </button>
            <span>
              <strong>{p.likes}</strong>获赞
            </span>
          </div>
        </div>
        <div className="profile-buttons">
          {user?.id === p.user.id ? (
            <Button variant="secondary" onClick={() => navigate("settings")}>
              <Icon name="settings" />
              编辑资料
            </Button>
          ) : (
            <>
              <FollowButton
                id={p.user.id}
                user={user}
                alert={alert}
                requireUser={requireUser}
                onChange={(followers) => {
                  if (followers === undefined) profile.reload();
                  else profile.setData((old) => old && { ...old, followers });
                  if (relation === "followers") relations.reload();
                }}
              />
              <Button
                variant="secondary"
                onClick={() => {
                  if (requireUser()) navigate("messages", { peer: id });
                }}
              >
                <Icon name="message" />
                私信
              </Button>
            </>
          )}
        </div>
      </div>
      {relation && (
        <section className="relation-panel">
          <div className="panel-title">
            {relation === "followers" ? "粉丝" : "关注"}
            <button
              className="icon-button"
              aria-label="关闭列表"
              onClick={() => setRelation(null)}
            >
              <Icon name="close" />
            </button>
          </div>
          {relations.loading ? (
            <Loading />
          ) : relations.error ? (
            <ErrorState message={relations.error} retry={relations.reload} />
          ) : (
            <div className="relation-list">
              {relations.data?.length ? (
                relations.data.map((u) => (
                  <button
                    key={u.id}
                    onClick={() => navigate("profile", { id: String(u.id) })}
                  >
                    <Avatar user={u} />
                    {u.username}
                  </button>
                ))
              ) : (
                <p>暂无用户</p>
              )}
            </div>
          )}
        </section>
      )}
      <PageHeading title={user?.id === p.user.id ? "我的作品" : "作品"} />
      {videos.loading ? (
        <Loading cards />
      ) : videos.error ? (
        <ErrorState message={videos.error} retry={videos.reload} />
      ) : videos.data?.length ? (
        <VideoGrid
          videos={videos.data}
          open={(videoId) => navigate("watch", { id: String(videoId) })}
        />
      ) : (
        <Empty title="暂无作品" body="发布的视频会显示在这里。" />
      )}
    </section>
  );
}
