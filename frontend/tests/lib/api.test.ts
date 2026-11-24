import { afterEach, beforeEach, expect, mock, test } from "bun:test";
import { api, ApiError, getMyFace, getSession, listEvents, listMyPhotos, registerFace, setSession } from "../../src/lib/api";

const realFetch = globalThis.fetch;
let fetchMock: ReturnType<typeof mock>;
const respond = (...responses: Response[]) => {
  fetchMock = mock(async () => responses.shift() ?? new Response(null, { status: 500 }));
  globalThis.fetch = fetchMock as unknown as typeof fetch;
};
const auth = (call: number) => new Headers(fetchMock.mock.calls[call]![1]?.headers).get("Authorization");

beforeEach(() => setSession({ access_token: "old", refresh_token: "r1" }));
afterEach(() => {
  globalThis.fetch = realFetch;
});

test("sends the access token as a Bearer header", async () => {
  respond(Response.json({ ok: true }));
  expect(await api<{ ok: boolean }>("/api/x")).toEqual({ ok: true });
  expect(auth(0)).toBe("Bearer old");
});

test("a 401 refreshes once and retries with the new token", async () => {
  respond(
    new Response(null, { status: 401 }),
    Response.json({ access_token: "new", refresh_token: "r2" }),
    Response.json({ ok: true }),
  );
  expect(await api<{ ok: boolean }>("/api/x")).toEqual({ ok: true });
  expect(fetchMock).toHaveBeenCalledTimes(3);
  const [url, init] = fetchMock.mock.calls[1]!;
  expect(url).toBe("/api/auth/v1/refresh");
  expect(init.method).toBe("POST");
  expect(JSON.parse(init.body)).toEqual({ refresh_token: "r1" });
  expect(auth(2)).toBe("Bearer new");
  expect(getSession()?.refresh_token).toBe("r2");
});

test("a failed refresh clears the session", async () => {
  respond(new Response(null, { status: 401 }), new Response(null, { status: 401 }));
  const err = (await api("/api/x").catch((e) => e)) as ApiError;
  expect(err).toBeInstanceOf(ApiError);
  expect(err.status).toBe(401);
  expect(fetchMock).toHaveBeenCalledTimes(2);
  expect(getSession()).toBeNull();
});

test("getMyFace keeps the session on a 401", async () => {
  respond(new Response(null, { status: 401 }), new Response(null, { status: 401 }));
  expect(((await getMyFace().catch((e) => e)) as ApiError).status).toBe(401);
  expect(getSession()).not.toBeNull();
});

test("a 401 for the current session still clears it, even after a refresh and a second 401", async () => {
  respond(
    new Response(null, { status: 401 }),
    Response.json({ access_token: "new", refresh_token: "r2" }),
    new Response(null, { status: 401 }),
  );
  const err = (await api("/api/x").catch((e) => e)) as ApiError;
  expect(err.status).toBe(401);
  expect(fetchMock).toHaveBeenCalledTimes(3); // request, refresh, retry
  expect(auth(2)).toBe("Bearer new");
  expect(getSession()).toBeNull();
});

// A token carrying the login it belongs to; `n` tells one refresh of that login from the next.
const jwt = (sub: string, n = 0) => `h.${btoa(JSON.stringify({ sub, n })).replace(/=+$/, "")}.s`;

test("a stale 401 retries on the current token after any number of refreshes of the same login", async () => {
  setSession({ access_token: jwt("u1", 1), refresh_token: "r1" });
  let release!: (r: Response) => void;
  let refreshes = 0;
  const seen: { url: string; auth: string | null }[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    seen.push({ url, auth: new Headers(init?.headers).get("Authorization") });
    if (url === "/api/auth/v1/refresh") return Response.json({ access_token: jwt("u1", 1 + ++refreshes), refresh_token: `r${refreshes + 1}` });
    const tries = seen.filter((c) => c.url === url).length;
    if (url === "/api/older" && tries === 1) return new Promise<Response>((r) => (release = r));
    if (url !== "/api/older" && tries === 1) return new Response(null, { status: 401 });
    return Response.json({ ok: true });
  }) as unknown as typeof fetch;
  const older = api<{ ok: boolean }>("/api/older");
  await api("/api/second");
  await api("/api/third");
  release(new Response(null, { status: 401 }));
  expect(await older).toEqual({ ok: true });
  expect(refreshes).toBe(2); // a third refresh would rotate the current token away
  expect(seen.at(-1)).toEqual({ url: "/api/older", auth: `Bearer ${jwt("u1", 3)}` });
  expect(getSession()?.access_token).toBe(jwt("u1", 3));
});

