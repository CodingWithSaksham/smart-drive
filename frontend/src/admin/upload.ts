import { ApiError, api, getLimits } from "../lib/api";
import { DEFAULT_LINK_SECONDS, LINK_MARGIN_SECONDS, MAX_CONVERT_INPUT_BYTES, MAX_UPLOAD_BATCH, MAX_UPLOAD_BYTES } from "../lib/limits";
import { createConverter, needsConversion, type Converter } from "./convert";

export type UploadState = "queued" | "converting" | "uploading" | "done" | "skipped" | "failed";
export type UploadItem = { id: number; name: string; state: UploadState; error?: string };

type Presigned = { url: string; method: string; headers: Record<string, string> };
// A duplicate has no upload: event-service already holds that content.
type Target = { photo_id: string; upload?: Presigned; thumbnail?: Presigned; duplicate?: boolean };

export function chunk<T>(items: T[], size: number): T[][] {
  const out: T[][] = [];
  for (let i = 0; i < items.length; i += size) out.push(items.slice(i, i + size));
  return out;
}

// Converted copies stay in memory until their batch is done, so batches shrink when any file converts.
const CONVERTING_BATCH = 10;

// Hashing and thumbnails are CPU-bound, so more workers than this would not go faster.
const PREPARE_LIMIT = 4;
const MIN_LIMIT = 1;
const MAX_LIMIT = 6; // browsers open 6 connections per host on HTTP/1.1

// Upload concurrency feedback: `n`, `bytes` and `ms` accumulate over the current window.
export type Pace = { limit: number; rate: number | null; n: number; bytes: number; ms: number };
export type Sample = { bytes: number; ms: number; ok: boolean };
export const START_PACE: Pace = { limit: 2, rate: null, n: 0, bytes: 0, ms: 0 };

// Pure: takes the pace and one finished PUT, returns the next pace. A window is `limit` PUTs;
// its bytes/ms is compared with the previous window's and the limit steps up, down or stays.
export function nextLimit(pace: Pace, sample: Sample): Pace {
  if (!sample.ok) return { ...START_PACE, limit: Math.max(MIN_LIMIT, Math.floor(pace.limit / 2)) };
  const n = pace.n + 1;
  const bytes = pace.bytes + sample.bytes;
  const ms = pace.ms + sample.ms;
  if (n < pace.limit) return { ...pace, n, bytes, ms };
  const rate = bytes / Math.max(ms, 1);
  const step = pace.rate === null || rate >= pace.rate * 1.1 ? 1 : rate <= pace.rate * 0.9 ? -1 : 0;
  return { limit: Math.min(MAX_LIMIT, Math.max(MIN_LIMIT, pace.limit + step)), rate, n: 0, bytes: 0, ms: 0 };
}

// Turns finished PUTs into the upload limit. Its clock counts only time with a PUT in flight:
// /complete can take seconds while the server re-hashes, and that must not read as a slow network.
export function createPacer(now: () => number = () => performance.now()) {
  let pace = START_PACE;
  let putting = 0;
  let busy = 0;
  let since = 0;
  let mark = 0;
  return {
    limit: () => pace.limit,
    started() {
      if (putting++ === 0) since = now();
    },
    // `ok` is undefined for a PUT that says nothing about the network: an expired link.
    // shortcut: an expired PUT overlapping a sampled one skews that window's rate and can move the limit by one, track each attempt's interval if limits ever swing visibly.
    finished(bytes: number, ok?: boolean) {
      if (--putting === 0) busy += now() - since;
      const at = busy + (putting > 0 ? now() - since : 0);
      if (ok !== undefined) pace = nextLimit(pace, { bytes, ms: at - mark, ok });
      mark = at;
    },
  };
}
export type Pacer = ReturnType<typeof createPacer>;

// Runs `work` over every item with at most `limit` in flight; a function is re-read before each item,
// so the pool shrinks by not starting new items and grows as soon as the limit rises.
// A rejected item is swallowed so it cannot strand the rest of the queue.
export async function runPool<T>(items: T[], limit: number | (() => number), work: (item: T) => Promise<void>) {
  const max = typeof limit === "function" ? limit : () => limit;
  let next = 0;
  let active = 0;
  await new Promise<void>((resolve) => {
    const pump = () => {
      while (next < items.length && active < Math.max(MIN_LIMIT, max())) {
        const item = items[next++]!;
        active++;
        (async () => work(item))()
          .catch(() => {
            /* the caller records failures per item */
          })
          .finally(() => {
            active--;
            pump();
          });
      }
      if (active === 0 && next >= items.length) resolve();
    };
    pump();
  });
}

// Standard base64 of the SHA-256, the spelling event-service requires.
export async function sha256Base64(file: Blob): Promise<string> {
  const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", await file.arrayBuffer()));
  return btoa(String.fromCharCode(...digest));
}

type Limits = { bytes: number; batch: number };

