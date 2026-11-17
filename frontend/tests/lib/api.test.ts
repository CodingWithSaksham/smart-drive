import { afterEach, beforeEach, expect, mock, test } from "bun:test";
import { api, ApiError, getMyFace, getSession, registerFace, setSession } from "../../src/lib/api";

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
