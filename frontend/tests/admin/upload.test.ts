import { afterEach, expect, mock, spyOn, test } from "bun:test";
import { MAX_CONVERT_INPUT_BYTES, MAX_UPLOAD_BYTES } from "../../src/lib/limits";
import { CONVERT_TIMEOUT_MS } from "../../src/admin/convert";
import { createPacer, START_PACE, chunk, nextLimit, runPool, sha256Base64, uploadCover, uploadPhotos, type Pace, type UploadItem } from "../../src/admin/upload";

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


const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

// Feeds `samples` through nextLimit one at a time, returning the pace after each.
const feed = (pace: Pace, samples: { bytes: number; ms: number; ok: boolean }[]) =>
  samples.map((s) => (pace = nextLimit(pace, s)));
const ok = (bytes: number, ms: number) => ({ bytes, ms, ok: true });

test("nextLimit starts at 2 and the first window raises the limit", () => {
  expect(START_PACE.limit).toBe(2);
  const [a, b] = feed(START_PACE, [ok(100, 10), ok(100, 10)]);
  expect(a!.limit).toBe(2); // a window lasts `limit` samples
  expect(b!.limit).toBe(3);
});

test("nextLimit compares each window with the one before", () => {
  const pace = feed(START_PACE, [ok(100, 10), ok(100, 10)]).at(-1)!; // limit 3, rate 10 bytes/ms
  const after = (bytes: number) => feed(pace, [ok(bytes, 10), ok(bytes, 10), ok(bytes, 10)]).at(-1)!.limit;
  expect(after(110)).toBe(4); // 10% better or more
  expect(after(90)).toBe(2); // 10% worse or more
  expect(after(105)).toBe(3); // within the 10% band
});

test("nextLimit stays within 1 and 6", () => {
  let pace: Pace = { ...START_PACE, limit: 6, rate: 1 };
  pace = feed(pace, Array(6).fill(ok(1000, 1))).at(-1)!;
  expect(pace.limit).toBe(6);
  pace = { ...START_PACE, limit: 1, rate: 1000 };
  expect(nextLimit(pace, ok(1, 1000)).limit).toBe(1);
});

test("nextLimit halves on a failure, forgets the baseline and opens a new window", () => {
  let pace: Pace = { limit: 5, rate: 10, n: 3, bytes: 300, ms: 30 };
  pace = nextLimit(pace, { bytes: 100, ms: 10, ok: false });
  expect(pace).toEqual({ limit: 2, rate: null, n: 0, bytes: 0, ms: 0 });
  expect(nextLimit({ ...pace, limit: 1 }, { bytes: 0, ms: 1, ok: false }).limit).toBe(1);
  // no baseline: the next closed window raises, even though it is slower than the old one
  expect(feed(pace, [ok(1, 100), ok(1, 100)]).at(-1)!.limit).toBe(3);
});

test("nextLimit survives zero elapsed time", () => {
  const pace = feed(START_PACE, [ok(100, 0), ok(100, 0)]).at(-1)!;
  expect(Number.isFinite(pace.limit)).toBe(true);
  expect(Number.isFinite(pace.rate!)).toBe(true);
});

test("runPool follows a limit that rises and falls", async () => {
  let limit = 1;
  let inFlight = 0;
  let peak = 0;
  const peaks: number[] = [];
  const done: number[] = [];
  await runPool(
    Array.from({ length: 12 }, (_, i) => i),
    () => limit,
    async (n) => {
      inFlight++;
      peak = Math.max(peak, inFlight);
      await sleep(5);
      inFlight--;
      done.push(n);
      if (n === 3) {
        peaks.push(peak);
        limit = 4; // rises
        peak = 0;
      }
      if (n === 8) {
        peaks.push(peak);
        limit = 1; // falls: in-flight work finishes, nothing new starts above 1
        peak = 0;
      }
    },
  );
  peaks.push(peak);
  expect(peaks[0]).toBe(1);
  expect(peaks[1]).toBe(4);
  expect(peaks[2]).toBeLessThanOrEqual(4); // the pool was full when the limit fell
  expect(done.sort((a, b) => a - b)).toEqual([0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11]);
});

test("runPool with a limit function survives a throwing item and a limit of 1", async () => {
  const done: number[] = [];
  await runPool([1, 2, 3, 4], () => 1, async (n) => {
    if (n === 2) throw new Error("boom");
    done.push(n);
  });
  expect(done).toEqual([1, 3, 4]);
  await runPool([], () => 3, async () => {}); // no items: resolves
});

// --- uploadPhotos / uploadCover against a mocked fetch ---


type Call = { url: string; method: string; body?: unknown; blob?: Blob };
const realFetch = globalThis.fetch;
const g = globalThis as Record<string, unknown>;
const realBitmap = g.createImageBitmap;
const realCanvas = g.OffscreenCanvas;

let clockSpy: { mockRestore(): void } | undefined;
afterEach(() => {
  clockSpy?.mockRestore();
  globalThis.fetch = realFetch;
  g.createImageBitmap = realBitmap;
  g.OffscreenCanvas = realCanvas;
});

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

