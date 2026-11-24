import { afterEach, beforeEach, expect, mock, spyOn, test } from "bun:test";
import { render, waitFor } from "@testing-library/react";
import { AuthCallback, RETURN_KEY } from "../../src/pages/AuthCallback";

const realFetch = globalThis.fetch;
const session = { access_token: "a", refresh_token: "r" };

// Answers the code exchange with a session and /api/faces/me with `me`.
function serve(me: () => Response) {
  const fn = mock(async (url: RequestInfo | URL) =>
    String(url).includes("/oauth/exchange") ? Response.json(session) : me(),
  );
  globalThis.fetch = fn as unknown as typeof fetch;
  return fn;
}
const meCalled = (fn: ReturnType<typeof serve>) => fn.mock.calls.some((c) => String(c[0]) === "/api/faces/me");

beforeEach(() => history.replaceState(null, "", "/auth/callback?code=abc"));
afterEach(() => {
  globalThis.fetch = realFetch;
});

test("no face on file: lands on /face", async () => {
  serve(() => Response.json({ code: "not_registered" }, { status: 404 }));
  render(<AuthCallback />);
  await waitFor(() => expect(location.pathname).toBe("/face"));
});

test("no face on file still lands on /face when the body also carries a message", async () => {
  serve(() => Response.json({ code: "not_registered", message: "No face on file" }, { status: 404 }));
  render(<AuthCallback />);
  await waitFor(() => expect(location.pathname).toBe("/face"));
});

test("a framework 404 (unknown route) is not 'no face': lands on /events", async () => {
  serve(() => Response.json({ detail: "Not Found" }, { status: 404 }));
  render(<AuthCallback />);
  await waitFor(() => expect(location.pathname).toBe("/events"));
});

test("face on file: lands on /events", async () => {
  serve(() => Response.json({ registered: true }));
  render(<AuthCallback />);
  await waitFor(() => expect(location.pathname).toBe("/events"));
});

test("/me failing with a 500 still lands on /events", async () => {
  serve(() => new Response("", { status: 500 }));
  render(<AuthCallback />);
  await waitFor(() => expect(location.pathname).toBe("/events"));
});

test("/me failing on the network still lands on /events", async () => {
  serve(() => {
    throw new TypeError("network down");
  });
  render(<AuthCallback />);
  await waitFor(() => expect(location.pathname).toBe("/events"));
});

test("an /admin return target never asks /me", async () => {
  sessionStorage.setItem(RETURN_KEY, "/admin");
  const replace = mock((_: string) => {});
  const realLoc = Object.getOwnPropertyDescriptor(window, "location")!;
  Object.defineProperty(window, "location", { value: { ...location, search: location.search, replace }, configurable: true });
  const fn = serve(() => Response.json({}, { status: 404 }));
  try {
    render(<AuthCallback />);
    await waitFor(() => expect(replace).toHaveBeenCalledWith("/admin"));
    expect(meCalled(fn)).toBe(false);
  } finally {
    Object.defineProperty(window, "location", realLoc);
  }
});

test.each([
  ["/events", () => Response.json({ registered: true })],
  ["/face", () => Response.json({ code: "not_registered" }, { status: 404 })],
])("replaces the callback entry with %s", async (dest, me) => {
  serve(me);
  const replace = spyOn(history, "replaceState");
  render(<AuthCallback />);
  await waitFor(() => expect(replace.mock.calls.some((c) => c[2] === dest)).toBe(true));
  replace.mockRestore();
});
