import { serve } from "bun";
import admin from "./admin/index.html";
import index from "./index.html";

// Two bundles, one origin: Caddy proxies the frontend and /api/* from the same host,
// which the OAuth cookies need. Admin code is never shipped to the user bundle.
const server = serve({
  port: Number(process.env.PORT ?? 3000),
  routes: {
    "/admin": admin,
    "/admin/*": admin,
    "/*": index,
  },
  development: process.env.NODE_ENV !== "production" && { hmr: true, console: true },
});

console.log(`Server running at ${server.url}`);
