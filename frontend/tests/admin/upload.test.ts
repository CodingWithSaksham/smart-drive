import { afterEach, expect, mock, test } from "bun:test";
import { UNSUPPORTED, chunk, runPool, sha256Base64, uploadCover, uploadPhotos, type UploadItem } from "../../src/admin/upload";

test("chunk splits into batches of at most n", () => {
  expect(chunk([1, 2, 3, 4, 5], 2)).toEqual([[1, 2], [3, 4], [5]]);
  expect(chunk([], 3)).toEqual([]);
});

test("runPool respects the limit and survives a throwing item", async () => {
  let inFlight = 0;
  let peak = 0;
  const done: number[] = [];
  await runPool([1, 2, 3, 4, 5, 6], 2, async (n) => {
    inFlight++;
    peak = Math.max(peak, inFlight);
    await new Promise((r) => setTimeout(r, 5));
    inFlight--;
    if (n === 2) throw new Error("boom");
    done.push(n);
  });
  expect(peak).toBe(2);
  expect(done.sort()).toEqual([1, 3, 4, 5, 6]); // the failure did not stall the queue
});

// --- uploadPhotos / uploadCover against a mocked fetch ---


type Call = { url: string; method: string; body?: unknown };
const realFetch = globalThis.fetch;
const g = globalThis as Record<string, unknown>;
const realBitmap = g.createImageBitmap;
const realCanvas = g.OffscreenCanvas;

afterEach(() => {
  globalThis.fetch = realFetch;
  g.createImageBitmap = realBitmap;
  g.OffscreenCanvas = realCanvas;
});

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

// Routes each request through `handler` and records it.
function mockFetch(handler: (c: Call) => Response) {
  const calls: Call[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL, init: RequestInit = {}) => {
    const c: Call = { url: String(input), method: init.method ?? "GET" };
    if (typeof init.body === "string") c.body = JSON.parse(init.body);
    calls.push(c);
    return handler(c);
  }) as unknown as typeof fetch;
  return calls;
}

const target = (n: number, thumb = false) => ({
  photo_id: `p${n}`,
  upload: { url: `https://store/${n}`, method: "PUT", headers: {} },
  ...(thumb ? { thumbnail: { url: `https://store/t${n}`, method: "PUT", headers: {} } } : {}),
});
const ABCD = "iNQmb9TmM40TuEX88olXnSCciXgjuSF9o+Fhk28DFYk="; // sha256("abcd"), base64
const jpg = (name: string, content = "abcd") => new File([content], name, { type: "image/jpeg" });

async function run(files: File[]) {
  const states = new Map<number, Partial<UploadItem>>();
  await uploadPhotos("e1", files, (i, p) => states.set(i, { ...states.get(i), ...p }));
  return states;
}

test("uploadPhotos: a rejected batch request fails every file in it", async () => {
  g.createImageBitmap = undefined;
  const calls = mockFetch(() => json({ message: "not an admin" }, 403));
  const states = await run([jpg("a.jpg"), jpg("b.jpg")]);
  expect([...states.values()].map((s) => [s.state, s.error])).toEqual([
    ["failed", "not an admin"],
    ["failed", "not an admin"],
  ]);
  expect(calls.length).toBe(1); // nothing was PUT
});

test("uploadPhotos: a failed PUT marks only that file failed", async () => {
  g.createImageBitmap = undefined;
  mockFetch((c) => {
    if (c.url.endsWith("/uploads")) return json({ uploads: [target(0), target(1)] });
    if (c.url === "https://store/1") return new Response("", { status: 500 });
    return new Response(null, { status: 204 });
  });
  const states = await run([jpg("a.jpg"), jpg("b.jpg", "zzzz")]);
  expect(states.get(0)?.state).toBe("done");
  expect(states.get(1)).toEqual({ state: "failed", error: "storage rejected the upload (500)" });
});

test("uploadPhotos: sends a thumbnail when the browser can make one", async () => {
  g.createImageBitmap = async () => ({ width: 960, height: 480, close() {} });
  g.OffscreenCanvas = class {
    constructor(public width: number, public height: number) {}
    getContext() { return { drawImage() {} }; }
    convertToBlob() { return Promise.resolve(new Blob(["thumb"])); }
  };
  const calls = mockFetch((c) =>
    c.url.endsWith("/uploads") ? json({ uploads: [target(0, true)] }) : new Response(null, { status: 204 }),
  );
  const states = await run([jpg("a.jpg")]);
  expect(calls[0]!.body).toEqual({ photos: [{ size_bytes: 4, sha256: ABCD, thumbnail_size_bytes: 5 }] });
  expect(calls.map((c) => c.url)).toContain("https://store/t0");
  expect(states.get(0)?.state).toBe("done");
});

test("uploadPhotos: skips the thumbnail when the browser can't make one", async () => {
  g.createImageBitmap = undefined;
  g.OffscreenCanvas = undefined;
  const calls = mockFetch((c) =>
    c.url.endsWith("/uploads") ? json({ uploads: [target(0)] }) : new Response(null, { status: 204 }),
  );
  const states = await run([jpg("a.jpg")]);
  expect(calls[0]!.body).toEqual({ photos: [{ size_bytes: 4, sha256: ABCD }] });
  expect(states.get(0)?.state).toBe("done");
});

test("uploadCover: requests a URL, PUTs the bytes, then confirms", async () => {
  const calls = mockFetch((c) =>
    c.url.endsWith("/cover")
      ? json({ upload: { url: "https://store/cover", method: "PUT", headers: { "x-a": "1" } } })
      : new Response(null, { status: 204 }),
  );
  await uploadCover("e1", jpg("c.jpg"));
  expect(calls).toEqual([
    { url: "/api/events/v1/e1/cover", method: "POST", body: { size_bytes: 4 } },
    { url: "https://store/cover", method: "PUT" },
    { url: "/api/events/v1/e1/cover/complete", method: "POST" },
  ]);
});

