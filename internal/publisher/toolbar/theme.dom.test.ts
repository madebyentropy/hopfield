import { afterEach, expect, test, vi } from "vitest";
import { pageAppearance } from "./theme.ts";

afterEach(() => {
  document.documentElement.removeAttribute("style");
  document.documentElement.removeAttribute("data-theme");
  document.body.removeAttribute("style");
  document.body.replaceChildren();
  vi.unstubAllGlobals();
});

function device(dark: boolean): void {
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: dark }));
}

test("an explicit page theme wins over the opposite device preference", () => {
  device(false);
  document.documentElement.dataset.theme = "dark";
  expect(pageAppearance(document)).toBe("dark");
  device(true);
  document.documentElement.dataset.theme = "light";
  expect(pageAppearance(document)).toBe("light");
});

test("transparent roots use the main surface before the device", () => {
  device(true);
  document.body.innerHTML = '<main style="background: rgb(250,250,250)">page</main>';
  expect(pageAppearance(document)).toBe("light");
  document.body.innerHTML = '<main style="background: rgb(20,20,20)">page</main>';
  device(false);
  expect(pageAppearance(document)).toBe("dark");
});

test("color-scheme takes precedence over theme hints and background guesses", () => {
  device(true);
  document.documentElement.dataset.theme = "dark";
  document.body.style.backgroundColor = "rgb(20,20,20)";
  document.documentElement.style.colorScheme = "only light";
  expect(pageAppearance(document)).toBe("light");
  document.documentElement.style.colorScheme = "dark";
  document.documentElement.dataset.theme = "light";
  document.body.style.backgroundColor = "rgb(250,250,250)";
  device(false);
  expect(pageAppearance(document)).toBe("dark");
});

test("a page surface can override the document color-scheme", () => {
  document.documentElement.style.colorScheme = "light";
  document.body.style.colorScheme = "dark";
  expect(pageAppearance(document)).toBe("dark");
  document.body.innerHTML = '<main style="color-scheme: only light">page</main>';
  expect(pageAppearance(document)).toBe("light");
});

test("a light dark declaration uses the device preference before theme guesses", () => {
  document.documentElement.style.colorScheme = "light dark";
  document.documentElement.dataset.theme = "light";
  document.body.style.backgroundColor = "rgb(250,250,250)";
  device(true);
  expect(pageAppearance(document)).toBe("dark");
  device(false);
  expect(pageAppearance(document)).toBe("light");
});
