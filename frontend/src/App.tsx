"use client";

import { useEffect, useRef, useState } from "react";
import { parseRoute, privateFeed, titles, type Capabilities, type Common, type Route, type View } from "./navigation";
import { Avatar, Button, Icon, Loading } from "./ui";
import { useResource } from "./useResource";
import { Account, Settings, useSession } from "./Account";
import { Home, Collection } from "./Feed";
import { Messages, Notices, useUnreadCount } from "./Inbox";
import { Profile } from "./Profile";
import { Watch } from "./Watch";
import Publish from "./Publish";
import Admin from "./Admin";

export default function App() {
  const [route, setRoute] = useState<Route>({ view: "home", sort: "latest" });
  const { user, ready, refreshUser, onLogout } = useSession();
  const capabilities = useResource<Capabilities>("/capabilities");
  const [routeReady, setRouteReady] = useState(false);
  const { noticeCount, refreshNotices } = useUnreadCount(user?.id);
  const [toast, setToast] = useState("");
  const toastTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  useEffect(() => {
    setRoute(parseRoute(window.location.search));
    setRouteReady(true);
    const onPop = () => setRoute(parseRoute(window.location.search));
    window.addEventListener("popstate", onPop);
    return () => {
      window.removeEventListener("popstate", onPop);
      if (toastTimer.current) clearTimeout(toastTimer.current);
    };
  }, []);
  useEffect(() => {
    document.title = `${titles[route.view]} · Owlet 视频`;
  }, [route.view]);
  const navigate: Common["navigate"] = (view, params = {}) => {
    const p = new URLSearchParams({ view, ...params });
    window.history.pushState(
      {},
      "",
      view === "home" && !Object.keys(params).length ? "/" : "/?" + p,
    );
    setRoute(parseRoute(window.location.search));
    window.scrollTo({ top: 0, behavior: "instant" });
  };
  const alert = (message: string) => {
    setToast(message);
    if (toastTimer.current) clearTimeout(toastTimer.current);
    toastTimer.current = setTimeout(() => setToast(""), 4200);
  };
  const requireUser = () => {
    if (user) return true;
    alert("请先登录后继续操作");
    navigate("account");
    return false;
  };
  const props = { navigate, alert, user, requireUser };
  const navItems: {
    label: string;
    icon: string;
    view: View;
    params?: Record<string, string>;
    active: boolean;
  }[] = [
    {
      label: "发现",
      icon: "grid",
      view: "home",
      active: route.view === "home" && route.sort !== "following",
    },
    {
      label: "关注",
      icon: "people",
      view: "home",
      params: { sort: "following" },
      active: route.view === "home" && route.sort === "following",
    },
    {
      label: "我的喜欢",
      icon: "heart",
      view: "liked",
      active: route.view === "liked",
    },
    ...(capabilities.data?.favorites
      ? [
          {
            label: "我的收藏",
            icon: "heart",
            view: "favorites" as View,
            active: route.view === "favorites",
          },
        ]
      : []),
    {
      label: "私信",
      icon: "message",
      view: "messages",
      active: route.view === "messages",
    },
    {
      label: "通知",
      icon: "bell",
      view: "notices",
      active: route.view === "notices",
    },
  ];
  return (
    <>
      <a className="skip-link" href="#main-content">
        跳到主要内容
      </a>
      <aside className="sidebar">
        <button
          className="brand"
          onClick={() => navigate("home")}
          aria-label="Owlet 首页"
        >
          <span className="brand-mark">
            <Icon name="play" />
          </span>
          <span className="brand-word">
            owlet<span className="brand-dot">®</span>
          </span>
        </button>
        <div className="sidebar-label">浏览视频</div>
        <nav className="main-nav" aria-label="主导航">
          {navItems.map((item) => (
            <button
              key={item.label}
              title={item.label}
              aria-label={item.label}
              aria-current={item.active ? "page" : undefined}
              className={item.active ? "active" : ""}
              onClick={() => navigate(item.view, item.params)}
            >
              <Icon name={item.icon} />
              <span>{item.label}</span>
              {item.view === "notices" && noticeCount > 0 && (
                <b className="badge">
                  {noticeCount > 99 ? "99+" : noticeCount}
                </b>
              )}
            </button>
          ))}
        </nav>
        <div className="sidebar-bottom">
          {user?.isAdmin && (
            <button className="settings-link" onClick={() => navigate("admin")}>
              <Icon name="settings" />
              <span>管理后台</span>
            </button>
          )}
          {user ? (
            <button
              className="sidebar-account"
              onClick={() => navigate("profile", { id: String(user.id) })}
            >
              <Avatar user={user} />
              <span>
                <strong>{user.username}</strong>
                <small>个人主页</small>
              </span>
            </button>
          ) : (
            <div className="sidebar-login">
              <p>
                登录后，关注创作者
                <br />
                并分享你的视频。
              </p>
              <Button onClick={() => navigate("account")}>登录 / 注册</Button>
            </div>
          )}
          <button
            className="settings-link"
            title="设置"
            aria-label="设置"
            onClick={() => navigate("settings")}
          >
            <Icon name="settings" />
            <span>设置</span>
          </button>
          <div className="sidebar-copyright">
            OWLET VIDEO © {new Date().getFullYear()}
          </div>
        </div>
      </aside>
      <header className="topbar">
        <div className="breadcrumb">
          <span>OWLET</span>
          <i>/</i>
          {route.view === "home" && route.sort === "following"
            ? "关注"
            : titles[route.view]}
        </div>
        <button className="mobile-brand" onClick={() => navigate("home")}>
          owlet®
        </button>
        <div className="header-actions">
          {user?.isAdmin && (
            <button
              className="icon-button"
              title="管理后台"
              aria-label="管理后台"
              onClick={() => navigate("admin")}
            >
              <Icon name="people" />
            </button>
          )}
          <Button variant="secondary" onClick={() => navigate("publish")}>
            <Icon name="plus" />
            发布<span className="desktop-word">视频</span>
          </Button>
          {user ? (
            <>
              <button
                className="icon-button header-settings"
                aria-label="设置"
                onClick={() => navigate("settings")}
              >
                <Icon name="settings" />
              </button>
              <button
                className="account-pill"
                aria-label="个人主页"
                onClick={() => navigate("profile", { id: String(user.id) })}
              >
                <Avatar user={user} />
                <span>{user.username}</span>
              </button>
            </>
          ) : (
            <Button onClick={() => navigate("account")}>登录</Button>
          )}
        </div>
      </header>
      <main id="main-content" tabIndex={-1} className="app-main">
        {!routeReady ||
        (!ready && !["home", "watch", "profile", "tag"].includes(route.view)) ||
        (!ready && route.view === "home" && privateFeed(route.sort)) ? (
          <Loading />
        ) : (
          <>
            {route.view === "home" && (
              <Home
                key={`${route.sort}-${privateFeed(route.sort) ? user?.id || "guest" : "public"}`}
                sort={route.sort || "latest"}
                {...props}
              />
            )}
            {route.view === "watch" && (
              <Watch key={route.id} id={route.id} capabilities={capabilities.data} {...props} />
            )}
            {route.view === "profile" && (
              <Profile key={route.id} id={route.id} {...props} />
            )}
            {route.view === "account" && (
              <Account onLogin={refreshUser} {...props} />
            )}
            {route.view === "publish" && (
              <Publish key={user?.id} user={user} navigate={navigate} alert={alert} />
            )}
            {route.view === "messages" && (
              <Messages
                key={`${route.peer || ""}-${user?.id || ""}`}
                peer={route.peer}
                {...props}
              />
            )}
            {route.view === "notices" && (
              <Notices key={user?.id} onRead={refreshNotices} {...props} />
            )}
            {route.view === "settings" && (
              <Settings key={user?.id} onLogout={onLogout} refreshUser={refreshUser} {...props} />
            )}
            {route.view === "admin" && (
              <Admin
                user={user}
                onLogin={() => navigate("account")}
                refreshUser={refreshUser}
                notify={alert}
              />
            )}
            {route.view === "liked" && <Collection key={`liked-${user?.id}`} mode="liked" {...props} />}
            {route.view === "favorites" && (
              <Collection key={`favorites-${user?.id}`} mode="favorites" {...props} />
            )}
            {route.view === "tag" && (
              <Collection
                key={route.tag}
                mode="tag"
                tag={route.tag}
                {...props}
              />
            )}
          </>
        )}
      </main>
      {toast && (
        <div className="toast" role="status">
          <Icon name="bell" />
          <span>{toast}</span>
          <button aria-label="关闭提示" onClick={() => setToast("")}>
            <Icon name="close" />
          </button>
        </div>
      )}
    </>
  );
}