test("uploadCover: a 404 means the server doesn't support covers yet", async () => {
  mockFetch(() => json({}, 404));
  await expect(uploadCover("e1", jpg("c.jpg"))).rejects.toThrow("Cover upload isn't available yet.");
});

test("uploadCover: rejects an unsupported format without touching the network", async () => {
  const calls = mockFetch(() => json({}));
  await expect(uploadCover("e1", new File(["x"], "c.heic", { type: "image/heic" }))).rejects.toThrow(UNSUPPORTED);
  expect(calls.length).toBe(0);
});

test("sha256Base64 matches the known vector for \"abc\"", async () => {
  expect(await sha256Base64(new Blob(["abc"]))).toBe("ungWv48Bz+pBQUDeXa4iI7ADYaOWF3qctBD/YfIAFa0=");
});

const ZZZZ = "LWzNNK1682MVntS74YwOQ8aB9gaHfZ/8lrYiAHINcpE="; // sha256("zzzz"), base64

test("uploadPhotos: sends each photo's sha256", async () => {
  g.createImageBitmap = undefined;
  const calls = mockFetch((c) =>
    c.url.endsWith("/uploads") ? json({ uploads: [target(0), target(1)] }) : new Response(null, { status: 204 }),
  );
  await run([jpg("a.jpg"), jpg("b.jpg", "zzzz")]);
  expect(calls[0]!.body).toEqual({ photos: [{ size_bytes: 4, sha256: ABCD }, { size_bytes: 4, sha256: ZZZZ }] });
});

test("uploadPhotos: identical files in one selection are requested once, the repeat is skipped", async () => {
  g.createImageBitmap = undefined;
  const calls = mockFetch((c) =>
    c.url.endsWith("/uploads") ? json({ uploads: [target(0), target(1)] }) : new Response(null, { status: 204 }),
  );
  const states = await run([jpg("a.jpg"), jpg("copy.jpg"), jpg("b.jpg", "zzzz")]);
  expect((calls[0]!.body as { photos: unknown[] }).photos.length).toBe(2);
  expect(states.get(1)?.state).toBe("skipped");
  // responses stay aligned with the collapsed request: file 2 gets the second target
  expect(calls.map((c) => c.url)).toContain("/api/events/v1/e1/photos/p1/complete");
  expect(states.get(0)?.state).toBe("done");
  expect(states.get(2)?.state).toBe("done");
});

test("uploadPhotos: a repeat takes its representative's failure, not an Already uploaded", async () => {
  g.createImageBitmap = undefined;
  mockFetch((c) => {
    if (c.url.endsWith("/uploads")) return json({ uploads: [target(0)] });
    if (c.url === "https://store/0") return new Response("", { status: 500 });
    return new Response(null, { status: 204 });
  });
  const states = await run([jpg("a.jpg"), jpg("copy.jpg")]);
  expect(states.get(0)).toEqual({ state: "failed", error: "storage rejected the upload (500)" });
  expect(states.get(1)).toEqual({ state: "failed", error: "storage rejected the upload (500)" });
});

test("uploadPhotos: a repeat is not skipped until its representative is done", async () => {
  g.createImageBitmap = undefined;
  const events: string[] = [];
  mockFetch((c) =>
    c.url.endsWith("/uploads") ? json({ uploads: [target(0)] }) : new Response(null, { status: 204 }),
  );
  await uploadPhotos("e1", [jpg("a.jpg"), jpg("copy.jpg")], (i, p) => events.push(`${i}:${p.state}`));
  expect(events.indexOf("1:skipped")).toBeGreaterThan(events.indexOf("0:done"));
});

test("uploadPhotos: a duplicate response is skipped with no PUT and no /complete", async () => {
  g.createImageBitmap = undefined;
  const calls = mockFetch((c) =>
    c.url.endsWith("/uploads")
      ? json({ uploads: [{ photo_id: "p0", duplicate: true, status: "completed" }, target(1)] })
      : new Response(null, { status: 204 }),
  );
  const states = await run([jpg("a.jpg"), jpg("b.jpg", "zzzz")]);
  expect(states.get(0)?.state).toBe("skipped");
  expect(states.get(1)?.state).toBe("done");
  expect(calls.some((c) => c.url === "https://store/0" || c.url.includes("/photos/p0/"))).toBe(false);
});

test("uploadPhotos: a 409 on the uploads request is retried once", async () => {
  g.createImageBitmap = undefined;
  let tries = 0;
  const calls = mockFetch((c) => {
    if (!c.url.endsWith("/uploads")) return new Response(null, { status: 204 });
    return ++tries === 1 ? json({ code: "upload_conflict" }, 409) : json({ uploads: [target(0)] });
  });
  const states = await run([jpg("a.jpg")]);
  expect(calls.filter((c) => c.url.endsWith("/uploads")).length).toBe(2);
  expect(states.get(0)?.state).toBe("done");
});

test("uploadPhotos: a second 409 fails every file in the batch", async () => {
  g.createImageBitmap = undefined;
  const calls = mockFetch(() => json({ code: "upload_conflict" }, 409));
  const states = await run([jpg("a.jpg"), jpg("copy.jpg"), jpg("b.jpg", "zzzz")]);
  expect(calls.length).toBe(2);
  expect([...states.values()].map((s) => [s.state, s.error])).toEqual([
    ["failed", "upload_conflict"],
    ["failed", "upload_conflict"],
    ["failed", "upload_conflict"],
  ]);
});
