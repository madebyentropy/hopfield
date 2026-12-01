import { h, render } from "preact";
import { createFeedbackAPI } from "../../internal/publisher/toolbar/api.ts";
import { Toolbar } from "../../internal/publisher/toolbar/toolbar.tsx";
import styles from "../../internal/publisher/toolbar/toolbar.css?raw";
import { App } from "./app.tsx";

const app = document.getElementById("app");
if (!app) throw new Error("missing demo app root");
render(h(App, {}), app);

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

if (import.meta.hot) {
  import.meta.hot.on("toolbar:styles", (css: unknown) => {
    if (typeof css === "string") style.textContent = css;
  });
  import.meta.hot.accept("../../internal/publisher/toolbar/toolbar.tsx", (module) => {
    if (module) mount(module.Toolbar);
  });
  import.meta.hot.dispose(() => {
    render(null, app);
    render(null, content);
    host.remove();
  });
}
