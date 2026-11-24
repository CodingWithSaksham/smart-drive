import { afterEach, beforeEach, expect, mock, test } from "bun:test";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { setSession } from "../../src/lib/api";
import { Admin } from "../../src/admin/Admin";

type Call = { url: string; method: string };
const realFetch = globalThis.fetch;
let calls: Call[] = [];
let uploads: unknown = [{ photo_id: "p0", upload: { url: "https://store/0", method: "PUT", headers: {} } }];
let events: { id: string; name: string; photo_count: number; created_at: string }[] = [];

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

// A tiny fake of event-service plus storage. The cover route answers 404.
function serve(url: string, method: string): Response {
  if (url.startsWith("/api/events/v1/?")) return json({ events, total: events.length });
  if (url === "/api/events/v1/" && method === "POST") return json({ id: "e1", name: "Pro Night", photo_count: 0, created_at: "" });
  if (url.endsWith("/cover")) return json({ message: "not found" }, 404);
  if (url.endsWith("/uploads"))
    return json({ uploads });
  return new Response(null, { status: 204 });
}

beforeEach(() => {
  calls = [];
  events = [];
  uploads = [{ photo_id: "p0", upload: { url: "https://store/0", method: "PUT", headers: {} } }];
  history.replaceState(null, "", "/admin");
  globalThis.fetch = mock(async (input: RequestInfo | URL, init: RequestInit = {}) => {
    const c = { url: String(input), method: init.method ?? "GET" };
    calls.push(c);
    return serve(c.url, c.method);
  }) as unknown as typeof fetch;
});
afterEach(() => {
  globalThis.fetch = realFetch;
});

const signIn = () => setSession({ access_token: "a", refresh_token: "r" });
const jpg = (name: string) => new File(["abcd"], name, { type: "image/jpeg" });

test("signed out, it offers Google sign-in", () => {
  render(<Admin />);
  expect(screen.getByRole("button", { name: "Sign in with Google" })).toBeTruthy();
});

test("unknown admin paths show page not found", () => {
  history.replaceState(null, "", "/admin/nope");
  render(<Admin />);
  expect(screen.getByRole("heading", { name: "Page not found" })).toBeTruthy();
  expect(screen.getByRole("link").getAttribute("href")).toBe("/admin");
});

test("creating without a name shows an error and sends nothing", async () => {
  signIn();
  render(<Admin />);
  fireEvent.change(screen.getByLabelText(/^Photos/), { target: { files: [jpg("a.jpg")] } });
  fireEvent.click(screen.getByRole("button", { name: "Create event and upload" }));
  expect((await screen.findByRole("alert")).textContent).toBe("Enter an event name.");
  expect(calls.some((c) => c.method === "POST")).toBe(false);
});

test("a failed cover upload doesn't stop the photo uploads", async () => {
  signIn();
  render(<Admin />);
  fireEvent.change(screen.getByLabelText("Event name"), { target: { value: "Pro Night" } });
  fireEvent.change(screen.getByLabelText(/^Cover photo/), { target: { files: [jpg("cover.jpg")] } });
  fireEvent.change(screen.getByLabelText(/^Photos/), { target: { files: [jpg("a.jpg")] } });
  fireEvent.click(screen.getByRole("button", { name: "Create event and upload" }));

  await screen.findByText("1 of 1 done · 0 failed");
  const rows = screen.getAllByRole("row").map((r) => r.textContent);
  expect(rows[1]).toBe("cover.jpg (cover)failednot found");
  expect(rows[2]).toBe("a.jpgdone");
  expect(calls.map((c) => c.url)).toContain("/api/events/v1/e1/photos/p0/complete");
});

test("delete needs a second, in-page confirmation", async () => {
  signIn();
  events = [{ id: "e9", name: "Old Night", photo_count: 3, created_at: "" }];
  render(<Admin />);
  fireEvent.click(await screen.findByRole("button", { name: "Delete" }));
  expect(calls.some((c) => c.method === "DELETE")).toBe(false);

  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  fireEvent.click(screen.getByRole("button", { name: "Delete" }));
  fireEvent.click(screen.getByRole("button", { name: "Confirm delete" }));
  await waitFor(() => expect(calls).toContainEqual({ url: "/api/events/v1/e9", method: "DELETE" }));
});

