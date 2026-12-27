export type User = { id: number; username: string; bio: string; avatarUrl: string; createdAt: string; isAdmin?: boolean };
export type Video = { id: number; userId: number; author: User; title: string; description: string; playUrl: string; coverUrl: string; likesCount: number; commentsCount: number; favoritesCount?: number; popularity: number; publishedAt: string };
export type Comment = { id: number; userId: number; author: User; videoId: number; body: string; createdAt: string };
export type Message = { id: number; senderId: number; recipientId: number; body: string; createdAt: string };
export type Notice = { id: number; userId: number; actorId: number; videoId?: number; kind: string; body: string; readAt?: string; createdAt: string };
export type Feed = { items: Video[]; nextCursor: string };

const prefix = '/api/v1';
let refreshPromise: Promise<boolean> | null = null;

// Only public resources can survive a page unmount. Private messages, account
// state, likes and following feeds always go through the authenticated API.
const publicCache = new Map<string, { value: unknown; expires: number }>();
const publicRequests = new Map<string, Promise<unknown>>();

function publicPath(path: string): boolean {
  if (path === "/capabilities") return true;
  if (/^\/videos\/[0-9]+(?:\/comments)?$/.test(path)) return true;
  if (/^\/users\/[0-9]+(?:\/videos|\/followers|\/following)?$/.test(path)) return true;
  if (/^\/tags\/[^/?]+\/videos$/.test(path)) return true;
  return /^\/videos\?sort=(latest|hot)(?:&cursor=[^&]+)?$/.test(path);
}
export function clearPublicCache() {
  publicCache.clear();
  publicRequests.clear();
}
function rememberPublic(path: string, value: unknown) {
  publicCache.delete(path);
  publicCache.set(path, { value, expires: Date.now() + 15000 });
  if (publicCache.size > 64) publicCache.delete(publicCache.keys().next().value!);
}
export function cachedPublic<T>(path: string | null): T | null {
  if (!path || !publicPath(path)) return null;
  const entry = publicCache.get(path);
  if (!entry) return null;
  if (entry.expires <= Date.now()) { publicCache.delete(path); return null; }
  publicCache.delete(path);
  publicCache.set(path, entry);
  return entry.value as T;
}
export function rememberVideo(video: Video) { rememberPublic(`/videos/${video.id}`, video); }
export function readResource<T>(path: string, fresh = false, signal?: AbortSignal): Promise<T> {
  // Private reads have a single owner. A public request may outlive one of
  // several consumers, so unmounting that consumer must not cancel the rest.
  if (!publicPath(path)) return api<T>(path, { signal });
  if (fresh) {
    publicCache.delete(path);
    publicRequests.delete(path);
  }
  const cached = cachedPublic<T>(path);
  if (cached !== null) return Promise.resolve(cached);
  const pending = publicRequests.get(path);
  if (pending) return pending as Promise<T>;
  if (publicRequests.size >= 64) return api<T>(path, { signal });
  const request = api<T>(path).then(value => {
    if (publicRequests.get(path) === request) rememberPublic(path, value);
    return value;
  }).finally(() => {
    if (publicRequests.get(path) === request) publicRequests.delete(path);
  });
  publicRequests.set(path, request);
  return request;
}

// Refresh rotates the cookie. Bootstrap, JSON requests and XHR uploads must
// share the same attempt, including 401s that arrive just after it succeeded.
let tokenVersion = 0;
let accountVersion = 0;
let changingAccount = false;
let viewer: number | undefined;

export function bindViewer(id?: number) {
  if (viewer !== id) accountVersion++;
  viewer = id;
}
export function sessionSnapshot() {
  return { tokenVersion, accountVersion, viewer };
}

export function refreshSession(sent: ReturnType<typeof sessionSnapshot>): Promise<boolean> {
  if (changingAccount || sent.accountVersion !== accountVersion) return Promise.resolve(false);
  if (sent.tokenVersion !== tokenVersion) return Promise.resolve(true);
  refreshPromise ??= fetch(prefix + '/auth/refresh', {
    method: 'POST', credentials: 'same-origin', signal: AbortSignal.timeout(30000),
  }).then(r => {
    if (r.ok) tokenVersion++;
    return r.ok;
  }).finally(() => { refreshPromise = null; });
  return refreshPromise;
}

function publicRead(path: string, method = 'GET') {
  return method.toUpperCase() === 'GET' && publicPath(path);
}

function invalidatesPublicContent(path: string, method = 'GET') {
  if (['GET', 'HEAD'].includes(method.toUpperCase())) return false;
  return !['/video-view-events', '/playback-qos-reports', '/notifications/read'].includes(path);
}

export async function api<T>(path: string, init: RequestInit = {}): Promise<T> {
  const boundary = /^\/auth\/(login|register|logout|password)$/.test(path);
  const invalidate = invalidatesPublicContent(path, init.method);
  if (changingAccount && !publicRead(path, init.method)) throw new Error('service_busy');
  if (boundary) changingAccount = true;
  if (invalidate) clearPublicCache();
  try {
    // A refresh response must never replace a newer login/logout cookie.
    if (boundary && refreshPromise) await refreshPromise.catch(() => false);
    const result = await request<T>(path, init);
    if (boundary) {
      accountVersion++;
      viewer = undefined;
    }
    return result;
  } finally {
    if (boundary) changingAccount = false;
    if (invalidate) clearPublicCache();
  }
}

async function request<T>(path: string, init: RequestInit): Promise<T> {
  const sent = sessionSnapshot();
  const anonymous = publicRead(path, init.method);
  const headers = new Headers(init.headers);
  if (init.body && !(init.body instanceof FormData) && !(init.body instanceof Blob)) headers.set('Content-Type', 'application/json');
  // Cookies are shared across tabs. Pin private operations and their retries
  // to the account visible when the request was created.
  if (sent.viewer && !anonymous) headers.set('X-Owlet-Viewer', String(sent.viewer));
  // The public cache is shared across viewers. An expired or revoked cookie
  // must not turn an anonymous timeline/tag request into a failed login.
  const send = () => fetch(prefix + path, {
    ...init, headers, credentials: anonymous ? 'omit' : 'same-origin',
  });
  let response = await send();
  if (!anonymous && response.status === 401 && (path === '/auth/me' || !path.startsWith('/auth/'))) {
    init.signal?.throwIfAborted();
    if (await refreshSession(sent)) {
      init.signal?.throwIfAborted();
      if (sent.accountVersion !== accountVersion || changingAccount) throw new Error('invalid_session');
      response = await send();
    }
  }
  if (!response.ok) {
    let code = `HTTP ${response.status}`;
    try { code = (await response.json()).error || code; } catch { /* network body */ }
    throw new Error(code);
  }
  const value = response.status === 204 ? undefined : await response.json();
  if (sent.accountVersion !== accountVersion && !anonymous) throw new Error('invalid_session');
  return value as T;
}

export const json = (value: unknown) => JSON.stringify(value);
