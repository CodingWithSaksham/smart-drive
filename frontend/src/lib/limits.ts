// The server accepts these formats, decided by sniffing the stored bytes.
// HEIC, AVIF, TIFF and BMP must be converted before upload; RAW is refused.
export const ACCEPTED_TYPES = ["image/jpeg", "image/png", "image/webp", "image/gif"];
export const MAX_UPLOAD_BATCH = 100; // event-service MAX_UPLOAD_BATCH default
export const DEFAULT_LINK_SECONDS = 900; // presigned PUT life when /uploads omits expires_in_seconds
export const LINK_MARGIN_SECONDS = 60; // a failure this close to expiry is treated as an expired link