// The server's limits, so a changed MAX_IMAGE_SIZE_MB needs no frontend release; the built-in ones cover a failed request.
export async function loadLimits(): Promise<Limits> {
  try {
    const l = await getLimits();
    if (Number.isInteger(l.max_upload_bytes) && l.max_upload_bytes > 0 && Number.isInteger(l.max_upload_batch) && l.max_upload_batch > 0) return { bytes: l.max_upload_bytes, batch: l.max_upload_batch };
  } catch {
    /* fall through to the defaults */
  }
  return { bytes: MAX_UPLOAD_BYTES, batch: MAX_UPLOAD_BATCH };
}

// The file that will actually be sent: converted when the server wouldn't accept it, and within the size limit.
async function prepare(file: File, converter: Converter, limits: Limits, onConvert?: () => void): Promise<File> {
  return fits(await convertIfNeeded(file, converter, onConvert), limits);
}

async function convertIfNeeded(file: File, converter: Converter, onConvert?: () => void): Promise<File> {
  if (file.size === 0) throw new Error("Empty file.");
  if (!needsConversion(file)) return file;
  if (file.size > MAX_CONVERT_INPUT_BYTES) {
    throw new Error(`Too large to convert: ${(file.size / 2 ** 20).toFixed(0)} MB (the limit is ${MAX_CONVERT_INPUT_BYTES / 2 ** 20} MB).`);
  }
  onConvert?.();
  return converter.convert(file);
}

function fits(file: File, limits: Limits): File {
  if (file.size > limits.bytes) {
    throw new Error(`Too large: ${(file.size / 2 ** 20).toFixed(1)} MB (the limit is ${limits.bytes / 2 ** 20} MB).`);
  }
  return file;
}

export const COVER_MAX_SIDE = 1600;

// Null when undecodable, or already within maxSide if onlyIfLarger; callers then keep the original.
export async function downscale(file: Blob, maxSide: number, type: string, quality: number, onlyIfLarger = false): Promise<Blob | null> {
  try {
    const bmp = await createImageBitmap(file);
    const scale = Math.min(1, maxSide / Math.max(bmp.width, bmp.height));
    if (onlyIfLarger && scale === 1) {
      bmp.close();
      return null;
    }
    const c = new OffscreenCanvas(Math.round(bmp.width * scale), Math.round(bmp.height * scale));
    const ctx = c.getContext("2d")!;
    if (type === "image/jpeg") {
      // JPEG has no alpha, so transparent pixels would turn black.
      ctx.fillStyle = "#fff";
      ctx.fillRect(0, 0, c.width, c.height);
    }
    ctx.drawImage(bmp, 0, 0, c.width, c.height);
    bmp.close();
    return await c.convertToBlob({ type, quality });
  } catch {
    return null;
  }
}

// A downscaled copy keeps the photo grid from downloading full-size images.
// A photo without a thumbnail is still complete, so null is fine.
const thumbnail = (file: File) => downscale(file, 480, "image/webp", 0.8);

async function put(p: Presigned, body: Blob) {
  const r = await fetch(p.url, { method: p.method, headers: p.headers, body });
  if (r.ok) return;
  // BadDigest: the bytes that arrived don't match the SHA-256 signed into the link.
  if (r.status === 400 && (await r.text().catch(() => "")).includes("BadDigest")) {
    throw new Error("The file was damaged on the way to storage. Try uploading it again.");
  }
  throw new Error(`storage rejected the upload (${r.status})`);
}

// Direct-to-storage upload: request presigned URLs, PUT bytes, then confirm each photo.
// Reports every state change through `onUpdate`; never throws. Each call owns its converter.
export async function uploadPhotos(
  eventId: string,
  files: File[],
  onUpdate: (index: number, patch: Partial<UploadItem>) => void,
  makeConverter: () => Converter = createConverter,
  pacer: Pacer = createPacer(), // one for the whole call, so what a batch learns carries into the next
) {
  const converter = makeConverter();
  try {
    await uploadAll(eventId, files, onUpdate, converter, pacer, await loadLimits());
  } finally {
    converter.close();
  }
}