test("a stale 401 is never replayed under a different login", async () => {
  setSession({ access_token: jwt("u1"), refresh_token: "r1" });
  let release!: (r: Response) => void;
  const calls: string[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    calls.push(String(input));
    return new Promise<Response>((r) => (release = r));
  }) as unknown as typeof fetch;
  const older = api("/api/x", { method: "DELETE" }).catch((e) => e); // sent by the first account
  setSession({ access_token: jwt("u2"), refresh_token: "r9" });
  release(new Response(null, { status: 401 }));
  expect(((await older) as ApiError).status).toBe(401);
  expect(calls).toEqual(["/api/x"]);
  expect(getSession()?.access_token).toBe(jwt("u2"));
});

test("signing out during a refresh doesn't bring the session back", async () => {
  setSession({ access_token: jwt("u1"), refresh_token: "r1" });
  let finish!: (r: Response) => void;
  const calls: string[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    const url = String(input);
    calls.push(url);
    return url === "/api/auth/v1/refresh" ? new Promise<Response>((r) => (finish = r)) : new Response(null, { status: 401 });
  }) as unknown as typeof fetch;
  const request = api("/api/x").catch((e) => e);
  while (!finish) await Promise.resolve();
  setSession(null);
  finish(Response.json({ access_token: jwt("u1", 2), refresh_token: "r2" }));
  expect(((await request) as ApiError).status).toBe(401);
  expect(getSession()).toBeNull();
  expect(calls.filter((c) => c === "/api/x")).toHaveLength(1);
});

test("a refresh that finishes after another account signed in leaves that account alone", async () => {
  setSession({ access_token: jwt("u1"), refresh_token: "r1" });
  let finish!: (r: Response) => void;
  globalThis.fetch = mock(async (input: RequestInfo | URL) =>
    String(input) === "/api/auth/v1/refresh" ? new Promise<Response>((r) => (finish = r)) : new Response(null, { status: 401 }),
  ) as unknown as typeof fetch;
  const request = api("/api/x").catch((e) => e);
  while (!finish) await Promise.resolve();
  setSession({ access_token: jwt("u2"), refresh_token: "r9" });
  finish(Response.json({ access_token: jwt("u1", 2), refresh_token: "r2" }));
  await request;
  expect(getSession()).toEqual({ access_token: jwt("u2"), refresh_token: "r9" });
});

test("a 204 resolves to undefined", async () => {
  respond(new Response(null, { status: 204 }));
  expect(await api("/api/x", { method: "DELETE" })).toBeUndefined();
});

test("the error body's message surfaces in ApiError", async () => {
  respond(Response.json({ error: "conflict", message: "Event name taken" }, { status: 409 }));
  const err = (await api("/api/x").catch((e) => e)) as ApiError;
  expect(err).toBeInstanceOf(ApiError);
  expect(err.status).toBe(409);
  expect(err.message).toBe("Event name taken");
});

test("api: a non-JSON error with an empty statusText (HTTP/2) still has a message", async () => {
  respond(new Response("<html>Bad Gateway</html>", { status: 502, statusText: "" }));
  const err = (await api("/api/x").catch((e) => e)) as ApiError;
  expect(err.status).toBe(502);
  expect(err.message).toBe("Request failed (502)");
});

// --- FormData bodies, error codes, face API ---

// Returns the recorded [url, init] pairs.
function serve(res: () => Response) {
  const fn = mock(async (_url: RequestInfo | URL, _init?: RequestInit) => res());
  globalThis.fetch = fn as unknown as typeof fetch;
  return fn.mock.calls;
}
const sentHeaders = (calls: unknown[][]) => (calls[0]![1] as RequestInit).headers as Headers;

