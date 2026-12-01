/** @jsxImportSource preact */
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/preact";
import { userEvent } from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import type { FeedbackAPI } from "./api.ts";
import { Toolbar } from "./toolbar.tsx";
import type { FeedbackEvent, Summary, Thread } from "./model.ts";
import { FeedbackError } from "./errors.ts";
import { Pins } from "./pins.tsx";
import { focusManager } from "@tanstack/react-query";

const signedInSession = {
  signed_in: true,
  display_name: "Sam",
  identity_id: "sam",
  service_id: "svc_0123456789abcdefghijkl",
  read_allowed: true,
  write_allowed: true,
};
function refocus(): void {
  act(() => {
    focusManager.setFocused(false);
    focusManager.setFocused(true);
  });
}

const id = "fb_0123456789abcdefghijkl";
const report: Thread = {
  schema_version: 1,
  id,
  state: "open",
  message_count: "1",
  latest_event_cursor: "1",
  scope: { page_path: "/" },
  report: { text: "Please use a clearer label", created_at: "2026-10-05T00:00:00Z" },
  evidence: { schema_version: 1, actions: [], failed_requests: [] },
};
const created: FeedbackEvent = {
  schema_version: 1,
  cursor: "1",
  feedback_id: id,
  type: "thread.created",
  actor: "reviewer",
  at: "2026-10-05T00:00:00Z",
};
function fixture(threads: Summary[] = []): FeedbackAPI {
  return {
    list: vi
      .fn<FeedbackAPI["list"]>()
      .mockResolvedValue({ schema_version: 1, threads, event_cursor: "1" }),
    inspect: vi.fn<FeedbackAPI["inspect"]>().mockResolvedValue(report),
    events: vi
      .fn<FeedbackAPI["events"]>()
      .mockResolvedValue({ schema_version: 1, events: [created], event_cursor: "1" }),
    evidence: vi
      .fn<FeedbackAPI["evidence"]>()
      .mockResolvedValue([{ method: "POST", path: "/api", status: 500, duration_ms: 25 }]),
    report: vi.fn<FeedbackAPI["report"]>().mockResolvedValue(report),
    append: vi.fn<FeedbackAPI["append"]>().mockImplementation(async (_, type, text) => ({
      ...created,
      cursor: "2",
      type,
      ...(text ? { text } : {}),
    })),
  };
}
function mount(api = fixture()) {
  const host = document.createElement("div");
  document.body.append(host);
  const view = render(<Toolbar api={api} document={document} host={host} />, { container: host });
  return { api, host, ...view, user: userEvent.setup() };
}
function appButton(): HTMLButtonElement {
  const button = document.createElement("button");
  button.id = "save";
  button.textContent = "Save";
  document.body.append(button);
  return button;
}
async function openDraft(
  user: ReturnType<typeof userEvent.setup>,
  element: Element,
): Promise<void> {
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await user.click(await screen.findByRole("menuitem", { name: /Comment/ }));
  await user.click(element);
  await screen.findByRole("textbox", { name: "Feedback" });
}
async function openThread(user: ReturnType<typeof userEvent.setup>): Promise<void> {
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await user.click(await screen.findByRole("menuitem", { name: "Feedback list" }));
  await user.click(await screen.findByRole("button", { name: `View ${report.report.text}` }));
  await screen.findByRole("button", { name: "Resolve" });
}
beforeEach(() => {
  sessionStorage.clear();
  sessionStorage.setItem("tnl-feedback-active", "true");
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>().mockImplementation(async () =>
      Response.json({
        signed_in: true,
        display_name: "Sam",
        team_member: false,
        identity_id: "sam",
        service_id: "svc_0123456789abcdefghijkl",
        read_allowed: true,
        write_allowed: true,
      }),
    ),
  );
});
afterEach(() => {
  act(() => cleanup());
  document.body.replaceChildren();
  document.getSelection()?.removeAllRanges();
  window.history.replaceState(null, "", "/");
  vi.unstubAllGlobals();
  focusManager.setFocused(undefined);
});

