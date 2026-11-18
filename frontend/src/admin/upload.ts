import { ApiError, api } from "../lib/api";
import { ACCEPTED_TYPES, DEFAULT_LINK_SECONDS, LINK_MARGIN_SECONDS, MAX_UPLOAD_BATCH } from "../lib/limits";

export type UploadState = "queued" | "uploading" | "done" | "skipped" | "failed";
export type UploadItem = { id: number; name: string; state: UploadState; error?: string };

type Presigned = { url: string; method: string; headers: Record<string, string> };
// A duplicate has no upload: event-service already holds that content.
type Target = { photo_id: string; upload?: Presigned; thumbnail?: Presigned; duplicate?: boolean };

export function chunk<T>(items: T[], size: number): T[][] {
  const out: T[][] = [];
  for (let i = 0; i < items.length; i += size) out.push(items.slice(i, i + size));
  return out;
}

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

export const isAccepted = (f: File) => ACCEPTED_TYPES.includes(f.type);
export const UNSUPPORTED = "Unsupported format. Convert HEIC, AVIF, TIFF or BMP to JPEG first.";

// A downscaled copy keeps the photo grid from downloading full-size images.
async function thumbnail(file: File): Promise<Blob | null> {
  try {
    const bmp = await createImageBitmap(file);
    const scale = Math.min(1, 480 / Math.max(bmp.width, bmp.height));
    const c = new OffscreenCanvas(Math.round(bmp.width * scale), Math.round(bmp.height * scale));
    c.getContext("2d")!.drawImage(bmp, 0, 0, c.width, c.height);
    bmp.close();
    return await c.convertToBlob({ type: "image/webp", quality: 0.8 });
  } catch {
    return null; // a photo without a thumbnail is still complete
  }
}

async function put(p: Presigned, body: Blob) {
  const r = await fetch(p.url, { method: p.method, headers: p.headers, body });
  if (!r.ok) throw new Error(`storage rejected the upload (${r.status})`);
}

// Direct-to-storage upload: request presigned URLs, PUT bytes, then confirm each photo.
// Reports every state change through `onUpdate`; never throws.
export async function uploadPhotos(
  eventId: string,
  files: File[],
  onUpdate: (index: number, patch: Partial<UploadItem>) => void,
) {
  // One pace for the whole call, so what a batch learns carries into the next.
  let pace = START_PACE;
  // A busy clock counts only time with a PUT in flight: /complete can take seconds while the
  // server re-hashes, and that must not read as a slow network.
  let putting = 0;
  let busy = 0;
  let since = 0;
  let mark = 0;
  const busyNow = () => busy + (putting > 0 ? performance.now() - since : 0);
  const entries = files.map((file, index) => ({ file, index }));
  for (const batch of chunk(entries, MAX_UPLOAD_BATCH)) {
    try {
      const thumbs = new Map<number, Blob | null>();
      const hashes = new Map<number, string>();
      await runPool(batch, PREPARE_LIMIT, async (e) => {
        thumbs.set(e.index, await thumbnail(e.file));
        hashes.set(e.index, await sha256Base64(e.file));
      });

      // Identical files in one selection are requested once; each repeat takes its first copy's outcome.
      const first = new Map<string, number>();
      const unique: typeof batch = [];
      const repeats: { index: number; of: number }[] = [];
      for (const e of batch) {
        const h = hashes.get(e.index);
        if (!h) throw new Error("Couldn't read the file to check for duplicates.");
        if (first.has(h)) repeats.push({ index: e.index, of: first.get(h)! });
        else {
          first.set(h, e.index);
          unique.push(e);
        }
      }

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
        let sent = true;
        let expired = false;
        if (putting++ === 0) since = performance.now();
        try {
          await put(t.upload!, file);
          if (thumb) await put(t.thumbnail!, thumb);
        } catch (e) {
          sent = false;
          expired = canExpire && Date.now() >= expiresAt;
          if (!expired) throw e;
        } finally {
          if (--putting === 0) busy += performance.now() - since;
          // Sampled before /complete: only a failed PUT may halve the limit.
          const now = busyNow();
          if (!expired) pace = nextLimit(pace, { bytes: file.size + (thumb?.size ?? 0), ms: now - mark, ok: sent });
          mark = now;
        }
        return sent;
      };

      await runPool(unique.map((e, i) => ({ ...e, target: res.uploads[i]! })), () => pace.limit, async ({ file, index, target }) => {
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
      // The batch request itself failed (403 for a non-admin, 413, network): fail every file in it.
      for (const { index } of batch) onUpdate(index, { state: "failed", error: (e as Error).message });
    }
  }
}

// Same direct-to-storage flow for the event's cover. Throws on failure.
export async function uploadCover(eventId: string, file: File) {
  if (!isAccepted(file)) throw new Error(UNSUPPORTED);
  try {
    const { upload } = await api<{ upload: Presigned }>(`/api/events/v1/${eventId}/cover`, {
      method: "POST",
      body: JSON.stringify({ size_bytes: file.size }),
    });
    await put(upload, file);
    await api(`/api/events/v1/${eventId}/cover/complete`, { method: "POST" });
  } catch (e) {
    // The cover routes may not be deployed yet; the server then answers 404/405.
    if (e instanceof ApiError && (e.status === 404 || e.status === 405)) throw new Error("Cover upload isn't available yet.");
    throw e;
  }
}
