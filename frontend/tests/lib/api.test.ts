import { afterEach, expect, mock, test } from "bun:test";
import { ApiError, api, getMyFace, registerFace } from "../../src/lib/api";

const realFetch = globalThis.fetch;
afterEach(() => {
  globalThis.fetch = realFetch;
});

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
