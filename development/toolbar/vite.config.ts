import { readFile } from "node:fs/promises";
import { resolve } from "node:path";
import { defineConfig, type Plugin } from "vite";
import { createMockFeedback } from "./mock.ts";

function mockFeedback(): Plugin {
  return {
    name: "toolbar-playground-feedback",
    apply: "serve",
    enforce: "pre",
    transform: {
      filter: { id: /\/internal\/publisher\/toolbar\/(?:api|toolbar|sign-in)\.tsx?$/ },
      handler(code) {
        // keep the real client and UI, but do not use the publisher's reserved
        // account and feedback endpoints when the playground itself is published.
        return { code: code.replaceAll("/__tnl/", "/__playground/"), map: null };
      },
    },
    configureServer(server) {
      const handle = createMockFeedback();
      server.middlewares.use((request, response, next) => {
        const url = new URL(request.url ?? "/", "http://localhost");
        if (!url.pathname.startsWith("/__playground/")) {
          next();
          return;
        }
        void (async () => {
          if (url.pathname === "/__playground/feedback/jetbrains-mono.woff2") {
            const font = await readFile(
              new URL(
                "../../internal/browserfonts/jetbrains-mono-latin-wght-normal.woff2",
                import.meta.url,
              ),
            );
            response.setHeader("Content-Type", "font/woff2");
            response.end(font);
            return;
          }
          let body = "";
          request.setEncoding("utf8");
          for await (const chunk of request) {
            if (typeof chunk !== "string") throw new Error("expected a UTF-8 request body");
            body += chunk;
            if (Buffer.byteLength(body) > 256 * 1024) {
              response.writeHead(413).end();
              return;
            }
          }
          const result = await handle(
            new Request(url, {
              method: request.method ?? "GET",
              headers: {
                "Idempotency-Key": request.headers["idempotency-key"]?.toString() ?? "",
              },
              ...(body ? { body } : {}),
            }),
          );
          response.writeHead(result.status, Object.fromEntries(result.headers));
          response.end(Buffer.from(await result.arrayBuffer()));
        })().catch(next);
      });
    },
  };
}

function shadowStyles(): Plugin {
  return {
    name: "toolbar-playground-shadow-styles",
    apply: "serve",
    async hotUpdate({ file, read }) {
      if (!file.endsWith("/internal/publisher/toolbar/toolbar.css")) return;
      // send stylesheet text straight to the shadow root, without a CSS module
      // reimport or a toolbar remount that would discard the current draft.
      if (this.environment.name === "client")
        this.environment.hot.send("toolbar:styles", await read());
      return [];
    },
  };
}

export default defineConfig({
  root: import.meta.dirname,
  plugins: [mockFeedback(), shadowStyles()],
  resolve: {
    alias: [
      { find: /^react$/, replacement: "preact/compat" },
      { find: /^react\/jsx-runtime$/, replacement: "preact/jsx-runtime" },
    ],
    dedupe: ["preact"],
  },
  oxc: { jsx: { runtime: "automatic", importSource: "preact" } },
  server: {
    host: "127.0.0.1",
    port: 5174,
    strictPort: true,
    fs: { allow: [resolve(import.meta.dirname, "../..")] },
  },
});
