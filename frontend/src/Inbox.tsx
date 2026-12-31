import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { api, json, type Message, type Notice, type User } from "./api";
import type { Common } from "./navigation";
import type { ProfileData } from "./Profile";
import { Avatar, Button, Empty, ErrorState, Icon, Loading, LoginRequired, PageHeading, date, errorMessage } from "./ui";
import { useResource } from "./useResource";

export function useUnreadCount(userID?: number) {
  const [unread, setUnread] = useState<{ owner: number; count: number } | null>(null);
  const current = useRef<AbortController | null>(null);
  const refreshNotices = useCallback(() => {
    if (!userID) return;
    current.current?.abort();
    const controller = new AbortController();
    current.current = controller;
    const { signal } = controller;
    void api<{ count: number }>("/notifications/unread", { signal })
      .then(({ count }) => {
        if (!signal.aborted) setUnread({ owner: userID, count });
      })
      .catch(() => {}); // The next stream heartbeat repairs transient failures.
  }, [userID]);
  useEffect(() => {
    setUnread(null);
    if (!userID) return;
    refreshNotices();
    const stream = new EventSource("/api/v1/notifications/stream", { withCredentials: true });
    stream.addEventListener("notification", refreshNotices);
    return () => {
      current.current?.abort();
      stream.close();
    };
  }, [userID, refreshNotices]);
  return { noticeCount: unread && unread.owner === userID ? unread.count : 0, refreshNotices };
}

type MessagePage = { items: Message[]; nextCursor: string };

export function Messages({ peer, navigate, user, alert }: Common & { peer?: string }) {
  const contacts = useResource<User[]>(user ? "/messages" : null);
  const following = useResource<User[]>(
    user ? "/users/" + user.id + "/following" : null,
  );
  const peerUser = useResource<ProfileData>(
    user && peer ? "/users/" + peer : null,
  );
  const historyPath = user && peer ? `/messages/${peer}/history` : null;
  const thread = useResource<MessagePage>(historyPath);
  const [text, setText] = useState("");
  const [sending, setSending] = useState(false);
  const [sent, setSent] = useState<Message[]>([]);
  const [older, setOlder] = useState<"idle" | "loading" | "failed">("idle");
  const pending = useRef<AbortController | null>(null);
  const list = useRef<HTMLDivElement>(null);
  const distance = useRef<number | null>(null);
  const history = thread.data?.items ?? [];
  const cursor = thread.data?.nextCursor;

  // App keys this component by both viewer and peer.
  useEffect(() => () => pending.current?.abort(), []);
  useLayoutEffect(() => {
    const el = list.current;
    if (!el || !thread.data) return;
    el.scrollTop = el.scrollHeight - (distance.current ?? 0);
    distance.current = null;
  }, [thread.data, sent]);

  const loadOlder = async () => {
    if (!historyPath || !cursor || pending.current) return;
    const request = new AbortController();
    pending.current = request;
    setOlder("loading");
    try {
      const page = await api<MessagePage>(
        historyPath + "?before=" + encodeURIComponent(cursor),
        { signal: request.signal },
      );
      if (request.signal.aborted) return;
      // Measure after the read so scrolling or sending while waiting is safe.
      const el = list.current;
      if (el) distance.current = el.scrollHeight - el.scrollTop;
      thread.setData((old) => old && ({
        items: [...page.items, ...old.items],
        nextCursor: page.nextCursor,
      }));
      setOlder("idle");
    } catch {
      if (!request.signal.aborted) setOlder("failed");
    } finally {
      pending.current = null;
    }
  };
  if (!user) return <LoginRequired navigate={navigate} />;
  const seen = new Set<number>();
  const people = [
    ...(contacts.data || []),
    ...(following.data || []),
    ...(peerUser.data ? [peerUser.data.user] : []),
  ].filter((person) => {
    if (seen.has(person.id)) return false;
    seen.add(person.id);
    return true;
  });
  const send = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!peer || !text.trim() || sending) return;
    setSending(true);
    try {
      const m = await api<Message>("/messages/" + peer, {
        method: "POST",
        body: json({ body: text }),
      });
      distance.current = null;
      setSent((old) => [...old, m]);
      setText("");
    } catch (err) {
      alert(errorMessage(err));
    } finally {
      setSending(false);
    }
  };
  return (
    <section>
      <PageHeading title="私信" description="与关注的用户保持联系。" />
      <div className={`messages-layout ${peer ? "has-peer" : ""}`}>
        <aside>
          <div className="panel-title">
            <Icon name="people" />
            联系人
          </div>
          {contacts.loading || following.loading ? (
            <Loading />
          ) : (
            <>
              {(contacts.error || following.error) && (
                <ErrorState
                  message="联系人加载失败"
                  retry={() => {
                    contacts.reload();
                    following.reload();
                  }}
                />
              )}
              <div className="contact-list">
                {people.length
                  ? people.map((u) => (
                      <button
                        className={peer === String(u.id) ? "selected" : ""}
                        key={u.id}
                        onClick={() =>
                          navigate("messages", { peer: String(u.id) })
                        }
                      >
                        <Avatar user={u} />
                        <span>{u.username}</span>
                      </button>
                    ))
                  : !contacts.error &&
                    !following.error && (
                      <p className="subtle">
                        暂无联系人，可从用户主页发起私信。
                      </p>
                    )}
              </div>
            </>
          )}
        </aside>
        <section className="message-thread">
          <div className="thread-head">
            <button
              className="icon-button mobile-back"
              aria-label="返回联系人"
              onClick={() => navigate("messages")}
            >
              <Icon name="arrow" />
            </button>
            {peer
              ? people.find((u) => String(u.id) === peer)?.username ||
                "私信会话"
              : "选择联系人"}
          </div>
          <div className="thread-list" ref={list}>
            {cursor && (
              <Button
                variant="ghost"
                className="thread-older"
                onClick={loadOlder}
                disabled={older === "loading"}
              >
                {older === "failed" ? "加载失败，点击重试" :
                  older === "loading" ? "加载中…" : "加载更早消息"}
              </Button>
            )}
            {peer ? (
              thread.loading ? (
                <Loading />
              ) : thread.error ? (
                <ErrorState message={thread.error} retry={thread.reload} />
              ) : history.length || sent.length ? (
                // History only prepends and local sends only append. Positions
                // relative to their boundary stay unique even for BIGINT IDs.
                [...history, ...sent].map((m, i) => (
                  <div
                    key={i - history.length}
                    className={
                      "bubble " + (m.senderId === user.id ? "mine" : "")
                    }
                  >
                    {m.body}
                    <time>{date(m.createdAt)}</time>
                  </div>
                ))
              ) : (
                <div className="quiet-state">
                  <Icon name="message" />
                  <p>暂无消息</p>
                  <span>发送消息开始聊天。</span>
                </div>
              )
            ) : (
              <div className="quiet-state">
                <Icon name="message" />
                <p>你的私信</p>
                <span>选择联系人查看对话。</span>
              </div>
            )}
          </div>
          <form onSubmit={send}>
            <label className="sr-only" htmlFor="message">
              消息内容
            </label>
            <input
              id="message"
              value={text}
              maxLength={2000}
              disabled={!peer}
              onChange={(e) => setText(e.target.value)}
              placeholder="输入消息…"
            />
            <Button
              type="submit"
              disabled={
                !peer ||
                !text.trim() ||
                sending ||
                thread.loading ||
                !!thread.error
              }
            >
              {sending ? "发送中…" : "发送"}
            </Button>
          </form>
        </section>
      </div>
    </section>
  );
}

