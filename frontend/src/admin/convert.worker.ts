import {
  AlphaAction,
  ColorSpace,
  ImageMagick,
  MagickColors,
  MagickImageInfo,
  MagickReadSettings,
  initializeImageMagick,
  type IMagickImageInfo,
  type MagickFormat,
} from "@imagemagick/magick-wasm";
import wasm from "@imagemagick/magick-wasm/magick.wasm";

export type ConvertRequest = { bytes: ArrayBuffer; format?: string };
export type ConvertReply = { bytes: ArrayBuffer } | { error: string };

const MAX_PIXELS = 50_000_000;

// Its message is shown to the admin as is; any other error is reported as an unreadable image.
class Refused extends Error {}

let ready: Promise<void> | undefined;

function refuseIfHuge({ width, height }: { width: number; height: number }) {
  if (width * height > MAX_PIXELS) {
    throw new Refused(`The image is too large to convert (${width}x${height} pixels; the limit is 50 million).`);
  }
}

function toJpeg(bytes: Uint8Array, format?: string): Uint8Array {
  // First frame only. Reading a RAW file under its own format decodes the sensor data;
  // auto-detection takes it for a TIFF and returns only the small embedded preview.
  const options = { frameIndex: 0, frameCount: 1, ...(format ? { format: format as MagickFormat } : {}) };
  const settings = new MagickReadSettings(options);
  let info: IMagickImageInfo | undefined;
  try {
    // Its own settings: a ping marks the settings it is given as ping-only.
    info = MagickImageInfo.create(bytes, new MagickReadSettings(options));
  } catch {
    // The read below reports the real error.
  }
  // Checked on the header before decoding, so a huge image is refused without allocating its pixels.
  if (info) refuseIfHuge(info);
  return ImageMagick.read(bytes, settings, (image) => {
    refuseIfHuge(image); // in case the ping failed but the read did not
    image.autoOrient();
    image.backgroundColor = MagickColors.White;
    image.alpha(AlphaAction.Remove); // flattened on white: JPEG has no transparency
    image.colorSpace = ColorSpace.sRGB;
    image.quality = 92;
    return image.write("JPEG", (data) => data.slice());
  });
}

self.onmessage = async (e: MessageEvent<ConvertRequest>) => {
  try {
    // The server publishes the wasm at an absolute path (see src/index.ts).
    ready ??= initializeImageMagick(new URL(wasm, self.location.href));
    await ready.catch(() => {
      ready = undefined; // let the next file retry the download
      throw new Refused("Couldn't load the image converter.");
    });
    const bytes = new Uint8Array(e.data.bytes);
    let out: Uint8Array;
    try {
      out = toJpeg(bytes, e.data.format);
    } catch (err) {
      // The extension may have lied about the content: retry once by sniffing the bytes.
      if (!e.data.format || err instanceof Refused) throw err;
      out = toJpeg(bytes);
    }
    const buf = out.buffer as ArrayBuffer;
    self.postMessage({ bytes: buf } satisfies ConvertReply, { transfer: [buf] });
  } catch (err) {
    self.postMessage({ error: err instanceof Refused ? err.message : "Couldn't read this image." } satisfies ConvertReply);
  }
};
