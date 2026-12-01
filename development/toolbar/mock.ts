import { randomUUID } from "node:crypto";
import { browserFeedbackEventRequestSchema } from "../../internal/publisher/browserapi/model.gen.ts";
import {
  reportInputSchema,
  threadSchema,
  type FeedbackEvent,
  type ReportInput,
  type Thread,
} from "../../internal/publisher/toolbar/model.ts";

// dev-only, in-memory responses for the real browser API client. no real access
// decisions, credentials, or publisher state are involved.
export function createMockFeedback() {
  const threads = new Map<string, Thread>();
  const events = new Map<string, FeedbackEvent[]>();
  const retries = new Map<string, { body: string; value: Thread | FeedbackEvent }>();
  const names = ["Sam", "Alex"];
  const sessions = new Map<string, { account: number; signedIn: boolean }>();
  let cursor = 0;

  function author(account = 0) {
    return { display_name: names[account] ?? "Sam", verified: true };
  }
  function create(input: ReportInput, account = 0): Thread {
    const id = "fb_" + randomUUID().replaceAll("-", "").slice(0, 22);
    const at = new Date().toISOString();
    const thread = threadSchema.parse({
      schema_version: 1,
      id,
      state: "open",
      message_count: "1",
      latest_event_cursor: String(++cursor),
      report: { text: input.text, created_at: at, author: author(account) },
      scope: { page_path: input.page_path, page_title: input.page_title },
      anchor: input.anchor,
      evidence: input.evidence,
    });
    threads.set(id, thread);
    events.set(id, [
      {
        schema_version: 1,
        feedback_id: id,
        cursor: String(cursor),
        type: "thread.created",
        actor: "reviewer",
        author: author(account),
        at,
      },
    ]);
    return thread;
  }
  function reset(): void {
    threads.clear();
    events.clear();
    retries.clear();
    cursor = 0;
    const evidence = { schema_version: 1 as const, actions: [], failed_requests: [] };
    create({
      schema_version: 1,
      text: 'Could this say "Publish preview" instead?',
      page_path: "/",
      anchor: { schema_version: 1, selectors: ["#publish-preview"], x: 0.5, y: 0.5 },
      evidence,
    });
    create({
      schema_version: 1,
      text: "The new layout looks good. Can we give the cards more space?",
      page_path: "/",
      evidence,
    });
    const resolved = create({
      schema_version: 1,
      text: "Show which team owns these settings.",
      page_path: "/settings",
      evidence,
    });
    resolved.state = "resolved";
    resolved.latest_event_cursor = String(++cursor);
    events.get(resolved.id)?.push({
      schema_version: 1,
      feedback_id: resolved.id,
      cursor: String(cursor),
      type: "thread.resolved",
      actor: "implementer",
      author: author(),
      at: new Date().toISOString(),
    });
  }
  reset();

  return async function handle(request: Request): Promise<Response> {
    const url = new URL(request.url);
    const supplied = request.headers
      .get("cookie")
      ?.match(/(?:^|;\s*)tnl-playground=([a-zA-Z0-9-]+)/)?.[1];
    const sessionID = supplied && sessions.has(supplied) ? supplied : randomUUID();
    const session = sessions.get(sessionID) ?? { account: 0, signedIn: true };
    sessions.set(sessionID, session);
    const cookie = `tnl-playground=${sessionID}; Path=/; HttpOnly; SameSite=Lax`;
    const path = url.pathname.replace(/^\/__playground\/(feedback|team)(?=\/|$)/, "/__tnl/$1");
    const json = (value: unknown, status = 200) =>
      Response.json(value, {
        status,
        headers: { "Cache-Control": "no-store", "Set-Cookie": cookie },
      });
    if (path === "/__tnl/team/session" && request.method === "GET")
      return json({
        signed_in: session.signedIn,
        ...(session.signedIn
          ? { display_name: author(session.account).display_name, team_member: true }
          : {}),
      });
    if (path === "/__tnl/feedback/session" && request.method === "GET")
      return json({
        signed_in: session.signedIn,
        service_id: "svc_0123456789abcdefghijkl",
        read_allowed: session.signedIn,
        write_allowed: session.signedIn,
        ...(session.signedIn
          ? {
              identity_id: `playground-${session.account}`,
              display_name: author(session.account).display_name,
            }
          : {}),
      });
    if (path === "/__tnl/team/logout" && request.method === "POST") {
      session.signedIn = false;
      return json({});
    }
    if (
      (path === "/__tnl/team/login" && request.method === "GET") ||
      (path === "/__tnl/team/switch" && request.method === "POST")
    ) {
      session.signedIn = true;
      if (path.endsWith("/switch")) session.account = (session.account + 1) % names.length;
      const back = url.searchParams.get("return") ?? "/";
      return new Response(null, {
        status: 303,
        headers: {
          Location: back.startsWith("/") && !back.startsWith("//") ? back : "/",
          "Set-Cookie": cookie,
        },
      });
    }
    if (path === "/__playground/reset" && request.method === "POST") {
      reset();
      return json({});
    }
    if (!session.signedIn && path.startsWith("/__tnl/feedback"))
      return json({ error: "sign in required" }, 401);
    if (path === "/__tnl/feedback/evidence" && request.method === "GET")
      return json({
        schema_version: 1,
        failed_requests: [{ method: "GET", path: "/api/example", status: 503, duration_ms: 42 }],
      });

    const match = /^\/__tnl\/feedback(?:\/(fb_[A-Za-z0-9]{22})(\/events)?)?$/.exec(path);
    if (!match) return json({ error: "not found" }, 404);
    const id = match[1];
    const thread = id ? threads.get(id) : undefined;
    if (id && !thread) return json({ error: "not found" }, 404);

    if (request.method === "GET") {
      if (thread && match[2]) {
        const after = url.searchParams.get("after_cursor");
        if (after !== null && !/^\d+$/.test(after)) return json({ error: "invalid cursor" }, 400);
        const history = events.get(thread.id) ?? [];
        const selected = after
          ? history.filter((event) => BigInt(event.cursor) > BigInt(after))
          : history;
        const page = selected.slice(0, 25);
        return json({
          schema_version: 1,
          events: page,
          event_cursor: String(cursor),
          ...(selected.length > 25 ? { next_cursor: page.at(-1)?.cursor } : {}),
        });
      }
      if (thread) return json(thread);
      const order = url.searchParams.get("order") ?? "id";
      if (order !== "id" && order !== "newest") return json({ error: "invalid order" }, 400);
      const creation = (id: string) => BigInt(events.get(id)?.[0]?.cursor ?? "0");
      const before = url.searchParams.get("cursor");
      if (order === "newest" && before && !threads.has(before))
        return json({ error: "not found" }, 404);
      const selected = [...threads.values()]
        .sort((a, b) =>
          order === "newest"
            ? creation(a.id) > creation(b.id)
              ? -1
              : 1
            : a.id.localeCompare(b.id),
        )
        .filter(
          (value) =>
            (!url.searchParams.has("path") ||
              value.scope.page_path === url.searchParams.get("path")) &&
            (!url.searchParams.has("state") || value.state === url.searchParams.get("state")) &&
            (!before ||
              (order === "newest" ? creation(value.id) < creation(before) : value.id > before)),
        );
      return json({
        schema_version: 1,
        threads: selected.slice(0, 100),
        event_cursor: String(cursor),
        ...(selected.length > 100 ? { next_cursor: selected[99]?.id } : {}),
      });
    }
    if (request.method !== "POST") return json({ error: "method not allowed" }, 405);
    const key = request.headers.get("Idempotency-Key");
    if (!key || key.length > 128) return json({ error: "idempotency key required" }, 400);
    const body = await request.text();
    const retryKey = `${session.account}:${path}:${key}`;
    const previous = retries.get(retryKey);
    if (previous)
      return previous.body === body
        ? json(previous.value)
        : json({ error: "idempotency conflict" }, 409);
    let input: unknown;
    try {
      input = JSON.parse(body);
    } catch {
      return json({ error: "invalid JSON" }, 400);
    }
    let value: Thread | FeedbackEvent;
    if (!id) {
      const parsed = reportInputSchema.safeParse(input);
      if (!parsed.success) return json({ error: "invalid report" }, 400);
      value = create(parsed.data, session.account);
    } else if (thread && match[2]) {
      const parsed = browserFeedbackEventRequestSchema.safeParse(input);
      if (!parsed.success || (parsed.data.type === "reply" && !parsed.data.text))
        return json({ error: "invalid event" }, 400);
      const { type, text } = parsed.data;
      value = {
        schema_version: 1,
        feedback_id: id,
        cursor: String(++cursor),
        type,
        actor: "reviewer",
        author: author(session.account),
        at: new Date().toISOString(),
        ...(text ? { text } : {}),
      };
      events.get(id)?.push(value);
      if (type === "thread.resolved") thread.state = "resolved";
      if (type === "thread.reopened") thread.state = "open";
      if (type === "reply") thread.message_count = String(Number(thread.message_count) + 1);
      thread.latest_event_cursor = String(cursor);
    } else return json({ error: "not found" }, 404);
    retries.set(retryKey, { body, value: structuredClone(value) });
    return json(value);
  };
}