test("inactive feedback makes no session or feedback requests", async () => {
  sessionStorage.clear();
  const channels: { onmessage: (() => void) | null }[] = [];
  vi.stubGlobal(
    "BroadcastChannel",
    class {
      onmessage: (() => void) | null = null;
      constructor() {
        channels.push(this);
      }
      close() {}
    },
  );
  const api = fixture();
  vi.mocked(api.list).mockImplementation(
    (_, __, signal) =>
      new Promise((_, reject) => {
        signal?.addEventListener("abort", () => reject(signal.reason), { once: true });
      }),
  );
  const { user } = mount(api);
  act(() => channels.at(-1)?.onmessage?.());
  expect(fetch).not.toHaveBeenCalled();
  expect(api.list).not.toHaveBeenCalled();
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await screen.findByRole("menuitem", { name: "Feedback list" });
  await waitFor(() => expect(api.list).toHaveBeenCalled());
  const signal = vi.mocked(api.list).mock.calls[0]?.[2];
  await user.click(screen.getByRole("menuitem", { name: "Hide feedback" }));
  expect(signal?.aborted).toBe(true);
  const requests = vi.mocked(fetch).mock.calls.length;
  act(() => channels.at(-1)?.onmessage?.());
  expect(fetch).toHaveBeenCalledTimes(requests);
});

test("read-only visitors can read threads but cannot place, reply, or resolve", async () => {
  vi.mocked(fetch).mockImplementation(async () =>
    Response.json({ ...signedInSession, write_allowed: false }),
  );
  const { api, user } = mount(fixture([report]));
  await openThread(user);
  expect((screen.getByRole("button", { name: "Resolve" }) as HTMLButtonElement).disabled).toBe(
    true,
  );
  expect((screen.getByRole("textbox", { name: "Reply" }) as HTMLTextAreaElement).disabled).toBe(
    true,
  );
  await user.click(screen.getByRole("button", { name: "Close feedback" }));
  await user.keyboard("c");
  expect(screen.queryByRole("button", { name: "Comment on this page" })).toBeNull();
  expect(api.report).not.toHaveBeenCalled();
  expect(api.append).not.toHaveBeenCalled();
});

test("sign-in recovery restores the same account's draft and retries only on request", async () => {
  const api = fixture();
  vi.mocked(api.report).mockImplementationOnce(async () => {
    vi.mocked(fetch).mockImplementation(async () =>
      Response.json({
        ...signedInSession,
        signed_in: false,
        read_allowed: false,
        write_allowed: false,
      }),
    );
    throw new FeedbackError("sign_in_required");
  });
  const { user } = mount(api);
  await openDraft(user, appButton());
  await user.type(screen.getByRole("textbox", { name: "Feedback" }), "recover this draft");
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await screen.findByRole("menuitem", { name: "Sign in to view feedback" });
  expect(screen.queryByRole("textbox")).toBeNull();
  vi.mocked(fetch).mockImplementation(async () => Response.json(signedInSession));
  refocus();
  await user.click(await screen.findByRole("menuitem", { name: "Resume draft" }));
  expect(
    ((await screen.findByRole("textbox", { name: "Feedback" })) as HTMLTextAreaElement).value,
  ).toBe("recover this draft");
  expect(api.report).toHaveBeenCalledTimes(1);
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await waitFor(() => expect(api.report).toHaveBeenCalledTimes(2));
  expect(vi.mocked(api.report).mock.calls[1]?.slice(0, 2)).toEqual(
    vi.mocked(api.report).mock.calls[0]?.slice(0, 2),
  );
});

test("logout fences a late feedback response and keeps content hidden after revocation fails", async () => {
  const late = Promise.withResolvers<Awaited<ReturnType<FeedbackAPI["list"]>>>();
  const api = fixture();
  vi.mocked(api.list).mockReturnValue(late.promise);
  const { user } = mount(api);
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await screen.findByRole("menuitem", { name: "Sign out" });
  await waitFor(() => expect(api.list).toHaveBeenCalled());
  vi.mocked(fetch).mockImplementation(async (input) =>
    String(input).endsWith("/logout")
      ? new Response(null, { status: 503 })
      : Response.json(signedInSession),
  );
  await user.click(screen.getByRole("menuitem", { name: "Sign out" }));
  await screen.findByRole("button", { name: "Retry sign out" });
  await act(async () => {
    late.resolve({ schema_version: 1, threads: [report], event_cursor: "1" });
  });
  refocus();
  expect(screen.queryByRole("menuitem", { name: "Feedback list" })).toBeNull();
  expect(screen.queryByText(report.report.text)).toBeNull();
  expect(vi.mocked(api.list).mock.calls[0]?.[2]?.aborted).toBe(true);
  vi.mocked(fetch).mockImplementation(async () => new Response(null, { status: 204 }));
  await user.click(screen.getByRole("button", { name: "Retry sign out" }));
  await screen.findByRole("menuitem", { name: "Sign in to view feedback" });
});

