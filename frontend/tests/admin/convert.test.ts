import { afterEach, beforeEach, expect, test } from "bun:test";
import { CONVERT_TIMEOUT_MS, createConverter, formatFor, needsConversion } from "../../src/admin/convert";

// A Worker whose behaviour a test scripts: each message is answered by `reply`.
// "hold" waits for the test to call one of FakeWorker.held.
type Reply = "ok" | "error" | "crash" | "hang" | "hold";
class FakeWorker {
  static made: FakeWorker[] = [];
  static script: Reply[] = [];
  static inFlight = 0;
  static peak = 0;
  static held: (() => void)[] = [];
  onmessage: ((e: MessageEvent) => void) | null = null;
  onerror: ((e: ErrorEvent) => void) | null = null;
  terminated = false;
  received: { bytes: ArrayBuffer; format?: string }[] = [];
  constructor(public url: URL | string, public options?: WorkerOptions) {
    FakeWorker.made.push(this);
  }
  postMessage(data: { bytes: ArrayBuffer; format?: string }) {
    this.received.push(data);
    const how = FakeWorker.script.shift() ?? "ok";
    FakeWorker.peak = Math.max(FakeWorker.peak, ++FakeWorker.inFlight);
    const reply = () => {
      FakeWorker.inFlight--;
      if (this.terminated || how === "hang") return;
      if (how === "crash") this.onerror?.({ message: "boom", preventDefault() {} } as unknown as ErrorEvent);
      else this.onmessage?.({ data: how === "error" ? { error: "Couldn't read this image." } : { bytes: new Uint8Array([0xff, 0xd8, 1]).buffer } } as MessageEvent);
    };
    if (how === "hold") FakeWorker.held.push(reply);
    else setTimeout(reply, 1);
  }
  terminate() {
    this.terminated = true;
  }
}

const g = globalThis as Record<string, unknown>;
const realWorker = g.Worker;
const realSetTimeout = globalThis.setTimeout;
const realClearTimeout = globalThis.clearTimeout;
// The converter's deadline timers, captured instead of scheduled so a test fires or inspects them by hand.
let deadlines: { fire: () => void; cleared: boolean }[] = [];
beforeEach(() => {
  deadlines = [];
  g.setTimeout = ((fn: () => void, ms?: number, ...rest: unknown[]) => {
    if (ms !== CONVERT_TIMEOUT_MS) return realSetTimeout(fn, ms, ...rest);
    const d = { fire: fn, cleared: false };
    deadlines.push(d);
    return d;
  }) as unknown;
  g.clearTimeout = ((id: unknown) => {
    const d = deadlines.find((x) => x === id);
    if (d) d.cleared = true;
    else realClearTimeout(id as Parameters<typeof clearTimeout>[0]);
  }) as unknown;
  FakeWorker.made = [];
  FakeWorker.script = [];
  FakeWorker.inFlight = 0;
  FakeWorker.peak = 0;
  FakeWorker.held = [];
  g.Worker = FakeWorker;
});
afterEach(() => {
  g.Worker = realWorker;
  g.setTimeout = realSetTimeout;
  g.clearTimeout = realClearTimeout;
});

const heic = (name = "IMG_1.HEIC") => new File(["heic-bytes"], name, { type: "" });

test("needsConversion is true for anything the server doesn't accept, including an empty type", () => {
  expect(needsConversion(new File(["x"], "a.jpg", { type: "image/jpeg" }))).toBe(false);
  expect(needsConversion(new File(["x"], "a.webp", { type: "image/webp" }))).toBe(false);
  expect(needsConversion(heic())).toBe(true);
  expect(needsConversion(new File(["x"], "a.avif", { type: "image/avif" }))).toBe(true);
});

test("formatFor maps every supported extension, case-insensitively, and nothing else", () => {
  const formats: Record<string, string> = {
    heic: "HEIC", heif: "HEIF", avif: "AVIF", tif: "TIFF", tiff: "TIFF", bmp: "BMP", jxl: "JXL", jp2: "JP2", psd: "PSD",
    dng: "DNG", cr2: "CR2", cr3: "CR3", nef: "NEF", arw: "ARW", raf: "RAF", orf: "ORF", rw2: "RW2",
  };
  for (const [ext, format] of Object.entries(formats)) {
    expect(formatFor(`photo.${ext}`)).toBe(format);
    expect(formatFor(`PHOTO.${ext.toUpperCase()}`)).toBe(format);
  }
  expect(formatFor("noextension")).toBeUndefined();
  expect(formatFor("photo.xyz")).toBeUndefined();
  expect(formatFor("heic")).toBeUndefined(); // a name, not an extension
});

