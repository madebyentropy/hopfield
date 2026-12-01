import { cp, mkdtemp, readFile, rm, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { chromium } from "playwright";
import { createServer } from "vite";
import { expect, test } from "vitest";
import config from "./vite.config.ts";

test("the real toolbar saves feedback and hot-reloads TSX and Shadow DOM CSS", async () => {
  // edit isolated copies, never an implementer's working tree.
  const repository = resolve(import.meta.dirname, "../..");
  const directory = await mkdtemp(join(tmpdir(), "tnl-toolbar-playground-"));
  try {
    await Promise.all([
      cp(import.meta.dirname, join(directory, "development/toolbar"), { recursive: true }),
      cp(
        join(repository, "internal/publisher/toolbar"),
        join(directory, "internal/publisher/toolbar"),
        {
          recursive: true,
        },
      ),
      cp(
        join(repository, "internal/publisher/browserapi"),
        join(directory, "internal/publisher/browserapi"),
        { recursive: true },
      ),
      cp(join(repository, "tsconfig.base.json"), join(directory, "tsconfig.base.json")),
      cp(join(repository, "internal/browserpage"), join(directory, "internal/browserpage"), {
        recursive: true,
      }),
      symlink(join(repository, "node_modules"), join(directory, "node_modules"), "dir"),
    ]);
    const server = await createServer({
      ...config,
      configFile: false,
      root: join(directory, "development/toolbar"),
      logLevel: "error",
      server: { host: "127.0.0.1", port: 0, fs: { allow: [directory, repository] } },
    });
    try {
      await server.listen();
      const browser = await chromium.launch({ channel: "chrome" });
      try {
        const page = await browser.newPage();
        page.setDefaultTimeout(5000);
        const errors: string[] = [];
        const reservedRequests: string[] = [];
        page.on("request", (request) => {
          const path = new URL(request.url()).pathname;
          if (path.startsWith("/__tnl/")) reservedRequests.push(path);
        });
        page.on("pageerror", (error) => errors.push(error.message));
        page.on("console", (message) => {
          if (message.type() === "error") errors.push(message.text());
        });
        const url = server.resolvedUrls?.local[0];
        if (!url) throw new Error("missing playground URL");
        await page.goto(url);
        const launcher = page.getByRole("button", { name: "Open tnl feedback" });
        await launcher.click();
        const comment = page.getByRole("menuitem", { name: /Comment/ });
        await comment.waitFor();
        await page.getByRole("button", { name: /^Show pinned feedback/ }).waitFor();
        await page.getByRole("menuitem", { name: "Sign out", exact: true }).waitFor();
        await comment.click();
        await page.getByRole("button", { name: "Comment on this page", exact: true }).click();
        await page.getByRole("textbox", { name: "Feedback", exact: true }).fill("Saved across HMR");
        await page.getByRole("button", { name: "Send feedback", exact: true }).click();
        await page.getByRole("heading", { name: "Saved across HMR", exact: true }).waitFor();
        expect(reservedRequests).toEqual([]);
        await page.getByRole("button", { name: "Close feedback", exact: true }).click();

        await page.evaluate(() => {
          document.documentElement.dataset.hmrSentinel = "same page";
        });
        const source = join(directory, "internal/publisher/toolbar/toolbar.tsx");
        const before = await readFile(source, "utf8");
        const oldLauncher = await launcher.elementHandle();
        await writeFile(
          source,
          before.replace("tnl feedback</Menu.Label>", "hot feedback</Menu.Label>"),
        );
        await page.waitForFunction((node) => !node?.isConnected, oldLauncher);
        await expect.poll(() => launcher.count()).toBe(1);
        await launcher.click();
        await page.getByText("hot feedback", { exact: true }).waitFor();
        expect(await page.evaluate(() => document.documentElement.dataset.hmrSentinel)).toBe(
          "same page",
        );

        await comment.click();
        await page.getByRole("button", { name: "Comment on this page", exact: true }).click();
        const draft = page.getByRole("textbox", { name: "Feedback", exact: true });
        await draft.fill("Keep this draft");
        const css = join(directory, "internal/publisher/toolbar/toolbar.css");
        await writeFile(
          css,
          (await readFile(css, "utf8")) + "\n.toolbar { outline: 3px solid rgb(255, 0, 255); }\n",
        );
        await expect
          .poll(() =>
            page.locator(".toolbar").evaluate((node) => getComputedStyle(node).outlineColor),
          )
          .toBe("rgb(255, 0, 255)");
        expect(await draft.inputValue()).toBe("Keep this draft");
        expect(await page.evaluate(() => document.documentElement.dataset.hmrSentinel)).toBe(
          "same page",
        );
        await page.reload();
        await launcher.click();
        await page.getByRole("menuitem", { name: "Resume draft" }).click();
        expect(await draft.inputValue()).toBe("Keep this draft");
        await page.getByRole("button", { name: "Close feedback" }).click();
        await launcher.click();
        await page.getByRole("menuitem", { name: "Feedback list" }).click();
        await page.getByRole("button", { name: "View Saved across HMR" }).waitFor();
        await expect
          .poll(() =>
            page.locator(".toolbar").evaluate((node) => getComputedStyle(node).outlineColor),
          )
          .toBe("rgb(255, 0, 255)");
        expect(await page.locator("[data-tnl-feedback]").count()).toBe(1);
        expect(errors).toEqual([]);
      } finally {
        await browser.close();
      }
    } finally {
      await server.close();
    }
  } finally {
    await rm(directory, { recursive: true, force: true });
  }
});