test("switching identities clears drafts, including when the toolbar remounts", async () => {
  const { user, unmount } = mount();
  await openDraft(user, appButton());
  await user.type(screen.getByRole("textbox", { name: "Feedback" }), "Sam's private draft");
  unmount();
  vi.mocked(fetch).mockImplementation(async () =>
    Response.json({ ...signedInSession, identity_id: "jo", display_name: "Jo" }),
  );
  const next = mount();
  await next.user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await screen.findByRole("menuitem", { name: "Feedback list" });
  expect(screen.queryByRole("menuitem", { name: "Resume draft" })).toBeNull();
  vi.mocked(fetch).mockImplementation(async () => Response.json(signedInSession));
  refocus();
  await screen.findByText("Sam");
  expect(screen.queryByRole("menuitem", { name: "Resume draft" })).toBeNull();
});

test("network failures preserve the report and evidence until a manual retry with the same key", async () => {
  const api = fixture();
  vi.mocked(api.report).mockRejectedValueOnce(new FeedbackError("unavailable"));
  const { user } = mount(api);
  await openDraft(user, appButton());
  const text = screen.getByRole("textbox", { name: "Feedback" });
  await user.type(text, "keep this draft");
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await screen.findByRole("alert");
  expect((text as HTMLTextAreaElement).value).toBe("keep this draft");
  expect(api.report).toHaveBeenCalledTimes(1);
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await waitFor(() => expect(api.report).toHaveBeenCalledTimes(2));
  const calls = vi.mocked(api.report).mock.calls;
  expect(calls[1]?.[0]).toEqual(calls[0]?.[0]);
  expect(calls[1]?.[1]).toEqual(calls[0]?.[1]);
});

test("a rejected reply keeps its text and requires an explicit retry", async () => {
  const api = fixture([{ ...report, report: { ...report.report }, id }]);
  vi.mocked(api.append).mockRejectedValueOnce(new FeedbackError("unavailable"));
  const { user } = mount(api);
  await openThread(user);
  const text = screen.getByRole("textbox", { name: "Reply" });
  await user.type(text, "reply draft");
  await user.click(screen.getByRole("button", { name: "Send reply" }));
  await screen.findByText(/could not save or load/i);
  expect((text as HTMLTextAreaElement).value).toBe("reply draft");
  expect(api.append).toHaveBeenCalledTimes(1);
  await user.click(screen.getByRole("button", { name: "Send reply" }));
  await waitFor(() => expect(api.append).toHaveBeenCalledTimes(2));
  expect(vi.mocked(api.append).mock.calls[1]?.slice(0, 4)).toEqual(
    vi.mocked(api.append).mock.calls[0]?.slice(0, 4),
  );
});

test("a signed-in visitor sends feedback under the account name instead of an unverified name", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>().mockResolvedValue(
      Response.json({
        signed_in: true,
        display_name: "Sam",
        team_member: false,
        identity_id: "sam",
        service_id: "svc_0123456789abcdefghijkl",
        read_allowed: true,
        write_allowed: true,
      }),
    ),
  );
  const { api, user } = mount();
  await openDraft(user, appButton());
  expect(screen.getByText("Sam")).toBeTruthy();
  expect(screen.queryByRole("textbox", { name: /name \(optional/i })).toBeNull();
  await user.type(screen.getByRole("textbox", { name: "Feedback" }), "Suggestion from Sam");
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await waitFor(() => expect(api.report).toHaveBeenCalledTimes(1));
  expect(vi.mocked(api.report).mock.calls[0]?.[0]).not.toHaveProperty("display_name");
});