test("no worker is created until the first convert, and none when nothing is converted", async () => {
  const c = createConverter();
  expect(FakeWorker.made.length).toBe(0);
  c.close();
  expect(FakeWorker.made.length).toBe(0);
  const d = createConverter();
  await d.convert(heic());
  expect(FakeWorker.made.length).toBe(1);
  expect(FakeWorker.made[0]!.options).toEqual({ type: "module" });
  d.close();
});

test("convert returns a JPEG File named <stem>.jpg and sends the extension's format", async () => {
  const c = createConverter();
  const out = await c.convert(heic("My.Holiday.HEIC"));
  expect(out.name).toBe("My.Holiday.jpg");
  expect(out.type).toBe("image/jpeg");
  expect(new Uint8Array(await out.arrayBuffer())).toEqual(new Uint8Array([0xff, 0xd8, 1]));
  const sent = FakeWorker.made[0]!.received[0]!;
  expect(sent.format).toBe("HEIC");
  expect(new TextDecoder().decode(sent.bytes)).toBe("heic-bytes");
  c.close();
});

test("a file with an unknown extension is sent without a format", async () => {
  const c = createConverter();
  await c.convert(new File(["x"], "mystery.bin", { type: "" }));
  expect(FakeWorker.made[0]!.received[0]!.format).toBeUndefined();
  c.close();
});

test("one file at a time, in order, on one worker", async () => {
  const c = createConverter();
  const done = await Promise.all([c.convert(heic("a.heic")), c.convert(heic("b.heic")), c.convert(heic("c.heic"))]);
  expect(done.map((f) => f.name)).toEqual(["a.jpg", "b.jpg", "c.jpg"]);
  expect(FakeWorker.peak).toBe(1);
  expect(FakeWorker.made.length).toBe(1);
  c.close();
});

test("a conversion error rejects only that file and keeps the worker", async () => {
  FakeWorker.script = ["error"];
  const c = createConverter();
  await expect(c.convert(heic("bad.heic"))).rejects.toThrow("Couldn't read this image.");
  await c.convert(heic("good.heic"));
  expect(FakeWorker.made.length).toBe(1);
  c.close();
});

test("a worker crash rejects that file with a readable message, then a new worker serves the next", async () => {
  FakeWorker.script = ["crash"];
  const c = createConverter();
  const first = c.convert(heic("a.heic"));
  const second = c.convert(heic("b.heic")); // queued behind the crash
  await expect(first).rejects.toThrow("The image converter stopped unexpectedly.");
  expect((await second).name).toBe("b.jpg");
  expect(FakeWorker.made.length).toBe(2);
  expect(FakeWorker.made[0]!.terminated).toBe(true);
  c.close();
});

test("an idle close keeps the shared worker for another run; the last close terminates it", async () => {
  const a = createConverter();
  const b = createConverter();
  await a.convert(heic());
  await b.convert(heic());
  a.close();
  expect(FakeWorker.made.map((w) => w.terminated)).toEqual([false]);
  expect((await b.convert(heic("later.heic"))).name).toBe("later.jpg");
  b.close();
  expect(FakeWorker.made.map((w) => w.terminated)).toEqual([true]);
});

test("close rejects a conversion still waiting", async () => {
  FakeWorker.script = ["hang"];
  const c = createConverter();
  const stuck = c.convert(heic());
  await new Promise((r) => setTimeout(r, 5));
  c.close();
  await expect(stuck).rejects.toThrow("closed");
});

const tick = () => new Promise((r) => realSetTimeout(r, 5));

test("a conversion that never replies is cut off at the deadline: that file fails, its worker is terminated, the next gets a new one", async () => {
  FakeWorker.script = ["hang"];
  const c = createConverter();
  const stuck = c.convert(heic("a.heic"));
  const next = c.convert(heic("b.heic")); // queued behind the hang
  await tick();
  expect(deadlines).toHaveLength(1);
  deadlines[0]!.fire();
  await expect(stuck).rejects.toThrow("Converting this image took too long.");
  expect(FakeWorker.made[0]!.terminated).toBe(true);
  expect((await next).name).toBe("b.jpg");
  expect(FakeWorker.made.length).toBe(2);
  expect(FakeWorker.made[1]!.terminated).toBe(false);
  c.close();
});