// Routes each request through `handler` and records it.
function mockFetch(handler: (c: Call) => Response | Promise<Response>) {
  const calls: Call[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL, init: RequestInit = {}) => {
    const c: Call = { url: String(input), method: init.method ?? "GET" };
    if (typeof init.body === "string") c.body = JSON.parse(init.body);
    else if (init.body instanceof Blob) c.blob = init.body;
    // /limits is read once per call and is not what these tests are about; the handler still answers it.
    if (!c.url.endsWith("/limits")) calls.push(c);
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

// Answers /limits with `limits`, /uploads with one target per photo, and everything else with 204.
const withLimits = (limits: Response) =>
  mockFetch((c) =>
    c.url.endsWith("/limits")
      ? limits
      : c.url.endsWith("/uploads")
        ? json({ uploads: (c.body as { photos: unknown[] }).photos.map((_, i) => target(i)) })
        : new Response(null, { status: 204 }),
  );
const uploadsOf = (calls: Call[]) => calls.filter((c) => c.url.endsWith("/uploads"));
const distinctJpgs = (n: number) => Array.from({ length: n }, (_, i) => jpg(`f${i}.jpg`, `content-${i}`));

test("uploadPhotos: uses the server's batch size", async () => {
  g.createImageBitmap = undefined;
  const calls = withLimits(json({ max_upload_bytes: MAX_UPLOAD_BYTES, max_upload_batch: 2 }));
  await run(distinctJpgs(5));
  expect(uploadsOf(calls).length).toBe(3);
});

test("uploadPhotos: uses the server's byte limit", async () => {
  g.createImageBitmap = undefined;
  withLimits(json({ max_upload_bytes: 25 * 2 ** 20, max_upload_batch: 100 }));
  const states = await run([new File([new Uint8Array(21 * 2 ** 20)], "big.jpg", { type: "image/jpeg" })]);
  expect(states.get(0)?.state).toBe("done");
});

test("uploadPhotos: falls back when /limits fails", async () => {
  g.createImageBitmap = undefined;
  const calls = withLimits(json({ message: "boom" }, 500));
  await run(distinctJpgs(101));
  expect(uploadsOf(calls).map((c) => (c.body as { photos: unknown[] }).photos.length)).toEqual([100, 1]);
});

test("uploadPhotos: falls back when /limits answers values that are not positive integers", async () => {
  g.createImageBitmap = undefined;
  const calls = withLimits(json({ max_upload_bytes: "20", max_upload_batch: 0 }));
  await run(distinctJpgs(101));
  expect(uploadsOf(calls).map((c) => (c.body as { photos: unknown[] }).photos.length)).toEqual([100, 1]);
});

test("uploadPhotos: an empty file fails alone", async () => {
  g.createImageBitmap = undefined;
  const calls = withLimits(json({ max_upload_bytes: MAX_UPLOAD_BYTES, max_upload_batch: 100 }));
  const states = await run([jpg("a.jpg", "one"), jpg("empty.jpg", ""), jpg("c.jpg", "three")]);
  expect(states.get(1)).toMatchObject({ state: "failed", error: "Empty file." });
  expect(uploadsOf(calls).length).toBe(1);
  expect((uploadsOf(calls)[0]!.body as { photos: unknown[] }).photos.length).toBe(2);
});

test("uploadCover: requests a URL, PUTs the bytes, then confirms", async () => {
  const calls = mockFetch((c) =>
    c.url.endsWith("/cover")
      ? json({ upload_id: "u1", upload: { url: "https://store/cover", method: "PUT", headers: { "x-a": "1" } } })
      : new Response(null, { status: 204 }),
  );
  await uploadCover("e1", jpg("c.jpg"));
  expect(calls).toEqual([
    { url: "/api/events/v1/e1/cover", method: "POST", body: { size_bytes: 4, sha256: ABCD } },
    { url: "https://store/cover", method: "PUT", blob: expect.any(Blob) },
    { url: "/api/events/v1/e1/cover/complete", method: "POST", body: { upload_id: "u1" } },
  ]);
});

const canvases: string[] = [];
function stubCover(w: number, h: number) {
  canvases.length = 0;
  g.createImageBitmap = async () => ({ width: w, height: h, close() {} });
  g.OffscreenCanvas = class {
    constructor(public width: number, public height: number) { canvases.push(`${width}x${height}`); }
    getContext() { return { drawImage() {}, fillRect() {}, fillStyle: "" }; }
    convertToBlob(o: { type: string }) { return Promise.resolve(new Blob(["small"], { type: o.type })); }
  };
  return mockFetch((c) =>
    c.url.endsWith("/cover")
      ? json({ upload_id: "u1", upload: { url: "https://store/cover", method: "PUT", headers: {} } })
      : new Response(null, { status: 204 }),
  );
}

test("uploadCover: a large cover is shrunk to JPEG before hashing", async () => {
  const calls = stubCover(4000, 3000);
  await uploadCover("e1", jpg("c.jpg"));
  const put = calls.find((c) => c.method === "PUT")!;
  expect(put.blob!.type).toBe("image/jpeg");
  expect(canvases).toEqual(["1600x1200"]);
  expect(calls[0]!.body).toEqual({ size_bytes: 5, sha256: await sha256Base64(put.blob as File) });
});

test("uploadCover: a cover over the byte limit uploads once it is shrunk under it", async () => {
  const calls = stubCover(8000, 6000);
  const big = new File([new Uint8Array(MAX_UPLOAD_BYTES + 1)], "c.png", { type: "image/png" });
  await uploadCover("e1", big);
  expect(calls[0]!.body).toMatchObject({ size_bytes: 5 });
  expect(calls.find((c) => c.method === "PUT")!.blob!.type).toBe("image/jpeg");
});

test("uploadCover: a cover still over the byte limit after shrinking is refused", async () => {
  const calls = stubCover(8000, 6000);
  (g.OffscreenCanvas as { prototype: { convertToBlob(): Promise<Blob> } }).prototype.convertToBlob = () =>
    Promise.resolve(new Blob([new Uint8Array(MAX_UPLOAD_BYTES + 1)], { type: "image/jpeg" }));
  const big = new File([new Uint8Array(MAX_UPLOAD_BYTES + 1)], "c.png", { type: "image/png" });
  await expect(uploadCover("e1", big)).rejects.toThrow("Too large: 20.0 MB (the limit is 20 MB).");
  expect(calls).toEqual([]);
});

test("uploadCover: a small cover uploads unchanged", async () => {
  const calls = stubCover(1200, 800);
  await uploadCover("e1", jpg("c.jpg"));
  expect(calls[0]!.body).toEqual({ size_bytes: 4, sha256: ABCD });
});

test("uploadCover: an undecodable cover uploads unchanged", async () => {
  const calls = stubCover(4000, 3000);
  g.createImageBitmap = async () => { throw new Error("bad image"); };
  await uploadCover("e1", jpg("c.jpg"));
  expect(calls[0]!.body).toEqual({ size_bytes: 4, sha256: ABCD });
});

test("uploadCover: a 404 is an ordinary failure now that the routes exist", async () => {
  mockFetch(() => json({ message: "event not found" }, 404));
  await expect(uploadCover("e1", jpg("c.jpg"))).rejects.toThrow("event not found");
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

// n distinct files, each answered with its own upload target.
const distinct = (n: number) => Array.from({ length: n }, (_, i) => jpg(`${i}.jpg`, `content-${i}`));
const uploadsFor = (n: number) => ({ uploads: Array.from({ length: n }, (_, i) => target(i)) });

// Tracks how many PUTs are in flight, recording the peak of each in order of arrival.
function putTracker() {
  const t = { now: 0, peak: 0, seen: [] as number[] };
  return {
    t,
    async around(work: () => Promise<Response>) {
      t.seen.push(++t.now);
      t.peak = Math.max(t.peak, t.now);
      try {
        return await work();
      } finally {
        t.now--;
      }
    },
  };
}

test("uploadPhotos: starts with at most two PUTs at once", async () => {
  g.createImageBitmap = undefined;
  const { t, around } = putTracker();
  mockFetch((c) => {
    if (c.url.endsWith("/uploads")) return json(uploadsFor(8));
    if (c.url.startsWith("https://store/")) return around(async () => (await sleep(10), new Response(null, { status: 204 })));
    return new Response(null, { status: 204 });
  });
  await run(distinct(8));
  expect(t.seen.slice(0, 2)).toEqual([1, 2]);
  expect(t.seen[2]).toBeLessThanOrEqual(2); // the third PUT waits for the first window
});

// --- expired presigned links ---

// Date.now is what the link window is timed with; tests move `clock` to cross it.
let clock = 0;
const fakeClock = () => {
  clock = 1_000_000;
  clockSpy = spyOn(Date, "now").mockImplementation(() => clock);
};
const PAST_WINDOW = 900_000; // longer than the default 900 s link life

const NEW = { photo_id: "p9", upload: { url: "https://store/new", method: "PUT", headers: {} } };
const NEW_THUMB = { ...NEW, thumbnail: { url: "https://store/new-t", method: "PUT", headers: {} } };
const withThumbs = () => {
  g.createImageBitmap = async () => ({ width: 960, height: 480, close() {} });
  g.OffscreenCanvas = class {
    constructor(public width: number, public height: number) {}
    getContext() { return { drawImage() {} }; }
    convertToBlob() { return Promise.resolve(new Blob(["thumb"])); }
  };
};

// One file. The first PUT to `failUrl` fails as `fail` says after the clock moves by `advance`;
// `relinks` answers each later /uploads call in turn.
function expiring(opts: { failUrl?: string; advance?: number; fail?: "reject" | 500; first?: object; relinks?: Response[] }) {
  fakeClock();
  const relinks = [...(opts.relinks ?? [json({ uploads: [NEW] })])];
  let failed = false;
  return mockFetch((c) => {
    if (c.url.endsWith("/uploads")) return calls0++ === 0 ? json(opts.first ?? { uploads: [target(0)] }) : relinks.shift()!;
    if (c.url === (opts.failUrl ?? "https://store/0") && !failed) {
      failed = true;
      clock += opts.advance ?? 0;
      if ((opts.fail ?? "reject") === "reject") throw new TypeError("Failed to fetch");
      return new Response("", { status: 500 });
    }
    return new Response(null, { status: 204 });
  });
}
let calls0 = 0;
const uploadsCalls = (calls: Call[]) => calls.filter((c) => c.url.endsWith("/uploads"));

test("uploadPhotos: a rejected PUT past the link window is relinked once and completes with the new id", async () => {
  calls0 = 0;
  const calls = expiring({ advance: PAST_WINDOW });
  const states = await run([jpg("a.jpg")]);
  expect(uploadsCalls(calls).length).toBe(2);
  expect(uploadsCalls(calls)[1]!.body).toEqual({ photos: [{ size_bytes: 4, sha256: ABCD }] });
  expect(calls.filter((c) => c.method === "PUT").map((c) => c.url)).toEqual(["https://store/0", "https://store/new"]);
  expect(calls.at(-1)!.url).toBe("/api/events/v1/e1/photos/p9/complete");
  expect(states.get(0)?.state).toBe("done");
});

test("uploadPhotos: the same rejected PUT before the window is an ordinary failure", async () => {
  calls0 = 0;
  const calls = expiring({ advance: 1000 });
  const states = await run([jpg("a.jpg")]);
  expect(uploadsCalls(calls).length).toBe(1);
  expect(states.get(0)).toEqual({ state: "failed", error: "Failed to fetch" });
});

test("uploadPhotos: a 500 before the window is not relinked", async () => {
  calls0 = 0;
  const calls = expiring({ fail: 500 });
  const states = await run([jpg("a.jpg")]);
  expect(uploadsCalls(calls).length).toBe(1);
  expect(states.get(0)).toEqual({ state: "failed", error: "storage rejected the upload (500)" });
});

test("uploadPhotos: two failures in a row past the window relink exactly once", async () => {
  calls0 = 0;
  fakeClock();
  g.createImageBitmap = undefined;
  const calls = mockFetch((c) => {
    if (c.url.endsWith("/uploads")) return calls0++ === 0 ? json({ uploads: [target(0)] }) : json({ uploads: [NEW] });
    if (c.url === "https://store/0") clock += PAST_WINDOW;
    if (c.method === "PUT" && c.url !== "https://store/new") throw new TypeError("Failed to fetch");
    if (c.url === "https://store/new") return new Response("", { status: 500 });
    return new Response(null, { status: 204 });
  });
  const states = await run([jpg("a.jpg")]);
  expect(uploadsCalls(calls).length).toBe(2);
  expect(states.get(0)).toEqual({ state: "failed", error: "storage rejected the upload (500)" });
});

test("uploadPhotos: a relink answered duplicate is skipped with no further PUT", async () => {
  calls0 = 0;
  const calls = expiring({ advance: PAST_WINDOW, relinks: [json({ uploads: [{ photo_id: "p0", duplicate: true }] })] });
  const states = await run([jpg("a.jpg")]);
  expect(states.get(0)?.state).toBe("skipped");
  expect(calls.filter((c) => c.method === "PUT").length).toBe(1);
  expect(calls.some((c) => c.url.endsWith("/complete"))).toBe(false);
});

test("uploadPhotos: a thumbnail PUT failing past the window is relinked with the thumbnail size", async () => {
  calls0 = 0;
  withThumbs();
  const calls = expiring({
    failUrl: "https://store/t0",
    advance: PAST_WINDOW,
    first: { uploads: [target(0, true)] },
    relinks: [json({ uploads: [NEW_THUMB] })],
  });
  const states = await run([jpg("a.jpg")]);
  expect(uploadsCalls(calls)[1]!.body).toEqual({ photos: [{ size_bytes: 4, sha256: ABCD, thumbnail_size_bytes: 5 }] });
  expect(calls.filter((c) => c.method === "PUT").map((c) => c.url).slice(-2)).toEqual(["https://store/new", "https://store/new-t"]);
  expect(states.get(0)?.state).toBe("done");
});

test("uploadPhotos: a 409 on the relink is retried and is not the one relink", async () => {
  calls0 = 0;
  const calls = expiring({ advance: PAST_WINDOW, relinks: [json({ code: "upload_conflict" }, 409), json({ uploads: [NEW] })] });
  const states = await run([jpg("a.jpg")]);
  expect(uploadsCalls(calls).length).toBe(3);
  expect(states.get(0)?.state).toBe("done");
});

test("uploadPhotos: a failed relink request fails the file with its message", async () => {
  calls0 = 0;
  expiring({ advance: PAST_WINDOW, relinks: [json({ message: "nope" }, 403)] });
  const states = await run([jpg("a.jpg")]);
  expect(states.get(0)).toEqual({ state: "failed", error: "nope" });
});

test("uploadPhotos: expires_in_seconds from the response sets the window", async () => {
  calls0 = 0;
  const calls = expiring({ advance: 40_000, first: { uploads: [target(0)], expires_in_seconds: 90 } });
  const states = await run([jpg("a.jpg")]);
  expect(uploadsCalls(calls).length).toBe(2); // 40 s is past 90 - 60 s, but well inside the 900 s default
  expect(states.get(0)?.state).toBe("done");
});

// --- pacing ---

// A pacer on a clock the test moves, so no result depends on how busy the machine is.
function pacedClock() {
  let at = 0;
  const pacer = createPacer(() => at);
  const finish = (ms: number, ok?: boolean) => {
    pacer.started();
    at += ms;
    pacer.finished(1000, ok);
  };
  return { pacer, put: (ms: number, ok = true) => finish(ms, ok), unsampled: (ms: number) => finish(ms), wait: (ms: number) => void (at += ms) };
}

test("createPacer: starts at two and raises the limit after the first window", () => {
  const { pacer, put } = pacedClock();
  expect(pacer.limit()).toBe(2);
  put(20);
  expect(pacer.limit()).toBe(2);
  put(20);
  expect(pacer.limit()).toBe(3);
});

test("createPacer: time with no PUT in flight is not counted as a slow network", () => {
  const { pacer, put, wait } = pacedClock();
  put(20);
  put(20); // limit 3, at 50 bytes per ms
  for (let i = 0; i < 9; i++) {
    wait(5000 * (i + 1)); // the server re-hashing, slower each time
    put(20);
  }
  expect(pacer.limit()).toBe(3);
});

test("createPacer: overlapping PUTs share the time they overlap", () => {
  let at = 0;
  const pacer = createPacer(() => at);
  pacer.started();
  pacer.started();
  at = 20;
  pacer.finished(1000, true);
  pacer.finished(1000, true); // two PUTs in 20 ms: 100 bytes per ms
  expect(pacer.limit()).toBe(3);
  pacer.started();
  pacer.started();
  pacer.started();
  at = 40;
  pacer.finished(1000, true);
  pacer.finished(1000, true);
  pacer.finished(1000, true); // three in the same 20 ms: faster, so the limit rises again
  expect(pacer.limit()).toBe(4);
});

test("createPacer: a slower window lowers the limit and a failed PUT halves it", () => {
  const { pacer, put } = pacedClock();
  put(20);
  put(20); // limit 3
  put(40);
  put(40);
  put(40); // half the rate
  expect(pacer.limit()).toBe(2);
  put(10);
  put(10); // much faster
  expect(pacer.limit()).toBe(3);
  put(10);
  put(10);
  put(10); // same rate, limit holds
  expect(pacer.limit()).toBe(3);
  put(10, false);
  expect(pacer.limit()).toBe(1);
});

test("createPacer: a PUT that says nothing about the network leaves the limit alone", () => {
  const { pacer, put, unsampled } = pacedClock();
  put(20);
  put(20); // limit 3
  unsampled(90000);
  put(20);
  put(20);
  put(20); // the unsampled PUT's time is not charged to this window
  expect(pacer.limit()).toBe(3);
});

// Records what uploadPhotos tells the pacer, in order with the requests around it.
function pacerLog(limit = 2) {
  const log: string[] = [];
  const pacer = {
    limit: () => limit,
    started: () => void log.push("started"),
    finished: (bytes: number, ok?: boolean) => void log.push(`finished ${bytes} ${ok}`),
  };
  return { log, pacer };
}

test("uploadPhotos: a PUT is reported to the pacer before /complete is called", async () => {
  g.createImageBitmap = undefined;
  const { log, pacer } = pacerLog();
  mockFetch((c) => {
    if (c.url.endsWith("/uploads")) return json(uploadsFor(1));
    if (c.url.endsWith("/complete")) log.push("complete");
    return new Response(null, { status: 204 });
  });
  await uploadPhotos("e1", [jpg("a.jpg")], () => {}, undefined, pacer);
  expect(log).toEqual(["started", "finished 4 true", "complete"]);
});

test("uploadPhotos: the pacer is told the photo and thumbnail bytes together", async () => {
  withThumbs();
  const { log, pacer } = pacerLog();
  mockFetch((c) => (c.url.endsWith("/uploads") ? json({ uploads: [target(0, true)] }) : new Response(null, { status: 204 })));
  await uploadPhotos("e1", [jpg("a.jpg")], () => {}, undefined, pacer);
  expect(log).toEqual(["started", "finished 9 true"]); // 4 bytes of photo, 5 of thumbnail
});

test("uploadPhotos: a failed PUT reports a failure to the pacer", async () => {
  g.createImageBitmap = undefined;
  const { log, pacer } = pacerLog();
  mockFetch((c) => (c.url.endsWith("/uploads") ? json(uploadsFor(1)) : new Response("", { status: 500 })));
  await uploadPhotos("e1", [jpg("a.jpg")], () => {}, undefined, pacer);
  expect(log).toEqual(["started", "finished 4 false"]);
});

test("uploadPhotos: a failed /complete is not reported to the pacer as a failed PUT", async () => {
  g.createImageBitmap = undefined;
  const { log, pacer } = pacerLog();
  mockFetch((c) => {
    if (c.url.endsWith("/uploads")) return json(uploadsFor(1));
    return new Response(null, { status: c.url.endsWith("/complete") ? 500 : 204 });
  });
  const states = await (async () => {
    const seen = new Map<number, Partial<UploadItem>>();
    await uploadPhotos("e1", [jpg("a.jpg")], (i, p) => seen.set(i, { ...seen.get(i), ...p }), undefined, pacer);
    return seen;
  })();
  expect(states.get(0)?.state).toBe("failed");
  expect(log).toEqual(["started", "finished 4 true"]);
});

test("uploadPhotos: an expired link is not sampled, and its retry is", async () => {
  g.createImageBitmap = undefined;
  fakeClock();
  const { log, pacer } = pacerLog();
  let uploads = 0;
  mockFetch((c) => {
    if (c.url.endsWith("/uploads")) return uploads++ === 0 ? json(uploadsFor(1)) : json({ uploads: [NEW] });
    if (c.url === "https://store/0") {
      clock += PAST_WINDOW;
      throw new TypeError("Failed to fetch");
    }
    return new Response(null, { status: 204 });
  });
  await uploadPhotos("e1", [jpg("a.jpg")], () => {}, undefined, pacer);
  expect(log).toEqual(["started", "finished 4 undefined", "started", "finished 4 true"]);
});

test("uploadPhotos: a duplicate never reaches the pacer", async () => {
  g.createImageBitmap = undefined;
  const { log, pacer } = pacerLog();
  mockFetch(() => json({ uploads: [{ photo_id: "p0", duplicate: true, status: "completed" }] }));
  await uploadPhotos("e1", [jpg("a.jpg")], () => {}, undefined, pacer);
  expect(log).toEqual([]);
});

test("uploadPhotos: the pacer's limit decides how many PUTs run at once", async () => {
  g.createImageBitmap = undefined;
  for (const limit of [1, 3]) {
    const { t, around } = putTracker();
    mockFetch((c) => {
      if (c.url.endsWith("/uploads")) return json(uploadsFor(6));
      if (c.url.startsWith("https://store/")) return around(async () => (await sleep(5), new Response(null, { status: 204 })));
      return new Response(null, { status: 204 });
    });
    await uploadPhotos("e1", distinct(6), () => {}, undefined, pacerLog(limit).pacer);
    expect(t.peak).toBe(limit);
  }
});

// --- conversion ---

const heic = (name: string, content = "heic-data") => new File([content], name, { type: "" });
// Stands in for the Worker: "converts" a file to a JPEG whose bytes are recognisably different.
function fakeConverter(convert: (f: File) => Promise<File> = async (f) => new File([`jpeg:${f.name}`], f.name.replace(/\.\w+$/, ".jpg"), { type: "image/jpeg" })) {
  return { convert: mock(convert), close: mock(() => {}) };
}
const withConverter = async (files: File[], conv = fakeConverter()) => {
  const states = new Map<number, Partial<UploadItem>>();
  const events: string[] = [];
  await uploadPhotos("e1", files, (i, p) => { states.set(i, { ...states.get(i), ...p }); events.push(`${i}:${p.state}`); }, () => conv);
  return { states, events, conv };
};
const okFetch = (n = 1) =>
  mockFetch((c) => (c.url.endsWith("/uploads") ? json(uploadsFor(n)) : new Response(null, { status: 204 })));

test("uploadPhotos: hashes, sizes and PUTs the converted file, not the original", async () => {
  g.createImageBitmap = undefined;
  const calls = okFetch();
  const { states } = await withConverter([heic("a.heic")]);
  const converted = new Blob(["jpeg:a.heic"]);
  expect(calls[0]!.body).toEqual({ photos: [{ size_bytes: converted.size, sha256: await sha256Base64(converted) }] });
  expect(await calls.find((c) => c.method === "PUT")!.blob!.text()).toBe("jpeg:a.heic");
  expect(states.get(0)?.state).toBe("done");
});

test("uploadPhotos: reports converting for a converted file only, before uploading", async () => {
  g.createImageBitmap = undefined;
  okFetch(2);
  const { events } = await withConverter([heic("a.heic"), jpg("b.jpg")]);
  expect(events.filter((e) => e.startsWith("1:"))).toEqual(["1:uploading", "1:done"]);
  expect(events.indexOf("0:converting")).toBeGreaterThanOrEqual(0);
  expect(events.indexOf("0:converting")).toBeLessThan(events.indexOf("0:uploading"));
});

test("uploadPhotos: a file that fails to convert fails alone and stays out of the request", async () => {
  g.createImageBitmap = undefined;
  const calls = okFetch();
  const conv = fakeConverter(async () => { throw new Error("Couldn't read this image."); });
  const { states } = await withConverter([heic("bad.heic"), jpg("good.jpg")], conv);
  expect(states.get(0)).toEqual({ state: "failed", error: "Couldn't read this image." });
  expect(states.get(1)?.state).toBe("done");
  expect((calls[0]!.body as { photos: unknown[] }).photos.length).toBe(1);
});

test("uploadPhotos: an oversized file fails alone; the rest of its batch uploads", async () => {
  g.createImageBitmap = undefined;
  const calls = okFetch();
  const big = new File([new Uint8Array(MAX_UPLOAD_BYTES + 1)], "big.jpg", { type: "image/jpeg" });
  const { states } = await withConverter([big, jpg("good.jpg")]);
  expect(states.get(0)?.state).toBe("failed");
  expect(states.get(0)?.error).toContain("20 MB");
  expect(states.get(1)?.state).toBe("done");
  expect((calls[0]!.body as { photos: unknown[] }).photos.length).toBe(1);
});

test("uploadPhotos: a file over the conversion input limit fails alone, unread and unconverted; the rest uploads", async () => {
  g.createImageBitmap = undefined;
  const calls = okFetch();
  const video = heic("movie.mov");
  Object.defineProperty(video, "size", { value: MAX_CONVERT_INPUT_BYTES + 1 });
  const read = spyOn(video, "arrayBuffer");
  const { states, conv } = await withConverter([video, jpg("good.jpg")]);
  expect(states.get(0)?.state).toBe("failed");
  expect(states.get(0)?.error).toContain("200 MB");
  expect(states.get(1)?.state).toBe("done");
  expect(conv.convert).not.toHaveBeenCalled();
  expect(read).not.toHaveBeenCalled();
  expect((calls[0]!.body as { photos: unknown[] }).photos.length).toBe(1);
});

test("uploadCover: a file over the conversion input limit is refused before the converter is called", async () => {
  const calls = mockFetch(() => json({}));
  const video = heic("movie.mov");
  Object.defineProperty(video, "size", { value: MAX_CONVERT_INPUT_BYTES + 1 });
  const conv = fakeConverter();
  await expect(uploadCover("e1", video, () => conv)).rejects.toThrow("200 MB");
  expect(conv.convert).not.toHaveBeenCalled();
  expect(calls.length).toBe(0);
});

test("uploadPhotos: one conversion that never finishes times out alone; the other files still upload", async () => {
  g.createImageBitmap = undefined;
  const calls = okFetch(2);
  // The first file's conversion hangs; every other one is answered. The 5 minute deadline is shortened to 1 ms.
  let asked = 0;
  class HangingWorker {
    onmessage: ((e: MessageEvent) => void) | null = null;
    onerror: ((e: ErrorEvent) => void) | null = null;
    postMessage() {
      if (asked++ > 0) queueMicrotask(() => this.onmessage?.({ data: { bytes: new Uint8Array([0xff, 0xd8, 1]).buffer } } as MessageEvent));
    }
    terminate() {}
  }
  const realWorker = g.Worker;
  const realSetTimeout = globalThis.setTimeout;
  g.Worker = HangingWorker;
  g.setTimeout = ((fn: () => void, ms?: number, ...rest: unknown[]) =>
    realSetTimeout(fn, ms === CONVERT_TIMEOUT_MS ? 1 : ms, ...rest)) as unknown;
  try {
    const states = new Map<number, Partial<UploadItem>>();
    await uploadPhotos("e1", [heic("hang.heic"), heic("a.heic", "a"), jpg("b.jpg")], (i, p) => states.set(i, { ...states.get(i), ...p }));
    expect(states.get(0)).toEqual({ state: "failed", error: "Converting this image took too long." });
    expect(states.get(1)?.state).toBe("done");
    expect(states.get(2)?.state).toBe("done");
    expect((calls[0]!.body as { photos: unknown[] }).photos.length).toBe(2);
  } finally {
    g.Worker = realWorker;
    g.setTimeout = realSetTimeout;
  }
});

test("uploadPhotos: no request at all when every file in a batch failed", async () => {
  g.createImageBitmap = undefined;
  const calls = okFetch();
  const big = new File([new Uint8Array(MAX_UPLOAD_BYTES + 1)], "big.jpg", { type: "image/jpeg" });
  const { states } = await withConverter([big]);
  expect(states.get(0)?.state).toBe("failed");
  expect(calls.length).toBe(0);
});

test("uploadPhotos: the size limit applies to the converted file, and a small original may convert under it", async () => {
  g.createImageBitmap = undefined;
  okFetch();
  const conv = fakeConverter(async () => new File([new Uint8Array(MAX_UPLOAD_BYTES + 1)], "x.jpg", { type: "image/jpeg" }));
  const { states } = await withConverter([heic("x.heic")], conv);
  expect(states.get(0)?.state).toBe("failed");
  expect(states.get(0)?.error).toContain("20 MB");
});

test("uploadPhotos: batches of 10 when a file needs converting, 100 otherwise", async () => {
  g.createImageBitmap = undefined;
  const sizes = () => {
    const calls = mockFetch((c) =>
      c.url.endsWith("/uploads")
        ? json(uploadsFor((c.body as { photos: unknown[] }).photos.length))
        : new Response(null, { status: 204 }),
    );
    return () => calls.filter((c) => c.url.endsWith("/uploads")).map((c) => (c.body as { photos: unknown[] }).photos.length);
  };
  let batches = sizes();
  await withConverter([heic("a.heic"), ...distinct(10)]);
  expect(batches()).toEqual([10, 1]);
  batches = sizes();
  await withConverter(distinct(101));
  expect(batches()).toEqual([100, 1]);
});

test("uploadPhotos: thumbnails are made only for the unique files", async () => {
  let made = 0;
  g.createImageBitmap = async () => { made++; return { width: 10, height: 10, close() {} }; };
  g.OffscreenCanvas = class {
    constructor(public width: number, public height: number) {}
    getContext() { return { drawImage() {} }; }
    convertToBlob() { return Promise.resolve(new Blob(["t"])); }
  };
  okFetch(2);
  await run([jpg("a.jpg"), jpg("copy.jpg"), jpg("copy2.jpg"), jpg("b.jpg", "zzzz")]);
  expect(made).toBe(2);
});

test("uploadPhotos: closes its converter when the run ends, and when the request fails", async () => {
  g.createImageBitmap = undefined;
  okFetch();
  expect((await withConverter([heic("a.heic")])).conv.close).toHaveBeenCalledTimes(1);
  mockFetch(() => json({ message: "not an admin" }, 403));
  const { conv, states } = await withConverter([heic("a.heic")]);
  expect(states.get(0)?.error).toBe("not an admin");
  expect(conv.close).toHaveBeenCalledTimes(1);
});

test("uploadPhotos: a link that expires mid-upload is relinked and re-PUT with the converted bytes", async () => {
  g.createImageBitmap = undefined;
  calls0 = 0;
  const calls = expiring({ advance: PAST_WINDOW });
  const { states } = await withConverter([heic("a.heic")]);
  const puts = calls.filter((c) => c.method === "PUT");
  expect(puts.map((c) => c.url)).toEqual(["https://store/0", "https://store/new"]);
  expect(await puts[1]!.blob!.text()).toBe("jpeg:a.heic");
  expect(states.get(0)?.state).toBe("done");
});

test("uploadCover: converts a file the server doesn't accept, then uploads the converted bytes", async () => {
  const calls = mockFetch((c) =>
    c.url.endsWith("/cover") ? json({ upload: { url: "https://store/cover", method: "PUT", headers: {} } }) : new Response(null, { status: 204 }),
  );
  const conv = fakeConverter();
  await uploadCover("e1", heic("c.heic"), () => conv);
  // The hash is of the converted bytes, because those are what the link is signed for.
  expect(calls[0]!.body).toEqual({ size_bytes: "jpeg:c.heic".length, sha256: await sha256Base64(new Blob(["jpeg:c.heic"])) });
  expect(await calls[1]!.blob!.text()).toBe("jpeg:c.heic");
  expect(conv.close).toHaveBeenCalledTimes(1);
});

test("uploadCover: an accepted file isn't converted", async () => {
  const calls = mockFetch((c) =>
    c.url.endsWith("/cover") ? json({ upload: { url: "https://store/cover", method: "PUT", headers: {} } }) : new Response(null, { status: 204 }),
  );
  const conv = fakeConverter();
  await uploadCover("e1", jpg("c.jpg"), () => conv);
  expect(conv.convert).not.toHaveBeenCalled();
  expect(calls.length).toBe(3);
});

test("uploadCover: refuses an oversized file, or one that won't convert, without touching the network", async () => {
  const calls = mockFetch(() => json({}));
  const big = new File([new Uint8Array(MAX_UPLOAD_BYTES + 1)], "c.jpg", { type: "image/jpeg" });
  await expect(uploadCover("e1", big)).rejects.toThrow("20 MB");
  const bad = fakeConverter(async () => { throw new Error("Couldn't read this image."); });
  await expect(uploadCover("e1", heic("c.heic"), () => bad)).rejects.toThrow("Couldn't read this image.");
  expect(calls.length).toBe(0);
  expect(bad.close).toHaveBeenCalledTimes(1);
});

test("uploadPhotos: bytes storage refuses as damaged get a message the admin can act on", async () => {
  g.createImageBitmap = undefined;
  mockFetch((c) =>
    c.url.endsWith("/uploads")
      ? json({ uploads: [target(0)] })
      : new Response("<Error><Code>BadDigest</Code></Error>", { status: 400 }),
  );
  const states = await run([jpg("a.jpg")]);
  expect(states.get(0)).toEqual({ state: "failed", error: "The file was damaged on the way to storage. Try uploading it again." });
});

test("uploadPhotos: any other 400 from storage keeps the plain message", async () => {
  g.createImageBitmap = undefined;
  mockFetch((c) =>
    c.url.endsWith("/uploads")
      ? json({ uploads: [target(0)] })
      : new Response("<Error><Code>InvalidRequest</Code></Error>", { status: 400 }),
  );
  const states = await run([jpg("a.jpg")]);
  expect(states.get(0)).toEqual({ state: "failed", error: "storage rejected the upload (400)" });
});