test("signed-out visitors cannot fetch or see feedback, pins, or a composer", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>().mockResolvedValue(
      Response.json({
        signed_in: false,
        service_id: "svc_0123456789abcdefghijkl",
        read_allowed: false,
        write_allowed: false,
      }),
    ),
  );
  const api = fixture([{ ...report }]);
  const { user } = mount(api);
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  const signIn = await screen.findByRole("menuitem", { name: "Sign in to view feedback" });
  expect(signIn.getAttribute("target")).toBe("_blank");
  expect(screen.queryByRole("textbox")).toBeNull();
  expect(screen.queryByRole("menuitem", { name: "Comment" })).toBeNull();
  expect(api.list).not.toHaveBeenCalled();
  expect(api.report).not.toHaveBeenCalled();
  expect(api.append).not.toHaveBeenCalled();
});

test("placement creates only a local draft, prevents app activation, and sends subtle context", async () => {
  const { api, user } = mount();
  const app = appButton();
  const clicked = vi.fn();
  app.addEventListener("click", clicked);
  await openDraft(user, app);
  expect(clicked).not.toHaveBeenCalled();
  expect(api.report).not.toHaveBeenCalled();
  await user.type(screen.getByRole("textbox", { name: "Feedback" }), "Improve this label");
  await user.click(screen.getByRole("checkbox", { name: "Include activity" }));
  await user.click(screen.getByText(/^context/));
  await screen.findByText(/POST \/api/);
  expect(screen.queryByText(/"selectors"/)).toBeNull();
  await user.click(screen.getByRole("checkbox", { name: "Include activity" }));
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await waitFor(() => expect(api.report).toHaveBeenCalledTimes(1));
  expect(vi.mocked(api.report).mock.calls[0]?.[0]).toMatchObject({
    schema_version: 1,
    text: "Improve this label",
    anchor: { schema_version: 1, selectors: expect.arrayContaining(["#save"]) },
    evidence: { actions: [], failed_requests: [] },
  });
});

test("activity is omitted by default and draft creation does not fetch request context", async () => {
  const { api, user } = mount();
  const app = appButton();
  await user.click(app);
  await openDraft(user, app);
  expect(
    (screen.getByRole("checkbox", { name: "Include activity" }) as HTMLInputElement).checked,
  ).toBe(false);
  expect(api.evidence).not.toHaveBeenCalled();
  expect(api.report).not.toHaveBeenCalled();
  await user.type(screen.getByRole("textbox", { name: "Feedback" }), "Only this report");
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await waitFor(() => expect(api.report).toHaveBeenCalledTimes(1));
  expect(vi.mocked(api.report).mock.calls[0]?.[0].evidence).toMatchObject({
    element: { label: "Save" },
    actions: [],
    failed_requests: [],
  });
  expect(api.evidence).not.toHaveBeenCalled();
});

test("activity is explicitly selected, reviewable, bounded, and frozen across a manual retry", async () => {
  const { api, user } = mount();
  const app = appButton();
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await screen.findByRole("menuitem", { name: /Comment/ });
  await user.keyboard("{Escape}");
  await waitFor(() => expect(api.list).toHaveBeenCalled());
  for (let index = 0; index < 25; index++) await user.click(app);
  await openDraft(user, app);
  expect(api.evidence).not.toHaveBeenCalled();
  await user.click(screen.getByRole("checkbox", { name: "Include activity" }));
  await user.click(screen.getByText(/^context/));
  await screen.findByText(/POST \/api/);
  expect(screen.getByText("recent activity")).toBeTruthy();
  expect(screen.getByText(/labels and paths may contain sensitive text/i)).toBeTruthy();
  expect(api.report).not.toHaveBeenCalled();
  await user.type(screen.getByRole("textbox", { name: "Feedback" }), "Reviewed context");
  vi.mocked(api.report).mockRejectedValueOnce(new Error("lost reply"));
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await screen.findByRole("alert");
  await user.click(app);
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await user.click(await screen.findByRole("menuitem", { name: "Resume draft" }));
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await waitFor(() => expect(api.report).toHaveBeenCalledTimes(2));
  const [first, second] = vi.mocked(api.report).mock.calls;
  expect(first?.[0].evidence.actions).toHaveLength(20);
  expect(first?.[0].evidence.failed_requests).toEqual([
    { method: "POST", path: "/api", status: 500, duration_ms: 25 },
  ]);
  expect(second?.slice(0, 2)).toEqual(first?.slice(0, 2));
  expect(api.evidence).toHaveBeenCalledTimes(1);
});

