// The server accepts these formats, decided by sniffing the stored bytes.
// Anything else (HEIC, AVIF, TIFF, RAW...) is converted to JPEG in the browser first.
export const ACCEPTED_TYPES = ["image/jpeg", "image/png", "image/webp", "image/gif"];
export const MAX_UPLOAD_BYTES = 20 * 1024 * 1024; // fallback for event-service MAX_IMAGE_SIZE_MB, used only when GET /limits fails
export const MAX_UPLOAD_BATCH = 100; // fallback for event-service MAX_UPLOAD_BATCH, used only when GET /limits fails
export const DEFAULT_LINK_SECONDS = 900; // presigned PUT life when /uploads omits expires_in_seconds
export const LINK_MARGIN_SECONDS = 60; // a failure this close to expiry is treated as an expired link
export const MAX_CONVERT_INPUT_BYTES = 200 * 1024 * 1024; // the converter reads the whole file into memory, so a huge drop would crash the tab
