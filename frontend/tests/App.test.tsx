import { afterEach, beforeEach, expect, mock, test } from "bun:test";
import { render, screen, waitFor } from "@testing-library/react";
import { App } from "../src/App";
import { HERO_TITLE } from "../src/lib/content";

const realFetch = globalThis.fetch;
const fetchMock = mock(async (url: string) =>
  Response.json(String(url).includes("/photos") ? { photos: [], total: 0 } : { events: [], total: 0 }),
);
beforeEach(() => {
  fetchMock.mockClear();
  globalThis.fetch = fetchMock as unknown as typeof fetch;
});
afterEach(() => {
  globalThis.fetch = realFetch;
});

const at = (url: string) => {
  history.replaceState(null, "", url);
  return render(<App />);
};
const signIn = () => localStorage.setItem("sat.session", JSON.stringify({ access_token: "a", refresh_token: "r" }));
const lost = () => screen.queryByRole("heading", { name: "We couldn't find that page" });

test("/ renders the landing page", () => {
  at("/");
  expect(screen.getByRole("heading", { name: HERO_TITLE })).toBeTruthy();
});

test.each(["/events", "/events/"])("%s renders the events list", async (url) => {
  signIn();
  at(url);
  expect(screen.getByRole("heading", { name: "Events" })).toBeTruthy();
  await waitFor(() => expect(fetchMock).toHaveBeenCalled());
});

test.each(["/events/abc", "/events/abc/"])("%s renders that event's photos", async (url) => {
  signIn();
  at(url);
  await waitFor(() =>
    expect(fetchMock.mock.calls.some(([u]) => String(u).startsWith("/api/events/v1/abc/photos"))).toBe(true),
  );
  expect(lost()).toBeNull();
});

test.each(["/nope", "/events/abc/def", "/auth"])("%s renders NotFound", (url) => {
  at(url);
  expect(lost()).toBeTruthy();
  expect(fetchMock).not.toHaveBeenCalled();
});

test("/auth/error shows the reason's message", () => {
  at("/auth/error?reason=invalid_state");
  expect(screen.getByRole("alert").textContent).toBe("The sign-in session expired. Start again.");
});
