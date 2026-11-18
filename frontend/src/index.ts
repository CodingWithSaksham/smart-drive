import { serve } from "bun";
import { basename } from "node:path";
import admin from "./admin/index.html";
import index from "./index.html";

const production = process.env.NODE_ENV === "production";

// Bun's HTML bundler doesn't follow `new Worker(...)`, so the converter's worker is built here and
// served beside the admin page: convert.worker.js plus the ImageMagick wasm it imports (~15 MB,
// fetched only when a file needs converting). Only /admin ever asks for these.
const built = await Bun.build({
  entrypoints: [`${import.meta.dir}/admin/convert.worker.ts`],
  target: "browser",
  minify: production,
  publicPath: "/admin/",
  naming: { entry: "convert.worker.js", asset: "[name]-[hash].[ext]" },
});
if (!built.success) throw new AggregateError(built.logs, "Building the image converter failed");
// The wasm's name carries its content hash, so browsers can keep it: every upload run starts a new worker.
const cacheFor = (path: string) => (path.endsWith(".wasm") ? "public, max-age=31536000, immutable" : "no-cache");
const converter = Object.fromEntries(
  built.outputs.map((o) => [
    `/admin/${basename(o.path)}`,
    () => new Response(o, { headers: { "Cache-Control": cacheFor(o.path) } }),
  ]),
);

// Two bundles, one origin: Caddy proxies the frontend and /api/* from the same host,
// which the OAuth cookies need. Admin code is never shipped to the user bundle.
const server = serve({
  port: Number(process.env.PORT ?? 3000),
  routes: {
    ...converter,
    "/admin": admin,
    "/admin/*": admin,
    "/*": index,
  },
  development: !production && { hmr: true, console: true },
});

console.log(`Server running at ${server.url}`);
