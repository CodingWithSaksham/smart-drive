import { afterEach, beforeEach, expect, mock, test } from "bun:test";
import { fireEvent, render, screen } from "@testing-library/react";
import { Events } from "../../src/pages/Events";

const realFetch = globalThis.fetch;
const events = [
  { id: "e1", name: "Battle of Bands", photo_count: 12800, created_at: "", cover_url: "/covers/bands.jpg" },
  { id: "e2", name: "Pro Night", photo_count: 1, created_at: "" },
];
const serve = (body: unknown) => {
  globalThis.fetch = mock(async () => Response.json(body)) as unknown as typeof fetch;
};
// Real timers: the page debounces by 300 ms, so wait past it.
const settle = () => new Promise((r) => setTimeout(r, 400));
const urls = (fetchMock: unknown) => (fetchMock as ReturnType<typeof mock>).mock.calls.map((c) => String(c[0]));
beforeEach(() => localStorage.setItem("sat.session", JSON.stringify({ access_token: "a", refresh_token: "r" })));
afterEach(() => {
  globalThis.fetch = realFetch;
});

test("renders a card per event, linking to its photos", async () => {
  serve({ events, total: 2 });
  render(<Events />);
  const card = (await screen.findByText("Battle of Bands")).closest("a")!;
  expect(card.getAttribute("href")).toBe("/events/e1");
  expect(card.textContent).toContain("12,800 photos");
  expect(screen.getByText("Pro Night").closest("a")!.textContent).toContain("1 photo");
});

test("renders a cover <img> only for events with cover_url", async () => {
  serve({ events, total: 2 });
  render(<Events />);
  const bands = (await screen.findByText("Battle of Bands")).closest("a")!;
  expect(bands.querySelector("img")?.getAttribute("src")).toBe("/covers/bands.jpg");
  expect(screen.getByText("Pro Night").closest("a")!.querySelector("img")).toBeNull();
});

test("search goes to the server, debounced, with the trimmed text encoded", async () => {
  const fetchMock = mock(async (url: string) =>
    Response.json(url.includes("q=") ? { events: [events[1]], total: 1 } : { events, total: 2 }),
  );
  globalThis.fetch = fetchMock as unknown as typeof fetch;
  render(<Events />);
  await screen.findByText("Battle of Bands");
  const search = screen.getByRole("searchbox", { name: "Search events" });
  fireEvent.change(search, { target: { value: "pr" } });
  fireEvent.change(search, { target: { value: "  pro NIGHT & 100% " } });
  expect(fetchMock).toHaveBeenCalledTimes(1); // nothing is sent while typing
  await settle();
  expect(screen.queryByText("Battle of Bands")).toBeNull();
  expect(screen.getByText("Pro Night")).toBeTruthy();
  expect(urls(fetchMock)).toEqual([
    "/api/events/v1/?limit=100",
    "/api/events/v1/?limit=100&q=pro%20NIGHT%20%26%20100%25",
  ]);
});

test("a response that arrives after a newer query was issued is ignored", async () => {
  const pending: Record<string, (r: Response) => void> = {};
  globalThis.fetch = mock(
    (url: string) => new Promise<Response>((resolve) => (pending[url.split("q=")[1] ?? ""] = resolve)),
  ) as unknown as typeof fetch;
  render(<Events />);
  const search = screen.getByRole("searchbox", { name: "Search events" });
  await settle();
  pending[""]!(Response.json({ events, total: 2 }));
  await screen.findByText("Battle of Bands");

  fireEvent.change(search, { target: { value: "a" } });
  await settle();
  fireEvent.change(search, { target: { value: "ab" } });
  await settle();
  pending["ab"]!(Response.json({ events: [events[1]], total: 1 }));
  await settle();
  expect(screen.queryByText("Battle of Bands")).toBeNull();
  pending["a"]!(Response.json({ events: [events[0]], total: 1 })); // the slow, older answer
  await settle();
  expect(screen.queryByText("Battle of Bands")).toBeNull();
  expect(screen.getByText("Pro Night")).toBeTruthy();
});

test("says so when a search matches nothing", async () => {
  globalThis.fetch = mock(async (url: string) =>
    Response.json(url.includes("q=") ? { events: [], total: 0 } : { events, total: 2 }),
  ) as unknown as typeof fetch;
  render(<Events />);
  await screen.findByText("Battle of Bands");
  fireEvent.change(screen.getByRole("searchbox", { name: "Search events" }), { target: { value: "robowars" } });
  expect(await screen.findByText('No events match "robowars".')).toBeTruthy();
});

test("says so when there are no events yet", async () => {
  serve({ events: [], total: 0 });
  render(<Events />);
  expect(await screen.findByText(/No events with your photos yet/)).toBeTruthy();
});

test("signed out, it goes to sign-in without calling the API", () => {
  const fetchMock = mock(async () => Response.json({}));
  globalThis.fetch = fetchMock as unknown as typeof fetch;
  localStorage.clear();
  render(<Events />);
  expect(location.pathname + location.hash).toBe("/#signin");
  expect(fetchMock).not.toHaveBeenCalled();
});