test("explicit discard removes an unsent draft without creating a server thread", async () => {
  const { api, user } = mount();
  await openDraft(user, appButton());
  await user.type(screen.getByRole("textbox", { name: "Feedback" }), "Unsent");
  await user.click(screen.getByRole("button", { name: "Discard" }));
  expect(api.report).not.toHaveBeenCalled();
  expect(screen.queryByRole("textbox", { name: "Feedback" })).toBeNull();
});

test("a lost response retries the frozen report with its original idempotency key", async () => {
  const { api, user } = mount();
  vi.mocked(api.report).mockRejectedValueOnce(new Error("try again"));
  await openDraft(user, appButton());
  await user.type(screen.getByRole("textbox", { name: "Feedback" }), "Copy suggestion");
  await user.click(await screen.findByRole("button", { name: "Send feedback" }));
  await screen.findByRole("alert");
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await waitFor(() => expect(api.report).toHaveBeenCalledTimes(2));
  const [first, second] = vi.mocked(api.report).mock.calls;
  expect(first?.slice(0, 2)).toEqual(second?.slice(0, 2));
});

test("reply, resolve, and reopen share the same conversation and preserve history", async () => {
  const { api, user } = mount(fixture([report]));
  await openThread(user);
  await user.type(screen.getByRole("textbox", { name: "Reply" }), "Thanks");
  await user.click(screen.getByRole("button", { name: "Send reply" }));
  await waitFor(() =>
    expect(api.append).toHaveBeenCalledWith(
      id,
      "reply",
      "Thanks",
      expect.any(String),
      expect.any(AbortSignal),
    ),
  );
  vi.mocked(api.append).mockImplementationOnce(async () => {
    vi.mocked(api.inspect).mockResolvedValue({ ...report, state: "resolved" });
    return { ...created, cursor: "3", type: "thread.resolved" };
  });
  await user.click(screen.getByRole("button", { name: "Resolve" }));
  await screen.findByRole("button", { name: "Reopen" });
  await user.type(screen.getByRole("textbox", { name: "Reply" }), "A clarification");
  vi.mocked(api.append).mockResolvedValueOnce({
    ...created,
    cursor: "4",
    type: "reply",
    text: "A clarification",
  });
  await user.click(screen.getByRole("button", { name: "Send reply" }));
  await waitFor(() => expect(api.append).toHaveBeenCalledTimes(3));
  expect(vi.mocked(api.append).mock.calls[2]?.slice(0, 3)).toEqual([
    id,
    "reply",
    "A clarification",
  ]);
  expect(screen.getByRole("button", { name: "Reopen" })).toBeTruthy();
  vi.mocked(api.append).mockImplementationOnce(async () => {
    vi.mocked(api.inspect).mockResolvedValue(report);
    return { ...created, cursor: "5", type: "thread.reopened" };
  });
  await user.click(screen.getByRole("button", { name: "Reopen" }));
  await screen.findByRole("button", { name: "Send reply" });
  expect(
    within(screen.getByRole("list", { name: "History" })).getAllByRole("listitem"),
  ).toHaveLength(4);
});

test("page and status filters are sent to the hostname-scoped API", async () => {
  const { api, user } = mount(fixture([report]));
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await user.click(await screen.findByRole("menuitem", { name: "Feedback list" }));
  await user.selectOptions(screen.getByRole("combobox", { name: "Pages" }), "all");
  await waitFor(() =>
    expect(api.list).toHaveBeenCalledWith(undefined, undefined, expect.any(AbortSignal), "open"),
  );
  await user.selectOptions(screen.getByRole("combobox", { name: "Status" }), "resolved");
  await waitFor(() =>
    expect(api.list).toHaveBeenCalledWith(
      undefined,
      undefined,
      expect.any(AbortSignal),
      "resolved",
    ),
  );
});

