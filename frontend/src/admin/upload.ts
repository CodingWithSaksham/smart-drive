import { ApiError, api } from "../lib/api";
import { ACCEPTED_TYPES, MAX_UPLOAD_BATCH } from "../lib/limits";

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

// Runs `work` over every item with at most `limit` in flight. `work` must not throw:
// a rejected item would otherwise end its worker and strand the rest of the queue.
export async function runPool<T>(items: T[], limit: number, work: (item: T) => Promise<void>) {
  let next = 0;
  const worker = async () => {
    while (next < items.length) {
      const item = items[next++]!;
      try {
        await work(item);
      } catch {
        /* the caller records failures per item */
      }
    }
  };
  await Promise.all(Array.from({ length: Math.min(limit, items.length) }, worker));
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
  concurrency = 4,
) {
  const entries = files.map((file, index) => ({ file, index }));
  for (const batch of chunk(entries, MAX_UPLOAD_BATCH)) {
    try {
      const thumbs = new Map<number, Blob | null>();
      const hashes = new Map<number, string>();
      await runPool(batch, concurrency, async (e) => {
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

      const request = () =>
        api<{ uploads: Target[] }>(`/api/events/v1/${eventId}/uploads`, {
          method: "POST",
          body: JSON.stringify({
            photos: unique.map((e) => ({
              size_bytes: e.file.size,
              sha256: hashes.get(e.index),
              ...(thumbs.get(e.index) ? { thumbnail_size_bytes: thumbs.get(e.index)!.size } : {}),
            })),
          }),
        });
      // 409 upload_conflict: another request stored the same content first; asking again returns its row.
      const res = await request().catch((e) => (e instanceof ApiError && e.status === 409 ? request() : Promise.reject(e)));
      const failures = new Map<number, string>();

      await runPool(unique.map((e, i) => ({ ...e, target: res.uploads[i]! })), concurrency, async ({ file, index, target }) => {
        if (target.duplicate || !target.upload) return onUpdate(index, { state: "skipped" });
        onUpdate(index, { state: "uploading" });
        try {
          await put(target.upload, file);
          const thumb = thumbs.get(index);
          if (target.thumbnail && thumb) await put(target.thumbnail, thumb);
          await api(`/api/events/v1/${eventId}/photos/${target.photo_id}/complete`, { method: "POST" });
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
