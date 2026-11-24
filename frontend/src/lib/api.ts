// Same-origin API client. Caddy serves the frontend and /api/* from one origin,
// which the OAuth cookies (SameSite=Lax) require.
export type Session = { access_token: string; refresh_token: string; user?: { email?: string; name?: string; display_name?: string } };

const KEY = "sat.session";

export function getSession(): Session | null {
  try {
    return JSON.parse(localStorage.getItem(KEY) ?? "null");
  } catch {
    return null;
  }
}
export function setSession(s: Session | null) {
  try {
    if (s) localStorage.setItem(KEY, JSON.stringify(s));
    else localStorage.removeItem(KEY);
  } catch {
    /* storage blocked: the session lasts until reload */
  }
}

export class ApiError extends Error {
  constructor(public status: number, message: string, public code?: string) {
    super(message);
  }
}

// The login a token belongs to. Read only to decide whether a request may be replayed: the server verifies tokens.
function subject(token?: string): string | undefined {
  try {
    return JSON.parse(atob(token!.split(".")[1]!.replace(/-/g, "+").replace(/_/g, "/"))).sub;
  } catch {
    return undefined;
  }
}
const sameLogin = (a?: string, b?: string) => !!subject(a) && subject(a) === subject(b);

let refreshing: Promise<boolean> | null = null;
function refresh(): Promise<boolean> {
  refreshing ??= (async () => {
    const s = getSession();
    if (!s?.refresh_token) return false;
    const r = await fetch("/api/auth/v1/refresh", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ refresh_token: s.refresh_token }),
    });
    if (!r.ok) return false;
    const fresh = await r.json();
    const current = getSession()?.access_token;
    // Signed out or replaced while this ran: its answer must not overwrite what is there now.
    if (current !== s.access_token) return sameLogin(s.access_token, current);
    setSession({ ...s, ...fresh });
    return true;
  })().finally(() => (refreshing = null));
  return refreshing;
}

export async function api<T>(path: string, init: RequestInit = {}, retry = true, clearOn401 = true): Promise<T> {
  const headers = new Headers(init.headers);
  const token = getSession()?.access_token;
  // A response can arrive after a newer request has already replaced the session this one was sent with.
  const superseded = () => getSession()?.access_token !== token;
  if (token) headers.set("Authorization", `Bearer ${token}`);
  // A FormData body needs the browser's own multipart Content-Type (it carries the boundary).
  if (init.body && !(init.body instanceof FormData) && !headers.has("Content-Type")) headers.set("Content-Type", "application/json");

  const res = await fetch(path, { ...init, headers });
  // Superseded within the same login: retry on the current token rather than refresh (and rotate) it away.
  // A different login's session must never run this request.
  if (res.status === 401 && retry && (superseded() ? sameLogin(token, getSession()?.access_token) : await refresh())) return api<T>(path, init, false, clearOn401);
  if (res.status === 401 && clearOn401 && !superseded()) setSession(null);
  if (!res.ok) {
    const body = await res.json().catch(() => ({}));
    throw new ApiError(res.status, body.message ?? body.error ?? body.code ?? `Request failed (${res.status})`, body.code);
  }
  return res.status === 204 ? (undefined as T) : res.json();
}

export async function exchangeCode(code: string): Promise<Session> {
  const r = await fetch("/api/auth/v1/oauth/exchange", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ code }),
  });
  if (!r.ok) throw new ApiError(r.status, "Sign-in link expired. Try again.");
  const s: Session = await r.json();
  setSession(s);
  return s;
}

export const GOOGLE_SIGN_IN = "/api/auth/v1/oauth/google";

export type EventItem = { id: string; name: string; photo_count: number; created_at: string; cover_url?: string };
export type Photo = { id: string; status: string; url: string; thumbnail_url?: string; failure_code?: string };

export const EVENTS_PAGE = 100;
export const PHOTOS_PAGE = 200;

// Puts a fetched page over rows [offset, offset + replacing). The list can shift between requests,
// so a row already shown outside that range is dropped rather than shown twice.
export function placePage<T extends { id: string }>(rows: T[], page: T[], offset: number, replacing = 0): T[] {
  const before = rows.slice(0, offset);
  const after = rows.slice(offset + replacing);
  const shown = new Set([...before, ...after].map((r) => r.id));
  return [...before, ...page.filter((r) => !shown.has(r.id)), ...after];
}

export const listEvents = (q = "", offset = 0) =>
  api<{ events: EventItem[]; total: number }>(
    `/api/events/v1/?limit=${EVENTS_PAGE}&offset=${offset}${q ? `&q=${encodeURIComponent(q)}` : ""}`,
  );
export const getLimits = () => api<{ max_upload_bytes: number; max_upload_batch: number }>("/api/events/v1/limits");
export const getEvent = (id: string) => api<EventItem>(`/api/events/v1/${id}`);
export const listMyPhotos = (id: string, offset = 0) =>
  api<{ photos: Photo[]; total: number }>(`/api/events/v1/${id}/photos?mine=true&limit=${PHOTOS_PAGE}&offset=${offset}`);

// Face-recognition API. getMyFace rejects with a 404 ApiError until a face is registered.
// A 401 here must not end the sign-in: the face API can reject a token the auth service still honours.
export const getMyFace = () => api<unknown>("/api/faces/me", {}, true, false);
export const registerFace = (file: File) => {
  const body = new FormData();
  body.set("image", file);
  return api<unknown>("/api/faces/register", { method: "POST", body });
};
