import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { expect, test as base, type Page } from "playwright/test";
import { createServer } from "vite";
import config from "./vite.config.ts";

const test = base.extend<{ playground: string }>({
  playground: async ({ page }, use) => {
    const cache = await mkdtemp(join(tmpdir(), "tnl-chat-test-"));
    const server = await createServer({
      ...config,
      configFile: false,
      cacheDir: cache,
      logLevel: "error",
      server: {
        host: "127.0.0.1",
        port: 0,
        fs: { allow: [resolve(import.meta.dirname, "../..")] },
      },
    });
    try {
      await server.listen();
      const errors: string[] = [];
      page.on("pageerror", (error) => errors.push(error.message));
      const url = server.resolvedUrls?.local[0];
      if (!url) throw new Error("missing playground URL");
      await use(url);
      expect(errors).toEqual([]);
    } finally {
      await server.close();
      await rm(cache, { recursive: true, force: true });
    }
  },
});

async function openSidebar(page: Page, mobile: boolean): Promise<void> {
  if (mobile) await page.getByRole("button", { name: "Toggle sidebar" }).click();
}

test("chat drafts, local replies, and new conversations work together", async ({
  page,
  isMobile,
  playground,
}) => {
  await page.goto(playground);
  await expect(page.getByText("A tnl demo with simulated replies.", { exact: true })).toBeVisible();
  await expect(page.locator(".demo-note code")).toHaveText("tnl");
  if (!isMobile) {
    const title = page.getByRole("heading", { name: "Debugging a goroutine leak" });
    await title.dblclick({ position: { x: 20, y: 10 } });
    expect(await page.evaluate(() => document.getSelection()?.toString())).toBe("Debugging");
    const action = page.getByRole("button", { name: "Comment on selection" });
    await expect(action).toBeVisible();
    await expect(action).toHaveText("");
    const heading = await title.boundingBox();
    const hint = await action.boundingBox();
    expect(heading && hint && hint.y >= heading.y + heading.height).toBe(true);
    await action.click();
    await expect(page.locator(".draft-quote")).toHaveText("Debugging");
    await page.getByRole("button", { name: "Close feedback" }).click();
  }
  const input = page.getByRole("textbox", { name: "Message", exact: true });
  const send = page.getByRole("button", { name: "Send message" });
  await expect(send).toBeDisabled();
  await input.fill("The stacks are blocked on a channel send.");
  await openSidebar(page, isMobile);
  await page.getByRole("link", { name: "Sizing a PostgreSQL pool" }).click();
  await expect(page).toHaveURL(new URL("/chat/postgres", playground).href);
  await expect(input).toHaveValue("");
  await openSidebar(page, isMobile);
  await page.getByRole("link", { name: "Debugging a goroutine leak" }).click();
  await expect(input).toHaveValue("The stacks are blocked on a channel send.");
  if (isMobile) await send.click();
  else await input.press("Enter");
  await expect(page.getByRole("article", { name: "Your message" }).last()).toHaveText(
    "The stacks are blocked on a channel send.",
  );
  await expect(page.getByRole("article", { name: "Assistant response" }).last()).toContainText(
    "A larger buffer can hide the problem",
  );
  await expect(input).toHaveValue("");

  await openSidebar(page, isMobile);
  await page.getByRole("link", { name: "New chat", exact: true }).click();
  await expect(page.getByRole("heading", { name: "What can I help with?" })).toBeVisible();
  await input.fill("   ");
  await expect(send).toBeDisabled();
  await input.fill('How do I escape "<img>" in an HTML template?');
  await input.press("Shift+Enter");
  await input.pressSequentially("Show a small example.");
  await expect(page.getByRole("article", { name: "Your message" })).toHaveCount(0);
  await send.click();
  await expect(page).toHaveURL(/\/chat\/local-[a-f0-9-]+$/);
  await expect(page.getByRole("article", { name: "Your message" })).toHaveText(
    'How do I escape "<img>" in an HTML template?\nShow a small example.',
  );
  await expect(page.locator("#messages img")).toHaveCount(0);
  await expect(page.getByRole("article", { name: "Assistant response" })).toContainText(
    "small, concrete example",
  );
});

test("Settings controls the page and feedback toolbar appearance", async ({
  page,
  isMobile,
  playground,
}) => {
  await page.goto(new URL("/chat/postgres", playground).href);
  const toggle = page.getByRole("switch", { name: "Dark theme" });
  await expect(toggle).toHaveCount(0);
  await openSidebar(page, isMobile);
  const settings = page.getByRole("button", { name: "Settings", exact: true });
  await settings.click();
  await expect(page.getByRole("dialog", { name: "Settings" })).toBeVisible();
  await toggle.click();
  await expect(page.locator("html")).toHaveAttribute("data-theme", "dark");
  await expect(page.locator("[data-tnl-feedback]")).toHaveAttribute("data-appearance", "dark");
  await page.keyboard.press("Escape");
  await expect(page.getByRole("dialog", { name: "Settings" })).toBeHidden();
  await expect(page.getByRole("heading", { name: "Sizing a PostgreSQL pool" })).toBeVisible();
  await expect(settings).toBeFocused();
  await settings.click();
  await toggle.click();
  await expect(page.locator("[data-tnl-feedback]")).toHaveAttribute("data-appearance", "light");
});

test("long histories scroll without moving the composer or overflowing the page", async ({
  page,
  isMobile,
  playground,
}) => {
  await page.goto(playground);
  const scroll = page.locator("#conversation-scroll");
  for (const title of [
    "Debugging a goroutine leak",
    "Graceful HTTP server shutdown",
    "Sizing a PostgreSQL pool",
  ]) {
    await openSidebar(page, isMobile);
    await page.getByRole("link", { name: title, exact: true }).click();
    await expect
      .poll(() => scroll.evaluate((node) => node.scrollHeight > node.clientHeight * 2))
      .toBe(true);
    await scroll.evaluate((node) => {
      node.scrollTop = node.scrollHeight;
    });
    await expect(
      page.getByRole("article", { name: "Assistant response" }).last().locator("p").last(),
    ).toBeInViewport();
    await expect(page.getByRole("textbox", { name: "Message", exact: true })).toBeInViewport();
    expect(await page.evaluate(() => window.scrollY)).toBe(0);
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(
      true,
    );
  }
});
