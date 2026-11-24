import { ACCEPTED_TYPES } from "../lib/limits";
import type { ConvertReply } from "./convert.worker";

// Browsers often report an empty type for HEIC, so "not accepted" is the test, not "known unsupported".
export const needsConversion = (f: File) => !ACCEPTED_TYPES.includes(f.type);

const FORMATS: Record<string, string> = {
  heic: "HEIC", heif: "HEIF", avif: "AVIF", tif: "TIFF", tiff: "TIFF", bmp: "BMP", jxl: "JXL", jp2: "JP2", psd: "PSD",
  dng: "DNG", cr2: "CR2", cr3: "CR3", nef: "NEF", arw: "ARW", raf: "RAF", orf: "ORF", rw2: "RW2",
};

// The format is passed rather than sniffed because RAW files look like TIFF to auto-detection.
export const formatFor = (name: string): string | undefined => {
  const extension = name.includes(".") ? name.slice(name.lastIndexOf(".") + 1).toLowerCase() : "";
  return Object.hasOwn(FORMATS, extension) ? FORMATS[extension] : undefined;
};

// Bun's bundler leaves `new Worker(new URL(...))` alone, so src/index.ts builds the worker and serves it here.
const WORKER_URL = "/admin/convert.worker.js";

// Per request: covers downloading the 15 MB converter on a slow connection and decoding a large RAW file.
export const CONVERT_TIMEOUT_MS = 5 * 60 * 1000;

export type Converter = { convert(file: File): Promise<File>; close(): void };

const closedError = () => new Error("The converter was closed.");

// One worker and one queue per tab, so two upload runs never hold two decoded images in memory.
// The Worker, and the wasm it downloads, are created on the first convert; a run with nothing to
// convert never pays for them. The last converter to close terminates it, freeing that memory.
let worker: Worker | undefined;
let tail: Promise<unknown> = Promise.resolve(); // one file at a time: wasm memory is the limit
let running: { owner: symbol; cancel(): void } | undefined;
let open = 0;

const drop = () => {
  worker?.terminate();
  worker = undefined;
};

const send = (owner: symbol, bytes: ArrayBuffer, format?: string) =>
  new Promise<ArrayBuffer>((resolve, reject) => {
    const w = (worker ??= new Worker(WORKER_URL, { type: "module" }));
    const finish = () => {
      clearTimeout(timer);
      running = undefined;
    };
    // A synchronous decode can't be interrupted, so killing its worker is the only way to stop a hung one.
    const timer = setTimeout(() => {
      finish();
      drop();
      reject(new Error("Converting this image took too long."));
    }, CONVERT_TIMEOUT_MS);
    running = {
      owner,
      cancel() {
        finish();
        drop();
        reject(closedError());
      },
    };
    w.onmessage = (e: MessageEvent<ConvertReply>) => {
      finish();
      "error" in e.data ? reject(new Error(e.data.error)) : resolve(e.data.bytes);
    };
    w.onerror = (e) => {
      e.preventDefault();
      finish();
      drop(); // a crashed worker is not reused; the next file gets a fresh one
      reject(new Error("The image converter stopped unexpectedly."));
    };
    try {
      w.postMessage({ bytes, format }, [bytes]);
    } catch (e) {
      finish(); // left armed, it would later kill the worker of whichever file is running then
      reject(e as Error);
    }
  });

// One per upload run, so closing it fails only that run's files.
export function createConverter(): Converter {
  const me = Symbol();
  const queued = new Set<(e: Error) => void>(); // rejecters of this run's files not yet sent
  let closed = false;
  open++;

  return {
    convert(file) {
      return new Promise<File>((resolve, reject) => {
        if (closed) return reject(closedError());
        queued.add(reject);
        tail = tail.then(async () => {
          if (!queued.delete(reject)) return; // rejected by close while it waited
          try {
            const bytes = await file.arrayBuffer();
            if (closed) throw closedError();
            const out = await send(me, bytes, formatFor(file.name));
            resolve(new File([out], `${file.name.replace(/\.[^.]*$/, "")}.jpg`, { type: "image/jpeg" }));
          } catch (e) {
            reject(e as Error);
          }
        });
      });
    },
    close() {
      if (closed) return;
      closed = true;
      for (const reject of queued) reject(closedError());
      queued.clear();
      if (running?.owner === me) running.cancel();
      if (--open === 0) drop();
    },
  };
}
