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

test("search filters case-insensitively, with a no-match message", async () => {
  serve({ events, total: 2 });
  render(<Events />);
  await screen.findByText("Battle of Bands");
  const search = screen.getByRole("searchbox", { name: "Search events" });
  fireEvent.change(search, { target: { value: "  pro NIGHT " } });
  expect(screen.queryByText("Battle of Bands")).toBeNull();
  expect(screen.getByText("Pro Night")).toBeTruthy();
  fireEvent.change(search, { target: { value: "robowars" } });
  expect(screen.getByText('No events match "robowars".')).toBeTruthy();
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
