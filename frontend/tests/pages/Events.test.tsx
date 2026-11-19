import { afterEach, beforeEach, expect, mock, test } from "bun:test";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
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
    "/api/events/v1/?limit=100&offset=0",
    "/api/events/v1/?limit=100&offset=0&q=pro%20NIGHT%20%26%20100%25",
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

const many = Array.from({ length: 150 }, (_, i) => ({
  id: `e${i}`, name: `Event ${i}`, photo_count: 1, created_at: "", cover_url: `/c/${i}.jpg`,
}));
const paged = () => {
  const fetchMock = mock(async (url: string) => {
    const offset = Number(new URL(url, "http://x").searchParams.get("offset") ?? 0);
    return Response.json({ events: many.slice(offset, offset + 100), total: 150 });
  });
  globalThis.fetch = fetchMock as unknown as typeof fetch;
  return fetchMock;
};

test("Load more appends the next page and goes away once everything is loaded", async () => {
  const fetchMock = paged();
  render(<Events />);
  await screen.findByText("Event 0");
  expect(screen.queryByText("Event 100")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  await screen.findByText("Event 149");
  expect(screen.getByText("Event 0")).toBeTruthy();
  expect(urls(fetchMock)[1]).toBe("/api/events/v1/?limit=100&offset=100");
  expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
});

test("a new search starts again from offset 0", async () => {
  const fetchMock = paged();
  render(<Events />);
  await screen.findByText("Event 0");
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  await screen.findByText("Event 149");
  fireEvent.change(screen.getByRole("searchbox", { name: "Search events" }), { target: { value: "x" } });
  await settle();
  expect(urls(fetchMock)[2]).toBe("/api/events/v1/?limit=100&offset=0&q=x");
});

test("a broken cover refetches its page once per minute", async () => {
  const fetchMock = paged();
  const { container } = render(<Events />);
  await screen.findByText("Event 0");
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  await screen.findByText("Event 149");
  const imgs = () => container.querySelectorAll(".cover img");
  fireEvent.error(imgs()[120]!);
  await waitFor(() => expect(urls(fetchMock)).toHaveLength(3));
  expect(urls(fetchMock)[2]).toBe("/api/events/v1/?limit=100&offset=100");
  await settle();
  expect(imgs()).toHaveLength(150);
  fireEvent.error(imgs()[121]!);
  await settle();
  expect(urls(fetchMock)).toHaveLength(3);
});

test("two quick Load more clicks make one request and append once", async () => {
  const fetchMock = paged();
  const { container } = render(<Events />);
  await screen.findByText("Event 0");
  const btn = screen.getByRole("button", { name: "Load more" });
  fireEvent.click(btn);
  fireEvent.click(btn);
  await screen.findByText("Event 149");
  expect(urls(fetchMock)).toHaveLength(2);
  expect(container.querySelectorAll(".event")).toHaveLength(150);
});

test("a Load more page that arrives after the query changed is dropped", async () => {
  let release!: (r: Response) => void;
  globalThis.fetch = mock((url: string) => {
    if (url.includes("offset=100")) return new Promise<Response>((r) => (release = r));
    if (url.includes("q=")) return Promise.resolve(Response.json({ events: [events[1]], total: 1 }));
    return Promise.resolve(Response.json({ events: many.slice(0, 100), total: 150 }));
  }) as unknown as typeof fetch;
  render(<Events />);
  await screen.findByText("Event 0");
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  fireEvent.change(screen.getByRole("searchbox", { name: "Search events" }), { target: { value: "pro" } });
  await settle();
  expect(screen.getByText("Pro Night")).toBeTruthy();
  release(Response.json({ events: many.slice(100), total: 150 }));
  await settle();
  expect(screen.queryByText("Event 149")).toBeNull();
  expect(screen.getByText("Pro Night")).toBeTruthy();
});

test("a Load more page from an earlier run of the same query is dropped (A, B, then A again)", async () => {
  let release!: (r: Response) => void;
  globalThis.fetch = mock((url: string) => {
    if (url.includes("offset=100")) return new Promise<Response>((r) => (release = r));
    if (url.includes("q=b")) return Promise.resolve(Response.json({ events: [events[1]], total: 1 }));
    return Promise.resolve(Response.json({ events: many.slice(0, 100), total: 150 }));
  }) as unknown as typeof fetch;
  const { container } = render(<Events />);
  const search = screen.getByRole("searchbox", { name: "Search events" });
  fireEvent.change(search, { target: { value: "a" } });
  await settle();
  await screen.findByText("Event 0");
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  fireEvent.change(search, { target: { value: "b" } });
  await settle();
  expect(screen.getByText("Pro Night")).toBeTruthy();
  fireEvent.change(search, { target: { value: "a" } });
  await settle();
  await screen.findByText("Event 0");
  release(Response.json({ events: many.slice(100), total: 150 })); // the first "a" run's page
  await settle();
  expect(screen.queryByText("Event 149")).toBeNull();
  expect(container.querySelectorAll(".event")).toHaveLength(100);
});

test("Load more isn't offered for the old rows while a new query's first page is pending", async () => {
  paged();
  render(<Events />);
  await screen.findByText("Event 0");
  fireEvent.change(screen.getByRole("searchbox", { name: "Search events" }), { target: { value: "x" } });
  expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
  expect(screen.queryByText("Event 0")).toBeNull();
  await screen.findByText("Event 0"); // x's own first page
  expect(screen.getByRole("button", { name: "Load more" })).toBeTruthy();
});

test("a Load more page that overlaps the rows already shown adds each event once", async () => {
  globalThis.fetch = mock(async (url: string) => {
    const offset = Number(new URL(url, "http://x").searchParams.get("offset"));
    // The list shifted by one between requests, so the second page repeats the last row of the first.
    return Response.json({ events: offset ? many.slice(99) : many.slice(0, 100), total: 150 });
  }) as unknown as typeof fetch;
  const { container } = render(<Events />);
  await screen.findByText("Event 0");
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  await screen.findByText("Event 149");
  expect(screen.getAllByText("Event 99")).toHaveLength(1);
  expect(container.querySelectorAll(".event")).toHaveLength(150);
});

test("a Load more page of only rows already shown still moves the next request on by a page", async () => {
  const fetchMock = mock(async (url: string) => {
    const offset = Number(new URL(url, "http://x").searchParams.get("offset"));
    // Rows inserted ahead of the list pushed the first page into the second.
    return Response.json({ events: offset === 200 ? many.slice(100) : many.slice(0, 100), total: 300 });
  });
  globalThis.fetch = fetchMock as unknown as typeof fetch;
  const { container } = render(<Events />);
  await screen.findByText("Event 0");
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  await waitFor(() => expect(urls(fetchMock)).toHaveLength(2));
  await waitFor(() => expect((screen.getByRole("button", { name: "Load more" }) as HTMLButtonElement).disabled).toBe(false));
  expect(container.querySelectorAll(".event")).toHaveLength(100);
  fireEvent.click(screen.getByRole("button", { name: "Load more" }));
  await waitFor(() => expect(urls(fetchMock)).toHaveLength(3));
  expect(urls(fetchMock)[2]).toBe("/api/events/v1/?limit=100&offset=200");
});
