import { expect, mock, spyOn, test } from "bun:test";
import { act, fireEvent, render, renderHook, screen } from "@testing-library/react";
import { Link, navigate, usePath } from "../../src/lib/nav";

test("navigate pushes history and usePath follows", () => {
  const { result } = renderHook(() => usePath());
  expect(result.current).toBe("/");
  act(() => navigate("/events"));
  expect(location.pathname).toBe("/events");
  expect(result.current).toBe("/events");
  act(() => history.back());
});

test("navigate with replace does not add a history entry", () => {
  const { result } = renderHook(() => usePath());
  const before = history.length;
  act(() => navigate("/replaced", { replace: true }));
  expect(history.length).toBe(before);
  expect(location.pathname).toBe("/replaced");
  expect(result.current).toBe("/replaced");
});

test("usePath follows back/forward popstate", () => {
  const { result } = renderHook(() => usePath());
  act(() => {
    history.pushState(null, "", "/x");
    window.dispatchEvent(new PopStateEvent("popstate"));
  });
  expect(result.current).toBe("/x");
});

// Records whether Link prevented the click, then cancels it so happy-dom doesn't follow the href.
function click(init: MouseEventInit) {
  render(<Link to="/events">Events</Link>);
  let prevented: boolean | undefined;
  window.addEventListener("click", (e) => { prevented = e.defaultPrevented; e.preventDefault(); }, { once: true });
  const push = spyOn(history, "pushState");
  fireEvent.click(screen.getByText("Events"), { button: 0, ...init });
  const pushed = push.mock.calls.length > 0;
  push.mockRestore();
  return { prevented, pushed };
}

test("Link handles a plain left click itself", () => {
  expect(click({})).toEqual({ prevented: true, pushed: true });
});

test.each(["ctrlKey", "metaKey", "shiftKey"])("Link leaves %s clicks to the browser", (key) => {
  expect(click({ [key]: true })).toEqual({ prevented: false, pushed: false });
});

test("hash targets scroll into view", async () => {
  const el = document.createElement("section");
  el.id = "signin";
  document.body.append(el);
  const scroll = mock();
  el.scrollIntoView = scroll;
  navigate("/#signin");
  await new Promise((r) => requestAnimationFrame(r));
  expect(scroll).toHaveBeenCalled();
  expect(location.hash).toBe("#signin");
  el.remove();
});

test("non-hash targets scroll to the top", () => {
  const top = spyOn(window, "scrollTo").mockImplementation(() => {});
  navigate("/events");
  expect(top).toHaveBeenCalledWith(0, 0);
  top.mockRestore();
});