test("api: a FormData body sends no Content-Type, so the browser adds the multipart boundary", async () => {
  const calls = serve(() => Response.json({}));
  const body = new FormData();
  body.set("image", new File(["x"], "me.jpg"));
  await api("/x", { method: "POST", body });
  expect(sentHeaders(calls).has("Content-Type")).toBe(false);
});

test("api: a JSON body still sends application/json", async () => {
  const calls = serve(() => Response.json({}));
  await api("/x", { method: "POST", body: JSON.stringify({ a: 1 }) });
  expect(sentHeaders(calls).get("Content-Type")).toBe("application/json");
});

test("api: an error body with only a code uses it as the message", async () => {
  serve(() => Response.json({ code: "no_face_detected", detail: "x" }, { status: 422 }));
  const err = (await api("/x").catch((e: unknown) => e)) as ApiError;
  expect(err).toBeInstanceOf(ApiError);
  expect(err.status).toBe(422);
  expect(err.message).toBe("no_face_detected");
});

test("registerFace: POSTs the image to /api/faces/register as multipart", async () => {
  const calls = serve(() => Response.json({ ok: true }));
  const file = new File(["x"], "me.jpg", { type: "image/jpeg" });
  await registerFace(file);
  const [url, init] = calls[0]! as [string, RequestInit];
  expect(url).toBe("/api/faces/register");
  expect(init.method).toBe("POST");
  expect((init.body as FormData).get("image")).toBeInstanceOf(File);
});

test("getMyFace: GETs /api/faces/me and rejects with a 404 ApiError when not registered", async () => {
  const calls = serve(() => Response.json({ code: "not_registered" }, { status: 404 }));
  const err = (await getMyFace().catch((e: unknown) => e)) as ApiError;
  expect((calls[0]! as [string])[0]).toBe("/api/faces/me");
  expect(err).toBeInstanceOf(ApiError);
  expect(err.status).toBe(404);
});

test("api: ApiError carries the body's machine-readable code, and none when absent", async () => {
  serve(() => Response.json({ code: "not_registered", message: "No face on file" }, { status: 404 }));
  const withCode = (await api("/x").catch((e: unknown) => e)) as ApiError;
  expect(withCode.code).toBe("not_registered");
  expect(withCode.message).toBe("No face on file");
  serve(() => new Response("nope", { status: 404 }));
  expect(((await api("/x").catch((e: unknown) => e)) as ApiError).code).toBeUndefined();
});

test("api: a FormData body survives the 401 refresh-and-retry, still with no forced Content-Type", async () => {
  const sent: RequestInit[] = [];
  const replies = [
    new Response(null, { status: 401 }),
    Response.json({ access_token: "new", refresh_token: "r2" }),
    Response.json({ ok: true }),
  ];
  globalThis.fetch = mock(async (_url: RequestInfo | URL, init?: RequestInit) => {
    sent.push(init!);
    return replies.shift()!;
  }) as unknown as typeof fetch;
  const body = new FormData();
  body.set("image", new File(["x"], "me.jpg"));
  await api("/x", { method: "POST", body });
  expect(sent).toHaveLength(3);
  for (const i of [0, 2]) {
    expect(sent[i]!.body).toBe(body);
    expect((sent[i]!.headers as Headers).has("Content-Type")).toBe(false);
  }
  expect((sent[2]!.headers as Headers).get("Authorization")).toBe("Bearer new");
});

test("listEvents and listMyPhotos page by offset", async () => {
  const seen: string[] = [];
  globalThis.fetch = mock(async (url: string) => (seen.push(String(url)), Response.json({}))) as unknown as typeof fetch;
  await listEvents("a b", 100);
  await listMyPhotos("e1", 200);
  expect(seen).toEqual(["/api/events/v1/?limit=100&offset=100&q=a%20b", "/api/events/v1/e1/photos?mine=true&limit=200&offset=200"]);
});
