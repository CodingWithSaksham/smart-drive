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

// One per upload run, so closing it cannot break another run. The Worker, and the wasm it
// downloads, are created on the first convert; a run with nothing to convert never pays for them.
export function createConverter(): Converter {
  let worker: Worker | undefined;
  let cancel: (() => void) | undefined;
  let closed = false;
  let tail: Promise<unknown> = Promise.resolve(); // one file at a time: wasm memory is the limit

  const drop = () => {
    worker?.terminate();
    worker = undefined;
  };

  const send = (bytes: ArrayBuffer, format?: string) =>
    new Promise<ArrayBuffer>((resolve, reject) => {
      if (closed) return reject(new Error("The converter was closed."));
      const w = (worker ??= new Worker(WORKER_URL, { type: "module" }));
      // A synchronous decode can't be interrupted, so killing its worker is the only way to stop a hung one.
      const timer = setTimeout(() => {
        drop();
        reject(new Error("Converting this image took too long."));
      }, CONVERT_TIMEOUT_MS);
      cancel = () => {
        clearTimeout(timer);
        reject(new Error("The converter was closed."));
      };
      w.onmessage = (e: MessageEvent<ConvertReply>) => {
        clearTimeout(timer);
        "error" in e.data ? reject(new Error(e.data.error)) : resolve(e.data.bytes);
      };
      w.onerror = (e) => {
        e.preventDefault();
        clearTimeout(timer);
        drop(); // a crashed worker is not reused; the next file gets a fresh one
        reject(new Error("The image converter stopped unexpectedly."));
      };
      try {
        w.postMessage({ bytes, format }, [bytes]);
      } catch (e) {
        clearTimeout(timer); // left armed, it would later kill the worker of whichever file is running then
        reject(e as Error);
      }
    });

  return {
    convert(file) {
      const run = tail.then(async () => {
        const bytes = await send(await file.arrayBuffer(), formatFor(file.name));
        return new File([bytes], `${file.name.replace(/\.[^.]*$/, "")}.jpg`, { type: "image/jpeg" });
      });
      tail = run.catch(() => {});
      return run;
    },
    close() {
      closed = true;
      cancel?.();
      drop();
    },
  };
}
