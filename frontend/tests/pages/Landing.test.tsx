import { afterEach, expect, test } from "bun:test";
import { render, screen } from "@testing-library/react";
import { Landing } from "../../src/pages/Landing";
import { GALLERY_IMAGES, HERO_TITLE } from "../../src/lib/content";
import { GOOGLE_SIGN_IN } from "../../src/lib/api";

const realMatchMedia = window.matchMedia;
afterEach(() => {
  window.matchMedia = realMatchMedia;
});
const motion = (ok: boolean) => {
  window.matchMedia = ((q: string) => ({ matches: ok, media: q, addEventListener() {}, removeEventListener() {} })) as unknown as typeof window.matchMedia;
};

test("renders the hero title", () => {
  render(<Landing />);
  expect(screen.getByRole("heading", { level: 1, name: HERO_TITLE })).toBeTruthy();
});

test("signed out: Continue with Google links to the OAuth start", () => {
  render(<Landing />);
  const link = screen.getByRole("link", { name: /continue with google/i });
  expect(link.getAttribute("href")).toBe(GOOGLE_SIGN_IN);
  expect(screen.queryByRole("link", { name: "Go to events" })).toBeNull();
});

test("signed in: shows a link to events instead of sign-in", () => {
  localStorage.setItem("sat.session", JSON.stringify({ access_token: "a", refresh_token: "r" }));
  render(<Landing />);
  expect(screen.getByRole("link", { name: "Go to events" }).getAttribute("href")).toBe("/events");
  expect(screen.queryByRole("link", { name: /continue with google/i })).toBeNull();
});

test("gallery has 4 rows, each track doubled for a seamless loop", () => {
  const { container } = render(<Landing />);
  const rows = container.querySelectorAll(".gallery-row");
  expect(rows.length).toBe(4);
  for (const r of rows) expect(r.querySelectorAll(".gallery-track img").length).toBe(GALLERY_IMAGES.length * 2);
});

test("motion allowed: decorative autoplaying muted video", () => {
  motion(true);
  const { container } = render(<Landing />);
  const v = container.querySelector("video")!;
  expect(v.getAttribute("aria-hidden")).toBe("true");
  expect(v.autoplay && v.loop && v.muted).toBe(true);
});

test("reduced motion: poster only, no video", () => {
  motion(false);
  const { container } = render(<Landing />);
  expect(container.querySelector("video")).toBeNull();
  expect(container.querySelector("img.hero-media")).toBeTruthy();
});
