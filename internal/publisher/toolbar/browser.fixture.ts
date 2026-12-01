import { readFile } from "node:fs/promises";
import { test as base, expect, type Locator, type Page, type Request } from "playwright/test";
import { browserFeedbackEventRequestSchema } from "../browserapi/model.gen.ts";
import { reportInputSchema, type Anchor, type FeedbackEvent, type Thread } from "./model.ts";

const origin = "https://toolbar.test";
const bundle = readFile(new URL("./toolbar.js", import.meta.url), "utf8");
const at = "2026-10-05T00:00:00Z";
const html = `<!doctype html><html><head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<link rel="icon" href="data:,">
<style nonce="toolbar-test">
  body { margin: 16px; min-height: 2600px; font: 16px monospace; }
  #app { margin-top: 160px; margin-left: 32px; width: 260px; }
  #target { width: 140px; height: 48px; }
</style>
<script type="module" nonce="toolbar-test" src="/__tnl/feedback/toolbar.fixture.js"></script>
</head><body>
<button id="page-action">Page action</button>
<div id="app"><button id="target">Publish preview</button>
<p id="intro">A🙂 <strong>world</strong> end</p>
<p id="below">This text must not become part of the comment.</p></div>
<script nonce="toolbar-test">
  document.querySelectorAll("button").forEach(button => button.addEventListener("click", () => {
    button.dataset.clicks = String(Number(button.dataset.clicks || 0) + 1);
  }));
</script></body></html>`;

export function comment(index: number, text: string, anchor?: Anchor): Thread {
  return {
    schema_version: 1,
    id: "fb_" + String(index).padStart(22, "0"),
    state: "open",
    message_count: "1",
    latest_event_cursor: String(index + 1),
    scope: { page_path: "/" },
    report: { text, created_at: at, author: { display_name: "Sam Rivera", verified: true } },
    ...(anchor ? { anchor } : {}),
    evidence: { schema_version: 1, actions: [], failed_requests: [] },
  };
}

export const targetAnchor: Anchor = {
  schema_version: 1,
  selectors: ["#target"],
  x: 0.5,
  y: 0.5,
};

export type RecordedRequest = {
  method: string;
  path: string;
  search: string;
  key: string | undefined;
  body: unknown;
};

export class FeedbackFixture {
  readonly threads = new Map<string, Thread>();
  readonly events = new Map<string, FeedbackEvent[]>();
  readonly requests: RecordedRequest[] = [];
  readonly failures: string[] = [];
  readonly holds: {
    matches: (request: Request) => boolean;
    entered: () => void;
    wait: Promise<void>;
    release: () => void;
  }[] = [];
  readonly retries = new Map<string, { body: string; value: unknown }>();
  signedIn = true;
  account = "Sam";
  pageSize = 100;
  loseNextReportResponse = false;
  private cursor = 1000;

  readonly page: Page;

  constructor(page: Page) {
    this.page = page;
  }

  seed(...threads: Thread[]) {
    for (const thread of threads) this.threads.set(thread.id, structuredClone(thread));
  }

  hold(matches: (request: Request) => boolean) {
    const entered = Promise.withResolvers<void>();
    const response = Promise.withResolvers<void>();
    this.holds.push({
      matches,
      entered: entered.resolve,
      wait: response.promise,
      release: response.resolve,
    });
    return { entered: entered.promise, release: response.resolve };
  }

  async open() {
    await this.page.goto(origin, { waitUntil: "domcontentloaded" });
    await expect(this.page.getByRole("button", { name: "Open tnl feedback" })).toBeVisible();
  }

  async openList() {
    await this.page.getByRole("button", { name: "Open tnl feedback" }).click();
    await expect(this.page.getByRole("region", { name: "Feedback list" })).toBeVisible();
    await focusWithin(this.page.getByRole("dialog"));
  }