test("a resolved pin stays marked while selected and disappears when deselected", async () => {
  const app = appButton();
  vi.spyOn(app, "getBoundingClientRect").mockReturnValue(new DOMRect(20, 30, 100, 50));
  const threads: Summary[] = [
    {
      ...report,
      state: "resolved",
      anchor: { schema_version: 1, selectors: ["#save"], x: 0, y: 0 },
    },
  ];
  const select = vi.fn();
  const { rerender } = render(
    <Pins document={document} threads={threads} select={select} selectedId={id} />,
  );
  const name = `Show pinned feedback: ${report.report.text}`;
  expect((await screen.findByRole("button", { name })).getAttribute("aria-pressed")).toBe("true");
  rerender(<Pins document={document} threads={threads} select={select} />);
  await waitFor(() => expect(screen.queryByRole("button", { name })).toBeNull());
});

test("a missing anchor keeps its conversation readable without a reattachment action", async () => {
  const missing = {
    ...report,
    anchor: { schema_version: 1 as const, selectors: ["#removed"], x: 0.5, y: 0.5 },
  };
  const { user } = mount(fixture([missing]));
  await openThread(user);
  expect(screen.getByText(/element is no longer/)).toBeTruthy();
  expect(screen.getByRole("heading", { name: report.report.text })).toBeTruthy();
  expect(screen.queryByRole("button", { name: /place|reattach/i })).toBeNull();
});

test("polling updates replies and status without a refresh control or lost draft", async () => {
  const { api, user } = mount(fixture([report]));
  await openThread(user);
  const textarea = screen.getByRole("textbox", { name: "Reply" });
  await user.type(textarea, "Draft");
  vi.mocked(api.events).mockResolvedValueOnce({
    schema_version: 1,
    events: [{ ...created, cursor: "2", type: "reply", text: "Remote reply" }],
    event_cursor: "2",
  });
  vi.mocked(api.inspect).mockResolvedValueOnce({ ...report, state: "resolved" });
  await waitFor(() => expect(screen.getByText("Remote reply")).toBeTruthy(), { timeout: 4000 });
  await screen.findByRole("button", { name: "Reopen" });
  expect((textarea as HTMLTextAreaElement).value).toBe("Draft");
  expect(document.activeElement).toBe(textarea);
  expect(screen.queryByRole("button", { name: /refresh/i })).toBeNull();
  const calls = vi.mocked(api.events).mock.calls.length;
  await user.click(screen.getByRole("button", { name: "Back to list" }));
  await new Promise((resolve) => setTimeout(resolve, 2100));
  expect(vi.mocked(api.events).mock.calls).toHaveLength(calls);
});

test("the dormant launcher does not fetch feedback or activate placement shortcuts", async () => {
  sessionStorage.clear();
  const { api } = mount();
  fireEvent.keyDown(document, { key: "c" });
  fireEvent.keyDown(document, { key: ".", metaKey: true });
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(screen.getByRole("button", { name: "Open tnl feedback" })).toBeTruthy();
  expect(api.list).not.toHaveBeenCalled();
  expect(fetch).not.toHaveBeenCalled();
});

test("Escape parks a draft and navigation cannot change its page or text", async () => {
  const { user, api } = mount();
  await openDraft(user, appButton());
  await user.type(screen.getByRole("textbox", { name: "Feedback" }), "Keep me");
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("textbox")).toBeNull();
  act(() => {
    window.history.pushState(null, "", "/next");
    window.dispatchEvent(new PopStateEvent("popstate"));
  });
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await user.click(await screen.findByRole("menuitem", { name: "Resume draft" }));
  expect(
    ((await screen.findByRole("textbox", { name: "Feedback" })) as HTMLTextAreaElement).value,
  ).toBe("Keep me");
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await waitFor(() => expect(api.report).toHaveBeenCalled());
  expect(vi.mocked(api.report).mock.calls[0]?.[0].page_path).toBe("/");
});

test("resolving a thread does not consume an unsent reply", async () => {
  const { api, user } = mount(fixture([report]));
  await openThread(user);
  await user.type(screen.getByRole("textbox", { name: "Reply" }), "Still writing");
  await user.click(screen.getByRole("button", { name: "Resolve" }));
  await waitFor(() => expect(api.append).toHaveBeenCalled());
  expect(vi.mocked(api.append).mock.calls[0]?.slice(0, 3)).toEqual([id, "thread.resolved", ""]);
  expect((screen.getByRole("textbox", { name: "Reply" }) as HTMLTextAreaElement).value).toBe(
    "Still writing",
  );
});