test("a skipped file shows as Already uploaded and is counted apart from failures", async () => {
  signIn();
  uploads = [{ photo_id: "p0", duplicate: true, status: "completed" }];
  render(<Admin />);
  fireEvent.change(screen.getByLabelText("Event name"), { target: { value: "Pro Night" } });
  fireEvent.change(screen.getByLabelText(/^Photos/), { target: { files: [jpg("a.jpg")] } });
  fireEvent.click(screen.getByRole("button", { name: "Create event and upload" }));

  await screen.findByText("0 of 1 done · 0 failed · 1 already uploaded");
  expect(screen.getAllByRole("row")[1]!.textContent).toBe("a.jpgAlready uploaded");
  expect(calls.some((c) => c.url.endsWith("/complete"))).toBe(false);
});

test("the file inputs offer the convertible formats by extension", () => {
  signIn();
  render(<Admin />);
  const accept = (screen.getByLabelText(/^Photos/) as HTMLInputElement).accept;
  for (const ext of [".heic", ".avif", ".tiff", ".dng", ".cr3", ".rw2"]) expect(accept).toContain(ext);
  expect(accept).toContain("image/jpeg");
});

test("a HEIC photo is converted and uploaded instead of being rejected", async () => {
  signIn();
  const g = globalThis as Record<string, unknown>;
  const realWorker = g.Worker;
  g.Worker = class {
    onmessage: ((e: unknown) => void) | null = null;
    postMessage() { setTimeout(() => this.onmessage?.({ data: { bytes: new Uint8Array([0xff, 0xd8]).buffer } }), 1); }
    terminate() {}
  };
  try {
    render(<Admin />);
    fireEvent.change(screen.getByLabelText("Event name"), { target: { value: "Pro Night" } });
    fireEvent.change(screen.getByLabelText(/^Photos/), { target: { files: [new File(["heic"], "IMG_1.HEIC", { type: "" })] } });
    fireEvent.click(screen.getByRole("button", { name: "Create event and upload" }));

    await screen.findByText("1 of 1 done · 0 failed");
    expect(screen.getAllByRole("row")[1]!.textContent).toBe("IMG_1.HEICdone");
  } finally {
    g.Worker = realWorker;
  }
});

test("photos can be added to an existing event", async () => {
  signIn();
  events = [{ id: "e9", name: "Old Night", photo_count: 3, created_at: "" }];
  render(<Admin />);
  const input = (await screen.findByLabelText("Add photos to Old Night")) as HTMLInputElement;
  expect(input.multiple).toBe(true);
  expect(input.accept).toContain(".heic");
  fireEvent.change(input, { target: { files: [jpg("late.jpg")] } });

  await screen.findByText("1 of 1 done · 0 failed");
  expect(screen.getByRole("heading", { name: "Uploading to Old Night" })).toBeTruthy();
  expect(calls).toContainEqual({ url: "/api/events/v1/e9/uploads", method: "POST" });
  expect(calls).toContainEqual({ url: "/api/events/v1/e9/photos/p0/complete", method: "POST" });
});

test("photos added while another event is being created keep their own progress", async () => {
  signIn();
  events = [{ id: "e9", name: "Old Night", photo_count: 3, created_at: "" }];
  const served = globalThis.fetch;
  let release!: () => void;
  const gate = new Promise<void>((r) => (release = r));
  globalThis.fetch = mock(async (input: RequestInfo | URL, init: RequestInit = {}) => {
    if (String(input) === "/api/events/v1/" && init.method === "POST") await gate;
    return served(input, init);
  }) as unknown as typeof fetch;
  render(<Admin />);
  const add = await screen.findByLabelText("Add photos to Old Night");
  fireEvent.change(screen.getByLabelText("Event name"), { target: { value: "Pro Night" } });
  fireEvent.change(screen.getByLabelText(/^Photos/), { target: { files: [jpg("new.jpg")] } });
  fireEvent.click(screen.getByRole("button", { name: "Create event and upload" }));
  fireEvent.change(add, { target: { files: [jpg("late.jpg")] } });
  release();

  await waitFor(() => expect(screen.getAllByText("1 of 1 done · 0 failed")).toHaveLength(2));
  expect(screen.getByRole("heading", { name: "Uploading to Old Night" })).toBeTruthy();
  expect(screen.getByRole("heading", { name: "Uploading to Pro Night" })).toBeTruthy();
});

