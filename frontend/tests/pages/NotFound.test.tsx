import { expect, test } from "bun:test";
import { render, screen } from "@testing-library/react";
import { NotFound } from "../../src/pages/NotFound";

test("renders the 404 copy and a link home, and titles the tab while mounted", () => {
  const before = document.title;
  const { container, unmount } = render(<NotFound />);
  expect(container.textContent).toContain("404");
  expect(screen.getByRole("heading", { level: 1, name: "We couldn't find that page" })).toBeTruthy();
  expect(screen.getByText("The link may be old, or the event may have been removed.")).toBeTruthy();
  expect(screen.getByRole("link", { name: "Back home" }).getAttribute("href")).toBe("/");
  expect(document.title).toContain("not found");
  unmount();
  expect(document.title).toBe(before);
});
