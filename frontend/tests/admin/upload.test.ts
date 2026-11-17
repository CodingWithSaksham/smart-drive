import { afterEach, expect, mock, test } from "bun:test";
import { UNSUPPORTED, chunk, runPool, uploadCover, uploadPhotos, type UploadItem } from "../../src/admin/upload";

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
const jpg = (name: string) => new File(["abcd"], name, { type: "image/jpeg" });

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
  const states = await run([jpg("a.jpg"), jpg("b.jpg")]);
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
  expect(calls[0]!.body).toEqual({ photos: [{ size_bytes: 4, thumbnail_size_bytes: 5 }] });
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
  expect(calls[0]!.body).toEqual({ photos: [{ size_bytes: 4 }] });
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
