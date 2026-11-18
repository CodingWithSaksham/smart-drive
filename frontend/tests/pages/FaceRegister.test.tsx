import { afterEach, beforeEach, expect, mock, test } from "bun:test";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { FaceRegister } from "../../src/pages/FaceRegister";

const realFetch = globalThis.fetch;
const realCreate = URL.createObjectURL;
const realRevoke = URL.revokeObjectURL;
const revoke = mock((_: string) => {});

beforeEach(() => {
  localStorage.setItem("sat.session", JSON.stringify({ access_token: "a", refresh_token: "r" }));
  URL.createObjectURL = () => "blob:preview";
  URL.revokeObjectURL = revoke;
});
afterEach(() => {
  globalThis.fetch = realFetch;
  URL.createObjectURL = realCreate;
  URL.revokeObjectURL = realRevoke;
  revoke.mockClear();
});

const pick = () => {
  const input = document.querySelector<HTMLInputElement>('input[type="file"]')!;
  fireEvent.change(input, { target: { files: [new File(["x"], "me.jpg", { type: "image/jpeg" })] } });
};
const submit = () => fireEvent.click(screen.getByRole("button", { name: "Register my face" }));

test("a 422 no_face_detected shows the friendly text in an alert", async () => {
  globalThis.fetch = mock(async () => Response.json({ code: "no_face_detected" }, { status: 422 })) as unknown as typeof fetch;
  render(<FaceRegister />);
  pick();
  submit();
  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toBe("We couldn't find a face. Face the camera in good light.");
});

test("an unknown error code falls back to its message", async () => {
  globalThis.fetch = mock(async () => Response.json({ code: "weird" }, { status: 500 })) as unknown as typeof fetch;
  render(<FaceRegister />);
  pick();
  submit();
  expect((await screen.findByRole("alert")).textContent).toBe("weird");
});

test("success goes to /events", async () => {
  globalThis.fetch = mock(async () => Response.json({ ok: true })) as unknown as typeof fetch;
  render(<FaceRegister />);
  pick();
  submit();
  await waitFor(() => expect(location.pathname).toBe("/events"));
});

test("the input asks for the front camera and JPEG/PNG, and previews the pick", () => {
  render(<FaceRegister />);
  const input = document.querySelector<HTMLInputElement>('input[type="file"]')!;
  expect(input.getAttribute("accept")).toBe("image/jpeg,image/png");
  expect(input.getAttribute("capture")).toBe("user");
  pick();
  expect(screen.getByAltText("Preview of your photo").getAttribute("src")).toBe("blob:preview");
});

test("the preview URL is revoked on unmount", () => {
  const { unmount } = render(<FaceRegister />);
  pick();
  unmount();
  expect(revoke).toHaveBeenCalledWith("blob:preview");
});

test("signed out shows a sign-in link and no file input", () => {
  localStorage.clear();
  render(<FaceRegister />);
  expect(screen.getByRole("link", { name: /sign in/i }).getAttribute("href")).toBe("/#signin");
  expect(document.querySelector('input[type="file"]')).toBeNull();
});

test("the file input stays keyboard-reachable: not hidden, and found by its label", () => {
  render(<FaceRegister />);
  const input = screen.getByLabelText("Take or choose a photo") as HTMLInputElement;
  expect(input.type).toBe("file");
  expect(input.hidden).toBe(false);
  expect(input.hasAttribute("hidden")).toBe(false);
});

test("the file input is disabled while a registration is in flight", async () => {
  let release!: () => void;
  globalThis.fetch = mock(
    () => new Promise<Response>((resolve) => (release = () => resolve(Response.json({ code: "no_face_detected" }, { status: 422 })))),
  ) as unknown as typeof fetch;
  render(<FaceRegister />);
  pick();
  submit();
  const input = document.querySelector<HTMLInputElement>('input[type="file"]')!;
  await waitFor(() => expect(input.disabled).toBe(true));
  release();
  await screen.findByRole("alert");
  expect(input.disabled).toBe(false); // a failed attempt lets the user pick again
});

test("re-picking never leaves a revoked URL on screen: the new one is set before the old is revoked", () => {
  let n = 0;
  URL.createObjectURL = () => `blob:preview-${++n}`;
  const shownWhenRevoked: (string | null)[] = [];
  URL.revokeObjectURL = (url) => {
    revoke(url);
    shownWhenRevoked.push(document.querySelector("img.face-preview")?.getAttribute("src") ?? null);
  };
  render(<FaceRegister />);
  pick();
  pick();
  expect(screen.getByAltText("Preview of your photo").getAttribute("src")).toBe("blob:preview-2");
  expect(revoke).toHaveBeenCalledWith("blob:preview-1");
  expect(shownWhenRevoked).toEqual(["blob:preview-2"]);
});

test("a network failure shows friendly text, not the raw fetch error", async () => {
  globalThis.fetch = mock(async () => {
    throw new TypeError("Failed to fetch");
  }) as unknown as typeof fetch;
  render(<FaceRegister />);
  pick();
  submit();
  expect((await screen.findByRole("alert")).textContent).toBe("We couldn't reach the server. Check your connection and try again.");
});

test("the input is cleared after a pick, so choosing the same file again fires change", () => {
  render(<FaceRegister />);
  const input = document.querySelector<HTMLInputElement>('input[type="file"]')!;
  const set = mock((_: string) => {});
  Object.defineProperty(input, "value", { get: () => "C:\\fakepath\\me.jpg", set, configurable: true });
  pick();
  expect(set).toHaveBeenCalledWith("");
});
