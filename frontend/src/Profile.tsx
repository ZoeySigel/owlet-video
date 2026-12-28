import { useState } from "react";
import { api, type User, type Video } from "./api";
import type { Common } from "./navigation";
import { Avatar, Button, Empty, ErrorState, Icon, Loading, PageHeading, VideoGrid, errorMessage } from "./ui";
import { useResource } from "./useResource";

export function FollowButton({
  id,
  user,
  requireUser,
  alert,
  onFollow,
}: Pick<Common, "user" | "requireUser" | "alert"> & {
  id: number;
  onFollow?: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState(false);
  if (id === user?.id) return null;
  return (
    <Button
      variant="secondary"
      disabled={busy || done}
      onClick={async () => {
        if (!requireUser()) return;
        setBusy(true);
        try {
          await api("/users/" + id + "/follow", { method: "PUT" });
          setDone(true);
          alert("已关注");
          onFollow?.();
        } catch (e) {
          alert(errorMessage(e));
        } finally {
          setBusy(false);
        }
      }}
    >
      <Icon name={done ? "check" : "plus"} />
      {done ? "已关注" : busy ? "处理中…" : "关注"}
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
                onFollow={profile.reload}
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
