import { useCallback, useEffect, useRef, useState } from "react";
import { api, bindViewer, json, type User } from "./api";
import { type Common } from "./navigation";
import { Avatar, Button, ErrorState, Icon, LoginRequired, PageHeading, errorMessage } from "./ui";

export function useSession() {
  const [user, setUser] = useState<User | null>(null);
  const [ready, setReady] = useState(false);
  const current = useRef<AbortController | null>(null);
  const onLogout = useCallback(() => {
    current.current?.abort();
    bindViewer();
    setUser(null);
  }, []);
  const refreshUser = useCallback(async () => {
    current.current?.abort();
    const controller = new AbortController();
    current.current = controller;
    const { signal } = controller;
    try {
      const account = await api<User>("/auth/me", { signal });
      if (!signal.aborted) {
        bindViewer(account.id);
        setUser(account);
      }
    } catch {
      if (!signal.aborted) {
        bindViewer();
        setUser(null);
      }
    } finally {
      if (!signal.aborted) setReady(true);
    }
  }, []);
  useEffect(() => {
    void refreshUser();
    return () => current.current?.abort();
  }, [refreshUser]);
  return { user, ready, refreshUser, onLogout };
}

export function Account({
  navigate,
  alert,
  onLogin,
}: Common & { onLogin: () => Promise<void> }) {
  const [mode, setMode] = useState<"login" | "register">("login");
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [invite, setInvite] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (busy) return;
    setBusy(true);
    setError("");
    try {
      await api<User>("/auth/" + mode, {
        method: "POST",
        body: json({ username, password, invite }),
      });
      await onLogin();
      alert(mode === "login" ? "登录成功" : "账号已创建");
      navigate("home");
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <section className="account-page">
      <div className="account-window">
        <div className="panel-title">
          <Icon name="video" />
          OWLET / 账号
          <span className="window-lights" aria-hidden="true">
            — □
          </span>
        </div>
        <div className="account-content">
          <div className="account-logo">
            owlet<span>®</span>
          </div>
          <h1>{mode === "login" ? "登录 Owlet" : "创建账号"}</h1>
          <p>
            {mode === "login"
              ? "登录后即可点赞、评论和发布视频。"
              : "使用一次性邀请码注册 Owlet。"}
          </p>
          <form onSubmit={submit}>
            {error && <ErrorState message={error} />}
            <label>
              用户名
              <input
                required
                minLength={3}
                maxLength={40}
                autoComplete="username"
                value={username}
                onChange={(e) => setUsername(e.target.value)}
                placeholder="输入用户名"
              />
            </label>
            <label>
              密码
              <input
                required
                type="password"
                minLength={mode === "register" ? 12 : 1}
                autoComplete={
                  mode === "register" ? "new-password" : "current-password"
                }
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                placeholder={mode === "register" ? "至少 12 位" : "输入密码"}
              />
            </label>
            {mode === "register" && (
              <label>
                邀请码
                <input
                  required
                  value={invite}
                  onChange={(e) => setInvite(e.target.value)}
                  placeholder="输入管理员提供的邀请码"
                />
              </label>
            )}
            <Button type="submit" disabled={busy}>
              {busy ? "处理中…" : mode === "login" ? "登录" : "创建账号"}
            </Button>
          </form>
          <button
            className="swap-mode"
            disabled={busy}
            onClick={() => {
              setMode(mode === "login" ? "register" : "login");
              setError("");
            }}
          >
            {mode === "login" ? "有邀请码？创建账号" : "已有账号？登录"}
          </button>
        </div>
        <div className="window-status">
          <span className="status-dot" />
          OWLET VIDEO
        </div>
      </div>
    </section>
  );
}

export function Settings({
  user,
  navigate,
  alert,
  refreshUser,
  onLogout,
}: Common & { refreshUser: () => Promise<void>; onLogout: () => void }) {
  const [bio, setBio] = useState(user?.bio || "");
  const [username, setUsername] = useState(user?.username || "");
  const [oldPassword, setOld] = useState("");
  const [newPassword, setNew] = useState("");
  const [busy, setBusy] = useState(false);
  if (!user) return <LoginRequired navigate={navigate} />;
  const run = async (work: () => Promise<void>) => {
    setBusy(true);
    try {
      await work();
    } catch (e) {
      alert(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <section>
      <PageHeading title="设置" description="管理个人资料和账号安全。" />
      <div className="settings-grid">
        <section className="panel">
          <div className="panel-title">
            <Icon name="people" />
            个人资料
          </div>
          <form
            className="panel-body"
            onSubmit={(e) => {
              e.preventDefault();
              void run(async () => {
                await api("/me", {
                  method: "PATCH",
                  body: json({ bio, username: username === user.username ? undefined : username }),
                });
                await refreshUser();
                alert("资料已保存");
              });
            }}
          >
            <div className="settings-avatar">
              <Avatar user={user} />
              <label>
                更换头像
                <input
                  disabled={busy}
                  type="file"
                  accept="image/png,image/jpeg,image/webp"
                  onChange={(e) => {
                    const file = e.target.files?.[0];
                    if (!file) return;
                    void run(async () => {
                      const form = new FormData();
                      form.set("file", file);
                      await api("/me/avatar", { method: "POST", body: form });
                      await refreshUser();
                      alert("头像已更新");
                    });
                  }}
                />
              </label>
            </div>
            <label>
              用户名
              <input
                required
                minLength={3}
                maxLength={40}
                value={username}
                onChange={(e) => setUsername(e.target.value)}
              />
            </label>
            <label>
              简介
              <textarea
                maxLength={500}
                value={bio}
                onChange={(e) => setBio(e.target.value)}
                placeholder="介绍一下自己"
              />
            </label>
            <Button type="submit" disabled={busy}>
              保存资料
            </Button>
          </form>
        </section>
        <section className="panel">
          <div className="panel-title">
            <Icon name="settings" />
            账号安全
          </div>
          <form
            className="panel-body"
            onSubmit={(e) => {
              e.preventDefault();
              void run(async () => {
                await api("/auth/password", {
                  method: "PATCH",
                  body: json({ oldPassword, newPassword }),
                });
                setOld("");
                setNew("");
                onLogout();
                navigate("account");
                alert("密码已更新，请重新登录");
              });
            }}
          >
            <label>
              当前密码
              <input
                required
                type="password"
                autoComplete="current-password"
                value={oldPassword}
                onChange={(e) => setOld(e.target.value)}
              />
            </label>
            <label>
              新密码
              <input
                required
                type="password"
                autoComplete="new-password"
                minLength={12}
                value={newPassword}
                onChange={(e) => setNew(e.target.value)}
                placeholder="至少 12 位"
              />
            </label>
            <Button type="submit" variant="secondary" disabled={busy}>
              修改密码
            </Button>
            <hr />
            <p className="subtle">退出后仍可浏览公开视频。</p>
            <Button
              variant="ghost"
              disabled={busy}
              onClick={() =>
                void run(async () => {
                  await api("/auth/logout", { method: "POST" });
                  onLogout();
                  navigate("home");
                })
              }
            >
              退出登录
            </Button>
          </form>
        </section>
      </div>
    </section>
  );
}