test("Load more fetches the next page of events and goes away when all are loaded", async () => {
  const all = Array.from({ length: 150 }, (_, i) => ({ id: `e${i}`, name: `Event ${i}`, photo_count: 0, created_at: "" }));
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    const offset = Number(new URL(String(input), "http://x").searchParams.get("offset"));
    calls.push({ url: String(input), method: "GET" });
    return json({ events: all.slice(offset, offset + 100), total: 150 });
  }) as unknown as typeof fetch;
  signIn();
  render(<Admin />);
  await screen.findByText("Event 0 (0 photos)");
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  await screen.findByText("Event 149 (0 photos)");
  expect(calls.map((c) => c.url)).toEqual(["/api/events/v1/?limit=100&offset=0", "/api/events/v1/?limit=100&offset=100"]);
  expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
});

test("a Load more page that arrives after a reload is dropped", async () => {
  const all = Array.from({ length: 150 }, (_, i) => ({ id: `e${i}`, name: `Event ${i}`, photo_count: 0, created_at: "" }));
  let release!: (r: Response) => void;
  globalThis.fetch = mock((input: RequestInfo | URL, init: RequestInit = {}) => {
    const url = String(input);
    calls.push({ url, method: init.method ?? "GET" });
    if (init.method === "DELETE") return Promise.resolve(new Response(null, { status: 204 }));
    const offset = Number(new URL(url, "http://x").searchParams.get("offset"));
    if (offset === 100 && calls.filter((c) => c.url.includes("offset=100")).length === 1) {
      return new Promise<Response>((r) => (release = r));
    }
    return Promise.resolve(json({ events: all.slice(offset, offset + 100), total: 150 }));
  }) as unknown as typeof fetch;
  signIn();
  const { container } = render(<Admin />);
  await screen.findByText("Event 0 (0 photos)");
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  fireEvent.click(screen.getAllByRole("button", { name: "Delete" })[0]!);
  fireEvent.click(screen.getByRole("button", { name: "Confirm delete" }));
  await waitFor(() => expect(calls.filter((c) => c.url.includes("offset=0"))).toHaveLength(2));
  await new Promise((r) => setTimeout(r, 50));
  release(json({ events: all.slice(100), total: 150 })); // fetched before the reload
  await new Promise((r) => setTimeout(r, 50));
  expect(screen.queryByText("Event 149 (0 photos)")).toBeNull();
  expect(container.querySelectorAll("li")).toHaveLength(100);
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  await screen.findByText("Event 149 (0 photos)");
  expect(calls.at(-1)!.url).toBe("/api/events/v1/?limit=100&offset=100");
});

test("a failed reload leaves Load more available", async () => {
  const all = Array.from({ length: 150 }, (_, i) => ({ id: `e${i}`, name: `Event ${i}`, photo_count: 0, created_at: "" }));
  let lists = 0;
  globalThis.fetch = mock(async (input: RequestInfo | URL, init: RequestInit = {}) => {
    const url = String(input);
    calls.push({ url, method: init.method ?? "GET" });
    if (init.method === "DELETE") return new Response(null, { status: 204 });
    if (url.includes("offset=0") && ++lists === 2) return json({ message: "boom" }, 500); // the reload after the delete
    const offset = Number(new URL(url, "http://x").searchParams.get("offset"));
    return json({ events: all.slice(offset, offset + 100), total: 150 });
  }) as unknown as typeof fetch;
  signIn();
  render(<Admin />);
  await screen.findByText("Event 0 (0 photos)");
  fireEvent.click(screen.getAllByRole("button", { name: "Delete" })[0]!);
  fireEvent.click(screen.getByRole("button", { name: "Confirm delete" }));
  expect((await screen.findByRole("alert")).textContent).toBe("boom");
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  await screen.findByText("Event 149 (0 photos)");
});
