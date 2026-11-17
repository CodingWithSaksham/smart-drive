import { expect, test } from "bun:test";
import { fireEvent, render, screen } from "@testing-library/react";
import { Navbar } from "../../src/components/Navbar";

test("menu button toggles aria-expanded", () => {
  render(<Navbar path="/" />);
  const btn = screen.getByRole("button", { name: "Menu" });
  expect(btn.getAttribute("aria-expanded")).toBe("false");
  fireEvent.click(btn);
  expect(btn.getAttribute("aria-expanded")).toBe("true");
  fireEvent.click(btn);
  expect(btn.getAttribute("aria-expanded")).toBe("false");
});

test("Escape closes the open menu", () => {
  render(<Navbar path="/" />);
  const btn = screen.getByRole("button", { name: "Menu" });
  fireEvent.click(btn);
  fireEvent.keyDown(btn, { key: "Escape" });
  expect(btn.getAttribute("aria-expanded")).toBe("false");
});

test("marks the current page's link active", () => {
  render(<Navbar path="/events/abc" />);
  expect(screen.getByText("Events").getAttribute("aria-current")).toBe("page");
  expect(screen.getByText("Home").getAttribute("aria-current")).toBeNull();
});

test("signed in: shows the user's first name instead of Sign in", () => {
  localStorage.setItem(
    "sat.session",
    JSON.stringify({ access_token: "a", refresh_token: "r", user: { name: "Ada Lovelace", email: "ada@x.io" } }),
  );
  render(<Navbar path="/" />);
  expect(screen.getByRole("link", { name: "Ada" })).toBeTruthy();
  expect(screen.queryByRole("link", { name: "Sign in" })).toBeNull();
});

test("signed in: links to /face; signed out: no such link", () => {
  localStorage.setItem("sat.session", JSON.stringify({ access_token: "a", refresh_token: "r" }));
  const { unmount } = render(<Navbar path="/" />);
  expect(screen.getByRole("link", { name: "Your face" }).getAttribute("href")).toBe("/face");
  unmount();
  localStorage.clear();
  render(<Navbar path="/" />);
  expect(screen.queryByRole("link", { name: "Your face" })).toBeNull();
});
