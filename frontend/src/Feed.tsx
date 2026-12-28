import { useCallback, useEffect, useRef, useState } from "react";
import { cachedPublic, readResource, type Feed, type Video } from "./api";
import { privateFeed, sorts, type Common, type Sort } from "./navigation";
import { Button, Empty, ErrorState, Icon, Loading, LoginRequired, PageHeading, VideoGrid, errorMessage } from "./ui";
import { useResource } from "./useResource";

export function Home({ sort, navigate, user }: Common & { sort: Sort }) {
  const cached = cachedPublic<Feed>(`/videos?sort=${sort}`);
  const [items, setItems] = useState<Video[]>(cached?.items || []);
  const [cursor, setCursor] = useState(cached?.nextCursor || "");
  const [loading, setLoading] = useState(!cached);
  const [error, setError] = useState("");
  const [expired, setExpired] = useState(false);
  const active = useRef<AbortController | null>(null);
  const load = useCallback(
    async (next = "", fresh = false) => {
      if (active.current) return;
      const controller = new AbortController();
      active.current = controller;
      setLoading(true);
      setError("");
      try {
        const r = await readResource<Feed>(
          `/videos?sort=${sort}${next ? "&cursor=" + encodeURIComponent(next) : ""}`,
          fresh,
          controller.signal,
        );
        if (!controller.signal.aborted) {
          setItems((old) => {
            const items = next ? [...old] : [];
            const seen = new Set(items.map((item) => item.id));
            for (const item of r.items || []) {
              if (seen.has(item.id)) continue;
              seen.add(item.id);
              items.push(item);
            }
            return items;
          });
          setCursor(r.nextCursor || "");
          setExpired(false);
        }
      } catch (e) {
        if (!controller.signal.aborted) {
          setError(errorMessage(e));
          if (e instanceof Error && e.message === "feed_cursor_expired")
            setExpired(true);
        }
      } finally {
        if (active.current === controller) {
          active.current = null;
          setLoading(false);
        }
      }
    },
    [sort],
  );
  const canLoad = !privateFeed(sort) || !!user;
  useEffect(() => {
    if (canLoad) void load();
    else setLoading(false);
    return () => {
      active.current?.abort();
      active.current = null;
    };
  }, [load, canLoad]);
  return (
    <section className="feed-section">
      <PageHeading
        title={sort === "following" ? "关注" : "发现视频"}
        description={
          sort === "following"
            ? "查看你关注的创作者发布的视频。"
            : "浏览最新发布，发现你感兴趣的内容。"
        }
      >
        <span className="section-stamp">
          <Icon name="video" />
          OWLET VIDEO
        </span>
      </PageHeading>
      <div className="feed-toolbar">
        <div className="tabs" aria-label="视频排序">
          {sorts.map(([value, label]) => (
            <button
              key={value}
              aria-pressed={sort === value}
              className={sort === value ? "selected" : ""}
              onClick={() => navigate("home", { sort: value })}
            >
              {label}
            </button>
          ))}
        </div>
        <span className="toolbar-label">
          <Icon name="grid" />
          视频列表
        </span>
      </div>
      {!canLoad ? (
        <LoginRequired navigate={navigate} />
      ) : (
        <>
          {error && (
            <ErrorState
              message={error}
              retry={() =>
                void load(expired ? "" : items.length ? cursor : "", expired)
              }
            />
          )}{" "}
          {loading && !items.length ? (
            <Loading cards />
          ) : items.length ? (
            <>
              <VideoGrid
                videos={items}
                open={(id) => navigate("watch", { id: String(id) })}
              />
              {cursor ? (
                <Button
                  className="load-more"
                  variant="secondary"
                  disabled={loading}
                  onClick={() => void load(expired ? "" : cursor, expired)}
                >
                  {loading ? "正在加载…" : "加载更多"}
                </Button>
              ) : (
                <p className="list-end">已显示全部视频</p>
              )}
            </>
          ) : (
            !error && (
              <Empty
                title="暂无视频"
                body={
                  sort === "following"
                    ? "你关注的创作者暂未发布视频，去发现更多内容。"
                    : "视频发布后会显示在这里。"
                }
                action={sort === "following" ? "去发现" : "发布视频"}
                onAction={() =>
                  navigate(sort === "following" ? "home" : "publish")
                }
              />
            )
          )}
        </>
      )}
    </section>
  );
}

export function Collection({
  mode,
  tag,
  navigate,
  user,
}: Common & { mode: "liked" | "favorites" | "tag"; tag?: string }) {
  const videos = useResource<Video[]>(
    mode !== "tag"
      ? user
        ? mode === "favorites"
          ? "/me/favorites"
          : "/me/likes"
        : null
      : tag
        ? "/tags/" + encodeURIComponent(tag) + "/videos"
        : null,
  );
  if (mode !== "tag" && !user) return <LoginRequired navigate={navigate} />;
  return (
    <section>
      <PageHeading
        title={
          mode === "favorites"
            ? "我的收藏"
            : mode === "liked"
              ? "我的喜欢"
              : "#" + (tag || "话题")
        }
        description={
          mode === "favorites"
            ? "你收藏的视频。"
            : mode === "liked"
              ? "你点赞过的视频。"
              : "浏览此话题下的视频。"
        }
      />
      {videos.loading ? (
        <Loading cards />
      ) : videos.error ? (
        <ErrorState message={videos.error} retry={videos.reload} />
      ) : videos.data?.length ? (
        <VideoGrid
          videos={videos.data}
          open={(id) => navigate("watch", { id: String(id) })}
        />
      ) : (
        <Empty
          title={
            mode === "favorites"
              ? "暂无收藏的视频"
              : mode === "liked"
                ? "暂无喜欢的视频"
                : "暂无相关视频"
          }
          body={
            mode === "favorites"
              ? "收藏后，视频会显示在这里。"
              : mode === "liked"
                ? "点赞后，视频会显示在这里。"
                : "此话题下还没有视频。"
          }
          action="去发现"
          onAction={() => navigate("home")}
        />
      )}
    </section>
  );
}
