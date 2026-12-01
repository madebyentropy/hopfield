import { useEffect, useState } from "preact/hooks";

export type Appearance = "system" | "light" | "dark";
const key = "tnl-feedback-appearance";

export function pageAppearance(document: Document): "light" | "dark" {
  const window = document.defaultView;
  const roots = [
    document.documentElement,
    document.body,
    document.querySelector("main, #root, #app"),
  ].filter((node): node is HTMLElement => node instanceof HTMLElement);
  for (const root of roots) {
    const declared = root.getAttribute("data-theme") ?? root.getAttribute("data-color-mode");
    if (declared === "dark" || declared === "light") return declared;
    if (root.classList.contains("dark")) return "dark";
    if (root.classList.contains("light")) return "light";
    const scheme = window?.getComputedStyle(root).colorScheme;
    if (scheme === "dark" || scheme === "light") return scheme;
  }
  for (const root of roots.reverse()) {
    const color = window?.getComputedStyle(root).backgroundColor;
    const channels = color?.match(/[\d.]+/g)?.map(Number);
    if (!channels || channels.length < 3 || (channels[3] !== undefined && channels[3] < 0.8))
      continue;
    const [r = 255, g = 255, b = 255] = channels;
    return r * 0.2126 + g * 0.7152 + b * 0.0722 < 128 ? "dark" : "light";
  }
  return window?.matchMedia?.("(prefers-color-scheme: dark)").matches ? "dark" : "light";
}

export function useAppearance(document: Document, host: Element) {
  const [appearance, setAppearance] = useState<Appearance>(() => {
    try {
      const value = document.defaultView?.localStorage.getItem(key);
      if (value === "light" || value === "dark") return value;
    } catch {
      /* storage can be disabled by the page */
    }
    return "system";
  });
  useEffect(() => {
    const window = document.defaultView;
    if (!window) return;
    let frame = 0;
    const apply = () => {
      frame = 0;
      host.setAttribute(
        "data-appearance",
        appearance === "system" ? pageAppearance(document) : appearance,
      );
    };
    const schedule = () => {
      if (!frame) frame = window.requestAnimationFrame(apply);
    };
    const observer = new MutationObserver(schedule);
    for (const root of [
      document.documentElement,
      document.body,
      document.querySelector("main, #root, #app"),
    ]) {
      if (root)
        observer.observe(root, {
          attributes: true,
          attributeFilter: ["class", "style", "data-theme", "data-color-mode"],
          childList: true,
        });
    }
    const media = window.matchMedia?.("(prefers-color-scheme: dark)");
    media?.addEventListener("change", schedule);
    window.addEventListener("popstate", schedule);
    apply();
    return () => {
      observer.disconnect();
      media?.removeEventListener("change", schedule);
      window.removeEventListener("popstate", schedule);
      window.cancelAnimationFrame(frame);
    };
  }, [appearance, document, host]);
  return [
    appearance,
    (value: Appearance) => {
      setAppearance(value);
      try {
        document.defaultView?.localStorage.setItem(key, value);
      } catch {
        /* the override still works for this page */
      }
    },
  ] as const;
}