async function uploadAll(
  eventId: string,
  files: File[],
  onUpdate: (index: number, patch: Partial<UploadItem>) => void,
  converter: Converter,
  pacer: Pacer,
  limits: Limits,
) {
  const entries = files.map((file, index) => ({ file, index }));
  for (const batch of chunk(entries, files.some(needsConversion) ? Math.min(CONVERTING_BATCH, limits.batch) : limits.batch)) {
    // Files that survive preparation, holding the file to send (converted when it had to be).
    const ready: typeof batch = [];
    try {
      const hashes = new Map<number, string>();
      await runPool(batch, PREPARE_LIMIT, async (e) => {
        try {
          const file = await prepare(e.file, converter, limits, () => onUpdate(e.index, { state: "converting" }));
          hashes.set(e.index, await sha256Base64(file));
          ready.push({ file, index: e.index });
        } catch (err) {
          // A file that can't be prepared fails by itself and stays out of the request.
          onUpdate(e.index, { state: "failed", error: (err as Error).message });
        }
      });
      ready.sort((a, b) => a.index - b.index);

      // Identical files in one selection are requested once; each repeat takes its first copy's outcome.
      const first = new Map<string, number>();
      const unique: typeof batch = [];
      const repeats: { index: number; of: number }[] = [];
      for (const e of ready) {
        const h = hashes.get(e.index)!;
        if (first.has(h)) repeats.push({ index: e.index, of: first.get(h)! });
        else {
          first.set(h, e.index);
          unique.push(e);
        }
      }

      if (unique.length === 0) continue;
      // Only the files that will be uploaded get a thumbnail.
      const thumbs = new Map<number, Blob | null>();
      await runPool(unique, PREPARE_LIMIT, async (e) => {
        thumbs.set(e.index, await thumbnail(e.file));
      });

      const request = (list: typeof batch) =>
        api<{ uploads: Target[]; expires_in_seconds?: number }>(`/api/events/v1/${eventId}/uploads`, {
          method: "POST",
          body: JSON.stringify({
            photos: list.map((e) => ({
              size_bytes: e.file.size,
              sha256: hashes.get(e.index),
              ...(thumbs.get(e.index) ? { thumbnail_size_bytes: thumbs.get(e.index)!.size } : {}),
            })),
          }),
        });
      // 409 upload_conflict: another request stored the same content first; asking again returns its row.
      const requestOnce = (list: typeof batch) =>
        request(list).catch((e) => (e instanceof ApiError && e.status === 409 ? request(list) : Promise.reject(e)));
      const res = await requestOnce(unique);
      // Wall clock, not performance.now(): it keeps counting while a tab is suspended, as the link's life does.
      const expiresAt = Date.now() + ((res.expires_in_seconds ?? DEFAULT_LINK_SECONDS) - LINK_MARGIN_SECONDS) * 1000;
      const failures = new Map<number, string>();

      // One round of PUTs, sampled for the pace. With `canExpire`, a failure at or past the link window
      // returns false and is not sampled: an expired link says nothing about the network.
      const send = async (file: File, thumb: Blob | null | undefined, t: Target, canExpire: boolean) => {
        let ok: boolean | undefined = true;
        pacer.started();
        try {
          await put(t.upload!, file);
          if (thumb) await put(t.thumbnail!, thumb);
        } catch (e) {
          ok = canExpire && Date.now() >= expiresAt ? undefined : false;
          if (ok === false) throw e;
        } finally {
          // Reported before /complete: only a failed PUT may halve the limit.
          pacer.finished(file.size + (thumb?.size ?? 0), ok);
        }
        return ok === true;
      };

      await runPool(unique.map((e, i) => ({ ...e, target: res.uploads[i]! })), pacer.limit, async ({ file, index, target }) => {
        if (target.duplicate || !target.upload) return onUpdate(index, { state: "skipped" });
        onUpdate(index, { state: "uploading" });
        try {
          let id = target.photo_id;
          if (!(await send(file, target.thumbnail ? thumbs.get(index) : null, target, true))) {
            // At most one relink per file: a failure of this second round is final.
            const fresh = (await requestOnce([{ file, index }])).uploads[0];
            if (!fresh || fresh.duplicate || !fresh.upload) return onUpdate(index, { state: "skipped" });
            id = fresh.photo_id; // can differ from the first id if that row failed meanwhile
            await send(file, fresh.thumbnail ? thumbs.get(index) : null, fresh, false);
          }
          await api(`/api/events/v1/${eventId}/photos/${id}/complete`, { method: "POST" });
          onUpdate(index, { state: "done" });
        } catch (e) {
          failures.set(index, (e as Error).message);
          onUpdate(index, { state: "failed", error: (e as Error).message });
        }
      });
      // Only now: a repeat is "already uploaded" only if its first copy got there.
      for (const { index, of } of repeats) {
        const error = failures.get(of);
        onUpdate(index, error === undefined ? { state: "skipped" } : { state: "failed", error });
      }
    } catch (e) {
      // The batch request itself failed (403 for a non-admin, 413, network): fail every file still in it.
      for (const { index } of ready) onUpdate(index, { state: "failed", error: (e as Error).message });
    }
  }
}

// Same direct-to-storage flow for the event's cover. Throws on failure.
export async function uploadCover(eventId: string, file: File, makeConverter: () => Converter = createConverter) {
  const converter = makeConverter();
  try {
    file = await convertIfNeeded(file, converter);
  } finally {
    converter.close();
  }
  const small = await downscale(file, COVER_MAX_SIDE, "image/jpeg", 0.85, true);
  if (small) file = new File([small], `${file.name.replace(/\.[^.]+$/, "")}.jpg`, { type: "image/jpeg" });
  // Checked after shrinking: a cover is sent at most COVER_MAX_SIDE wide, so only those bytes must fit.
  file = fits(file, await loadLimits());
  const { upload_id, upload } = await api<{ upload_id: string; upload: Presigned }>(`/api/events/v1/${eventId}/cover`, {
    method: "POST",
    body: JSON.stringify({ size_bytes: file.size, sha256: await sha256Base64(file) }),
  });
  await put(upload, file);
  await api(`/api/events/v1/${eventId}/cover/complete`, { method: "POST", body: JSON.stringify({ upload_id }) });
}