export function Notices({
  user,
  navigate,
  alert,
  onRead,
}: Common & { onRead: () => void }) {
  const notices = useResource<Notice[]>(user ? "/notifications" : null);
  const [busy, setBusy] = useState(false);
  const read = async (id?: number) => {
    setBusy(true);
    try {
      await api("/notifications/read", {
        method: "PATCH",
        body: json(id ? { id } : {}),
      });
      notices.setData((list) =>
        (list || []).map((n) =>
          !id || n.id === id ? { ...n, readAt: new Date().toISOString() } : n,
        ),
      );
      onRead();
      return true;
    } catch (e) {
      alert(errorMessage(e));
      return false;
    } finally {
      setBusy(false);
    }
  };
  if (!user) return <LoginRequired navigate={navigate} />;
  return (
    <section>
      <PageHeading title="通知" description="查看点赞、评论和新增关注。">
        <Button
          variant="secondary"
          disabled={busy || !notices.data?.some((n) => !n.readAt)}
          onClick={() => void read()}
        >
          <Icon name="check" />
          全部已读
        </Button>
      </PageHeading>
      {notices.loading ? (
        <Loading />
      ) : notices.error ? (
        <ErrorState message={notices.error} retry={notices.reload} />
      ) : notices.data?.length ? (
        <div className="notice-list">
          {notices.data.map((n) => (
            <button
              key={n.id}
              disabled={busy}
              className={!n.readAt ? "unread" : ""}
              onClick={async () => {
                if (!n.readAt && !(await read(n.id))) return;
                if (n.videoId) navigate("watch", { id: String(n.videoId) });
                else navigate("profile", { id: String(n.actorId) });
              }}
            >
              <span className="notice-symbol">
                <Icon
                  name={
                    n.kind.includes("like")
                      ? "heart"
                      : n.kind.includes("comment")
                        ? "message"
                        : "people"
                  }
                />
              </span>
              <span className="notice-copy">
                <strong>{n.body}</strong>
                <time>{date(n.createdAt)}</time>
              </span>
              {!n.readAt && <span className="unread-label">未读</span>}
            </button>
          ))}
        </div>
      ) : (
        <Empty
          title="暂无通知"
          body="收到点赞、评论或关注后，会在这里通知你。"
        />
      )}
    </section>
  );
}
