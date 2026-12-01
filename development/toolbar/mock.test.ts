import { expect, test } from "vitest";
import { createFeedbackAPI } from "../../internal/publisher/toolbar/api.ts";
import type { ReportInput } from "../../internal/publisher/toolbar/model.ts";
import { createMockFeedback } from "./mock.ts";

function fixture() {
  const handle = createMockFeedback();
  let cookie = "";
  const fetcher: typeof fetch = async (input, init) => {
    const request = new Request(
      input instanceof Request ? input : new URL(input, "http://localhost"),
      init,
    );
    request.headers.set("Cookie", cookie);
    const response = await handle(request);
    cookie = response.headers.get("set-cookie")?.split(";")[0] ?? cookie;
    return response;
  };
  return { api: createFeedbackAPI(fetcher), fetcher, signal: new AbortController().signal };
}

const input: ReportInput = {
  schema_version: 1,
  text: "A playground report",
  page_path: "/",
  evidence: { schema_version: 1, actions: [], failed_requests: [] },
};

test("seeded feedback uses the real browser client and supports path and state filters", async () => {
  const { api, signal } = fixture();
  const all = await api.list(undefined, undefined, signal);
  expect(all.threads).toHaveLength(3);
  expect((await api.list("/", undefined, signal, "open")).threads).toHaveLength(2);
  expect((await api.list("/settings", undefined, signal, "resolved")).threads).toHaveLength(1);
  expect((await api.evidence(signal))[0]).toMatchObject({ path: "/api/example", status: 503 });
});

test("reports, replies, resolve, reopen, and cursors use the browser wire shapes", async () => {
  const { api, signal } = fixture();
  const report = await api.report(input, "report", signal);
  expect(report.report.text).toBe(input.text);
  expect((await api.events(report.id, undefined, signal)).events[0]?.type).toBe("thread.created");
  const reply = await api.append(report.id, "reply", "More detail", "reply", signal);
  await api.append(report.id, "thread.resolved", "", "resolve", signal);
  expect(await api.inspect(report.id, signal)).toMatchObject({
    state: "resolved",
    message_count: "2",
  });
  const reopened = await api.append(report.id, "thread.reopened", "Try again", "reopen", signal);
  expect((await api.inspect(report.id, signal)).state).toBe("open");
  const page = await api.events(report.id, reply.cursor, signal);
  expect(page.events.map((event) => event.type)).toEqual(["thread.resolved", "thread.reopened"]);
  expect(page.event_cursor).toBe(reopened.cursor);
});

test("retry keys do not duplicate reports or replies and reject changed input", async () => {
  const { api, signal } = fixture();
  const report = await api.report(input, "same-report", signal);
  expect((await api.report(input, "same-report", signal)).id).toBe(report.id);
  await expect(
    api.report({ ...input, text: "Changed" }, "same-report", signal),
  ).rejects.toMatchObject({
    code: "conflict",
  });
  const reply = await api.append(report.id, "reply", "Once", "same-reply", signal);
  expect(await api.append(report.id, "reply", "Once", "same-reply", signal)).toEqual(reply);
  expect((await api.inspect(report.id, signal)).message_count).toBe("2");
});

test("mock accounts can sign out, sign in, and switch; reset restores the samples", async () => {
  const { api, fetcher, signal } = fixture();
  await fetcher("/__tnl/team/logout", { method: "POST" });
  await expect(api.report(input, "signed-out", signal)).rejects.toMatchObject({
    code: "sign_in_required",
  });
  expect((await fetcher("/__tnl/team/login?return=//example.com")).headers.get("Location")).toBe(
    "/",
  );
  await fetcher("/__tnl/team/switch?return=/settings", { method: "POST" });
  const report = await api.report(input, "signed-in", signal);
  expect(report.report.author?.display_name).toBe("Alex");
  expect((await api.list(undefined, undefined, signal)).threads).toHaveLength(4);
  await fetcher("/__playground/reset", { method: "POST" });
  expect((await api.list(undefined, undefined, signal)).threads).toHaveLength(3);
});

test("malformed requests and missing feedback get explicit errors", async () => {
  const { api, fetcher, signal } = fixture();
  expect(
    (
      await fetcher("/__tnl/feedback", {
        method: "POST",
        headers: { "Idempotency-Key": "bad-json" },
        body: "{",
      })
    ).status,
  ).toBe(400);
  await expect(api.inspect("fb_0000000000000000000000", signal)).rejects.toMatchObject({
    code: "not_found",
  });
});

test("playground endpoint paths avoid the publisher's reserved API prefix", async () => {
  const { fetcher } = fixture();
  expect((await fetcher("/__playground/team/session")).status).toBe(200);
  const page: unknown = await (await fetcher("/__playground/feedback")).json();
  expect(page).toMatchObject({ schema_version: 1, threads: expect.any(Array) });
});
