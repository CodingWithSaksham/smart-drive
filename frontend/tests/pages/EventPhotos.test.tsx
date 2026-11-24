import { afterEach, beforeEach, expect, mock, test } from "bun:test";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { EventPhotos } from "../../src/pages/EventPhotos";

const realFetch = globalThis.fetch;
const photos = [
  { id: "p1", status: "completed", url: "/full/1.jpg", thumbnail_url: "/thumb/1.jpg" },
  { id: "p2", status: "completed", url: "/full/2.jpg" },
  { id: "p3", status: "queued", url: "" },
];
// routes: path suffix -> [status, body]
const serve = (routes: Record<string, [number, unknown]>) => {
  globalThis.fetch = mock(async (url: string) => {
    const path = String(url).split("?")[0]!;
    const [status, body] = routes[path] ?? [404, {}];
    return Response.json(body, { status });
  }) as unknown as typeof fetch;
};
beforeEach(() => localStorage.setItem("sat.session", JSON.stringify({ access_token: "a", refresh_token: "r" })));
afterEach(() => {
  globalThis.fetch = realFetch;
});

test("titles the page with the event name and shows only ready photos, thumbnails first", async () => {
  serve({
    "/api/events/v1/e1": [200, { id: "e1", name: "Battle of Bands", photo_count: 3, created_at: "" }],
    "/api/events/v1/e1/photos": [200, { photos, total: 3 }],
  });
  const { container } = render(<EventPhotos id="e1" />);
  expect(await screen.findByRole("heading", { name: "Battle of Bands" })).toBeTruthy();
  await waitFor(() => expect(container.querySelectorAll(".photos img")).toHaveLength(2));
  const srcs = [...container.querySelectorAll(".photos img")].map((i) => i.getAttribute("src"));
  expect(srcs).toEqual(["/thumb/1.jpg", "/full/2.jpg"]);
  expect(screen.getByText("You appear in 2 photos from this event.")).toBeTruthy();
});

test("falls back to a generic title when the event can't be fetched", async () => {
  serve({ "/api/events/v1/e1": [500, {}], "/api/events/v1/e1/photos": [200, { photos: [], total: 0 }] });
  render(<EventPhotos id="e1" />);
  expect(await screen.findByText(/No photos of you here yet/)).toBeTruthy();
  expect(screen.getByRole("heading", { name: "Your photos" })).toBeTruthy();
});

test("a 404 says the event isn't available", async () => {
  serve({});
  render(<EventPhotos id="nope" />);
  expect((await screen.findByRole("alert")).textContent).toBe("This event isn't available to you.");
});

// 250 rows; every 5th is still queued, so the page shows fewer than it has loaded.
const rows = Array.from({ length: 250 }, (_, i) => ({
  id: `p${i}`, status: i % 5 ? "completed" : "queued", url: i % 5 ? `/full/${i}.jpg` : "",
}));
const paged = () => {
  const fetchMock = mock(async (url: string) => {
    const u = new URL(String(url), "http://x");
    if (!u.pathname.endsWith("/photos")) return Response.json({ id: "e1", name: "E", photo_count: 250, created_at: "" });
    const offset = Number(u.searchParams.get("offset"));
    return Response.json({ photos: rows.slice(offset, offset + 200), total: 250 });
  });
  globalThis.fetch = fetchMock as unknown as typeof fetch;
  return fetchMock;
};
const photoUrls = (m: ReturnType<typeof paged>) =>
  m.mock.calls.map((c) => String(c[0])).filter((u) => u.includes("/photos"));

test("Load more counts raw rows against total and disappears when all are loaded", async () => {
  const fetchMock = paged();
  const { container } = render(<EventPhotos id="e1" />);
  await waitFor(() => expect(container.querySelectorAll(".photos img")).toHaveLength(160));
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  await waitFor(() => expect(container.querySelectorAll(".photos img")).toHaveLength(200));
  expect(photoUrls(fetchMock)[1]).toBe("/api/events/v1/e1/photos?mine=true&limit=200&offset=200");
  expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
});

test("a broken thumbnail refetches its page once per minute", async () => {
  const fetchMock = paged();
  const { container } = render(<EventPhotos id="e1" />);
  await waitFor(() => expect(container.querySelectorAll(".photos img")).toHaveLength(160));
  fireEvent.error(container.querySelectorAll(".photos img")[3]!);
  await waitFor(() => expect(photoUrls(fetchMock)).toHaveLength(2));
  expect(photoUrls(fetchMock)[1]).toBe("/api/events/v1/e1/photos?mine=true&limit=200&offset=0");
  fireEvent.error(container.querySelectorAll(".photos img")[4]!);
  await new Promise((r) => setTimeout(r, 100));
  expect(photoUrls(fetchMock)).toHaveLength(2);
});