test("the deadline is 5 minutes, long enough to download the converter and decode a large RAW file", () => {
  expect(CONVERT_TIMEOUT_MS).toBe(5 * 60 * 1000);
});

test("the deadline timer is cleared on a reply, an error reply, a crash and close", async () => {
  FakeWorker.script = ["ok", "error", "crash", "hang"];
  const c = createConverter();
  await c.convert(heic("a.heic"));
  await c.convert(heic("b.heic")).catch(() => {});
  await c.convert(heic("c.heic")).catch(() => {});
  const stuck = c.convert(heic("d.heic"));
  await tick();
  expect(deadlines.map((d) => d.cleared)).toEqual([true, true, true, false]);
  c.close();
  await stuck.catch(() => {});
  expect(deadlines.map((d) => d.cleared)).toEqual([true, true, true, true]);
});

test("formatFor ignores a name that only matches an inherited property", () => {
  expect(formatFor("a.constructor")).toBeUndefined();
  expect(formatFor("a.tostring")).toBeUndefined();
});

test("a dispatch that throws rejects the file and clears its deadline", async () => {
  const realSet = globalThis.setTimeout;
  const realClear = globalThis.clearTimeout;
  const realPost = FakeWorker.prototype.postMessage;
  const armed: unknown[] = [];
  const cleared: unknown[] = [];
  globalThis.setTimeout = ((fn: () => void, ms?: number) => {
    const id = realSet(fn, ms);
    if (ms === CONVERT_TIMEOUT_MS) armed.push(id);
    return id;
  }) as unknown as typeof setTimeout;
  globalThis.clearTimeout = ((id: Parameters<typeof realClear>[0]) => {
    cleared.push(id);
    realClear(id);
  }) as typeof clearTimeout;
  FakeWorker.prototype.postMessage = () => {
    throw new Error("could not clone");
  };
  try {
    const converter = createConverter();
    await expect(converter.convert(new File(["x"], "a.heic"))).rejects.toThrow("could not clone");
    expect(armed).toHaveLength(1);
    expect(cleared).toContain(armed[0]);
    converter.close();
  } finally {
    globalThis.setTimeout = realSet;
    globalThis.clearTimeout = realClear;
    FakeWorker.prototype.postMessage = realPost;
  }
});

test("two converters share one worker and one queue", async () => {
  const a = createConverter();
  const b = createConverter();
  const done = await Promise.all([a.convert(heic("a.heic")), b.convert(heic("b.heic"))]);
  expect(done.map((f) => f.name)).toEqual(["a.jpg", "b.jpg"]);
  expect(FakeWorker.made.length).toBe(1);
  expect(FakeWorker.peak).toBe(1); // b's postMessage waited for a's reply
  a.close();
  b.close();
});

test("closing one converter leaves another's file running", async () => {
  FakeWorker.script = ["hold"];
  const a = createConverter();
  const b = createConverter();
  const running = a.convert(heic("a.heic"));
  const queued = b.convert(heic("b.heic"));
  await tick();
  b.close();
  await expect(queued).rejects.toThrow("closed");
  expect(FakeWorker.made[0]!.terminated).toBe(false);
  FakeWorker.held[0]!();
  expect((await running).name).toBe("a.jpg");
  expect(FakeWorker.made[0]!.received).toHaveLength(1);
  a.close();
});

test("closing the owner of the in-flight file terminates the worker", async () => {
  FakeWorker.script = ["hang"];
  const a = createConverter();
  const b = createConverter();
  const stuck = a.convert(heic("a.heic"));
  const next = b.convert(heic("b.heic"));
  await tick();
  a.close();
  await expect(stuck).rejects.toThrow("closed");
  expect(FakeWorker.made[0]!.terminated).toBe(true);
  expect((await next).name).toBe("b.jpg");
  expect(FakeWorker.made.length).toBe(2);
  expect(FakeWorker.made[1]!.terminated).toBe(false);
  b.close();
});

test("a timeout fails only the running file", async () => {
  FakeWorker.script = ["hang"];
  const a = createConverter();
  const b = createConverter();
  const stuck = a.convert(heic("a.heic"));
  const next = b.convert(heic("b.heic"));
  await tick();
  expect(deadlines).toHaveLength(1);
  deadlines[0]!.fire();
  await expect(stuck).rejects.toThrow("Converting this image took too long.");
  expect((await next).name).toBe("b.jpg");
  expect(FakeWorker.made.map((w) => w.terminated)).toEqual([true, false]);
  a.close();
  b.close();
});
