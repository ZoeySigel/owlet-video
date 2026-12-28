import type { User } from "./api";

export type View =
  | "home"
  | "watch"
  | "profile"
  | "account"
  | "publish"
  | "messages"
  | "notices"
  | "settings"
  | "liked"
  | "favorites"
  | "admin"
  | "tag";
export type Sort = "latest" | "hot" | "following" | "recommend";
export type Route = {
  view: View;
  id?: string;
  tag?: string;
  peer?: string;
  sort?: Sort;
};
export type Capabilities = { favorites: boolean; recommendation: boolean };
export type Common = {
  navigate: (view: View, params?: Record<string, string>) => void;
  alert: (message: string) => void;
  user: User | null;
  requireUser: () => boolean;
};
export const sorts: [Sort, string][] = [
  ["recommend", "为你推荐"],
  ["latest", "时间线"],
  ["hot", "热门"],
  ["following", "关注"],
];
export const titles: Record<View, string> = {
  home: "发现",
  watch: "视频",
  profile: "个人主页",
  account: "账号",
  publish: "发布视频",
  messages: "私信",
  notices: "通知",
  settings: "设置",
  liked: "我的喜欢",
  favorites: "我的收藏",
  admin: "管理后台",
  tag: "话题",
};
// IDs become individual API path segments, never arbitrary query text.
function positiveID(value: string | null) {
  return value && /^[1-9][0-9]*$/.test(value) ? value : undefined;
}

export function privateFeed(sort?: Sort) {
  return sort === "following" || sort === "recommend";
}

export function parseRoute(search: string): Route {
  const p = new URLSearchParams(search);
  const value = p.get("view") || "home";
  const sort = p.get("sort") as Sort;
  return {
    view: Object.hasOwn(titles, value) ? (value as View) : "home",
    id: positiveID(p.get("id")),
    tag: p.get("tag") || undefined,
    peer: positiveID(p.get("peer")),
    sort: sorts.some(([s]) => s === sort) ? sort : "latest",
  };
}