  async install() {
    await this.page.context().route(origin + "/**", async (route) => {
      const request = route.request();
      const url = new URL(request.url());
      const path = url.pathname;
      const method = request.method();
      if (path === "/__tnl/feedback/toolbar.fixture.js")
        return route.fulfill({ contentType: "text/javascript", body: await bundle });
      if (path === "/")
        return route.fulfill({
          contentType: "text/html",
          headers: {
            "Content-Security-Policy":
              "default-src 'none'; script-src 'nonce-toolbar-test'; style-src 'nonce-toolbar-test'; img-src data:; font-src 'self'; connect-src 'self'; form-action 'self'",
          },
          body: html,
        });
      this.requests.push({
        method,
        path,
        search: url.search,
        key: request.headers()["idempotency-key"],
        body: request.postData() ? (JSON.parse(request.postData() ?? "") as unknown) : undefined,
      });
      const hold = this.holds.find((hold) => hold.matches(request));
      if (hold) {
        hold.entered();
        await hold.wait;
      }
      const json = (value: unknown, status = 200) => route.fulfill({ json: value, status });
      if (path === "/__tnl/team/session")
        return json({
          signed_in: this.signedIn,
          ...(this.signedIn ? { display_name: this.account } : {}),
        });
      if (path === "/__tnl/feedback/session")
        return json({
          signed_in: this.signedIn,
          service_id: "svc_0123456789abcdefghijkl",
          read_allowed: this.signedIn,
          write_allowed: this.signedIn,
          ...(this.signedIn
            ? { identity_id: this.account.toLowerCase(), display_name: this.account }
            : {}),
        });
      if (path === "/__tnl/team/logout" && method === "POST") {
        this.signedIn = false;
        return json({});
      }
      if (path === "/__tnl/team/switch" && method === "POST") {
        this.account = "Alex";
        return route.fulfill({ status: 303, headers: { Location: "/" } });
      }
      if (path === "/__tnl/feedback/evidence")
        return json({ schema_version: 1, failed_requests: [] });
      if (!this.signedIn) return json({ error: "sign in required" }, 401);
      if (path === "/__tnl/feedback" && method === "GET") {
        const threads = [...this.threads.values()]
          .reverse()
          .filter(
            (thread) =>
              (!url.searchParams.has("path") ||
                thread.scope.page_path === url.searchParams.get("path")) &&
              (!url.searchParams.has("state") || thread.state === url.searchParams.get("state")),
          );
        const cursor = url.searchParams.get("cursor");
        const start = cursor ? threads.findIndex((thread) => thread.id === cursor) + 1 : 0;
        const page = threads.slice(start, start + this.pageSize);
        return json({
          schema_version: 1,
          threads: page,
          event_cursor: String(this.cursor),
          ...(start + page.length < threads.length ? { next_cursor: page.at(-1)?.id } : {}),
        });
      }
      const match = /^\/__tnl\/feedback\/(fb_[a-zA-Z0-9]{22})(\/events)?$/.exec(path);
      const thread = match?.[1] ? this.threads.get(match[1]) : undefined;
      if (method === "GET" && thread)
        return json(
          match?.[2]
            ? {
                schema_version: 1,
                events: this.events.get(thread.id) ?? [],
                event_cursor: String(this.cursor),
              }
            : thread,
        );
      if (method === "POST" && (path === "/__tnl/feedback" || (thread && match?.[2]))) {
        const key = request.headers()["idempotency-key"];
        if (!key) return json({ error: "idempotency key required" }, 400);
        const retryKey = this.account + ":" + path + ":" + key;
        const body = request.postData() ?? "";
        const previous = this.retries.get(retryKey);
        if (previous)
          return previous.body === body ? json(previous.value) : json({ error: "conflict" }, 409);
        let value: Thread | FeedbackEvent;
        if (thread) {
          const input = browserFeedbackEventRequestSchema.parse(JSON.parse(body));
          value = {
            schema_version: 1,
            feedback_id: thread.id,
            cursor: String(++this.cursor),
            type: input.type,
            actor: "reviewer",
            at,
            author: { display_name: this.account, verified: true },
            ...(input.text ? { text: input.text } : {}),
          };
          this.events.set(thread.id, [...(this.events.get(thread.id) ?? []), value]);
          thread.latest_event_cursor = value.cursor;
          if (input.type === "reply")
            thread.message_count = String(Number(thread.message_count) + 1);
          if (input.type === "thread.resolved") thread.state = "resolved";
          if (input.type === "thread.reopened") thread.state = "open";
        } else {
          const input = reportInputSchema.parse(JSON.parse(body));
          value = {
            ...comment(++this.cursor, input.text, input.anchor),
            scope: { page_path: input.page_path },
            evidence: input.evidence,
          };
          this.threads.set(value.id, value);
        }
        this.retries.set(retryKey, { body, value: structuredClone(value) });
        if (this.loseNextReportResponse && path === "/__tnl/feedback") {
          this.loseNextReportResponse = false;
          return json({ error: "response lost after saving" }, 503);
        }
        return json(value);
      }
      this.failures.push(method + " " + path);
      return json({ error: "unexpected fixture request" }, 500);
    });
  }
}

export const test = base.extend<{ feedback: FeedbackFixture }>({
  feedback: async ({ page }, use, info) => {
    const fixture = new FeedbackFixture(page);
    const errors: string[] = [];
    page.on("pageerror", (error) => errors.push(error.message));
    page.on("console", (message) => {
      if (message.type() === "error" && /Content Security Policy/i.test(message.text()))
        errors.push(message.text());
    });
    await fixture.install();
    try {
      await use(fixture);
      expect(fixture.failures, "unexpected browser API requests").toEqual([]);
      expect(errors, "browser errors or CSP violations").toEqual([]);
    } finally {
      for (const hold of fixture.holds) hold.release();
      if (info.status !== info.expectedStatus)
        await info.attach("feedback-requests", {
          body: JSON.stringify(
            { requests: fixture.requests, errors, failures: fixture.failures },
            null,
            2,
          ),
          contentType: "application/json",
        });
    }
  },
});
export { expect };

export async function focusWithin(locator: Locator) {
  await expect
    .poll(() =>
      locator.evaluate((node) => {
        const root = node.getRootNode();
        return (
          root instanceof ShadowRoot &&
          !!root.activeElement &&
          (root.activeElement === node || node.contains(root.activeElement))
        );
      }),
    )
    .toBe(true);
}

export async function withinViewport(locator: Locator, page: Page) {
  await expect(locator).toBeVisible();
  await expect
    .poll(
      async () => {
        const box = await locator.boundingBox();
        const viewport = page.viewportSize();
        return (
          !!box &&
          !!viewport &&
          box.x >= 0 &&
          box.y >= 0 &&
          box.x + box.width <= viewport.width &&
          box.y + box.height <= viewport.height
        );
      },
      { message: "the complete control stays within the viewport" },
    )
    .toBe(true);
}
