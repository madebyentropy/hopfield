import { h, render } from "preact";
import { createFeedbackAPI } from "../../internal/publisher/toolbar/api.ts";
import { Toolbar } from "../../internal/publisher/toolbar/toolbar.tsx";
import styles from "../../internal/publisher/toolbar/toolbar.css?raw";
import "./page.css";

const host = document.createElement("div");
host.setAttribute("data-tnl-feedback", "");
const root = host.attachShadow({ mode: "open" });
const style = document.createElement("style");
style.textContent = styles;
const content = document.createElement("div");
root.append(style, content);
document.documentElement.append(host);
const api = createFeedbackAPI();

function mount(component: typeof Toolbar): void {
  render(null, content);
  render(h(component, { api, document, host }), content);
}
mount(Toolbar);

const font = new FontFace(
  "tnl JetBrains Mono",
  "url('/__playground/feedback/jetbrains-mono.woff2')",
  {
    weight: "100 800",
  },
);
void font.load().then((loaded) => document.fonts.add(loaded));

const controller = new AbortController();
function click(id: string, action: () => void): void {
  document.getElementById(id)?.addEventListener("click", action, { signal: controller.signal });
}
click("reset", () => {
  void fetch("/__playground/reset", { method: "POST" }).then(() => location.reload());
});
click("publish-preview", () => {
  const status = document.getElementById("preview-status");
  if (status) status.textContent = "Preview published. Try leaving feedback on this button.";
});
click("move-card", () => {
  const card = document.getElementById("preview-card");
  if (card) card.style.order = card.style.order === "1" ? "0" : "1";
});
click("hide-card", () => {
  const card = document.getElementById("preview-card");
  const button = document.getElementById("hide-card");
  if (card && button) {
    card.hidden = !card.hidden;
    button.textContent = card.hidden ? "Show card" : "Hide card";
  }
});

if (import.meta.hot) {
  import.meta.hot.on("toolbar:styles", (css: unknown) => {
    if (typeof css === "string") style.textContent = css;
  });
  import.meta.hot.accept("../../internal/publisher/toolbar/toolbar.tsx", (module) => {
    if (module) mount(module.Toolbar);
  });
  import.meta.hot.dispose(() => {
    controller.abort();
    render(null, content);
    host.remove();
    document.fonts.delete(font);
  });
}