test("a Load more page that arrives after the event changed is dropped", async () => {
  let release!: (r: Response) => void;
  const other = [{ id: "q1", status: "completed", url: "/other/1.jpg" }];
  globalThis.fetch = mock((url: string) => {
    const u = new URL(String(url), "http://x");
    if (!u.pathname.endsWith("/photos")) return Promise.resolve(Response.json({ id: "x", name: "E", photo_count: 1, created_at: "" }));
    if (u.pathname.includes("/e2/")) return Promise.resolve(Response.json({ photos: other, total: 1 }));
    if (u.searchParams.get("offset") === "200") return new Promise<Response>((r) => (release = r));
    return Promise.resolve(Response.json({ photos: rows.slice(0, 200), total: 250 }));
  }) as unknown as typeof fetch;
  const { container, rerender } = render(<EventPhotos id="e1" />);
  await waitFor(() => expect(container.querySelectorAll(".photos img")).toHaveLength(160));
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  rerender(<EventPhotos id="e2" />);
  await waitFor(() => expect(container.querySelectorAll(".photos img")).toHaveLength(1));
  release(Response.json({ photos: rows.slice(200), total: 250 }));
  await new Promise((r) => setTimeout(r, 100));
  expect(container.querySelectorAll(".photos img")).toHaveLength(1);
});

test("after the event changes, Load more waits for the new event and counts from its rows", async () => {
  let releaseOld!: (r: Response) => void;
  let releaseNew!: (r: Response) => void;
  const other = Array.from({ length: 3 }, (_, i) => ({ id: `q${i}`, status: "completed", url: `/other/${i}.jpg` }));
  const fetchMock = mock((url: string) => {
    const u = new URL(String(url), "http://x");
    if (!u.pathname.endsWith("/photos")) return Promise.resolve(Response.json({ id: "x", name: "E", photo_count: 1, created_at: "" }));
    if (u.pathname.includes("/e2/")) {
      if (u.searchParams.get("offset") === "0") return new Promise<Response>((r) => (releaseNew = r));
      return Promise.resolve(Response.json({ photos: other.slice(1), total: 3 }));
    }
    if (u.searchParams.get("offset") === "200") return new Promise<Response>((r) => (releaseOld = r));
    return Promise.resolve(Response.json({ photos: rows.slice(0, 200), total: 250 }));
  });
  globalThis.fetch = fetchMock as unknown as typeof fetch;
  const { container, rerender } = render(<EventPhotos id="e1" />);
  await waitFor(() => expect(container.querySelectorAll(".photos img")).toHaveLength(160));
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  rerender(<EventPhotos id="e2" />);
  expect(screen.queryByRole("button", { name: "Load more" })).toBeNull(); // e1's rows are gone, e2's not yet here
  expect(container.querySelectorAll(".photos img")).toHaveLength(0);
  releaseNew(Response.json({ photos: other.slice(0, 1), total: 3 }));
  await waitFor(() => expect(container.querySelectorAll(".photos img")).toHaveLength(1));
  releaseOld(Response.json({ photos: rows.slice(200), total: 250 }));
  await new Promise((r) => setTimeout(r, 100));
  expect(container.querySelectorAll(".photos img")).toHaveLength(1);
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  await waitFor(() => expect(container.querySelectorAll(".photos img")).toHaveLength(3));
  expect(fetchMock.mock.calls.map((c) => String(c[0])).at(-1)).toBe("/api/events/v1/e2/photos?mine=true&limit=200&offset=1");
});

test("a Load more page of only rows already shown still moves the next request on by a page", async () => {
  const fetchMock = mock(async (url: string) => {
    const u = new URL(String(url), "http://x");
    if (!u.pathname.endsWith("/photos")) return Response.json({ id: "e1", name: "E", photo_count: 600, created_at: "" });
    return Response.json({ photos: rows.slice(0, 200), total: 600 }); // every page repeats the first
  });
  globalThis.fetch = fetchMock as unknown as typeof fetch;
  const { container } = render(<EventPhotos id="e1" />);
  await waitFor(() => expect(container.querySelectorAll(".photos img")).toHaveLength(160));
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  await waitFor(() => expect(photoUrls(fetchMock)).toHaveLength(2));
  await waitFor(() => expect((screen.getByRole("button", { name: "Load more" }) as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  await waitFor(() => expect(photoUrls(fetchMock)).toHaveLength(3));
  expect(photoUrls(fetchMock)[2]).toBe("/api/events/v1/e1/photos?mine=true&limit=200&offset=400");
});
