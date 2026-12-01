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

test("a light dark declaration is ambiguous and falls back to the device", () => {
  document.documentElement.style.colorScheme = "light dark";
  device(true);
  expect(pageAppearance(document)).toBe("dark");
  device(false);
  expect(pageAppearance(document)).toBe("light");
});
