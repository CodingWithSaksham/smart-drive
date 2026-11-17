import { afterEach, beforeEach, expect, mock, test } from "bun:test";
import { render, screen, waitFor } from "@testing-library/react";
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
