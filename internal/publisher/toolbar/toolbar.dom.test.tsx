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
async function settledPanel(): Promise<void> {
  // the session check replaces the recovery panel; wait for the new focus scope.
  await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("dialog")));
}
async function openDraft(
  user: ReturnType<typeof userEvent.setup>,
  element: Element,
): Promise<void> {
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  const input = await screen.findByRole("textbox", { name: "Feedback" });
  await settledPanel();
  await user.click(input);
  await user.click(screen.getByRole("button", { name: "Pick element" }));
  await user.click(element);
  await screen.findByRole("textbox", { name: "Feedback" });
}
async function openThread(user: ReturnType<typeof userEvent.setup>): Promise<void> {
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await user.click(await screen.findByRole("button", { name: `View ${report.report.text}` }));
  await screen.findByRole("heading", { name: report.report.text });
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

test("closed feedback loads page annotations and fences them when access changes", async () => {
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
  await waitFor(() =>
    expect(api.list).toHaveBeenCalledWith("/", undefined, expect.any(AbortSignal), "open"),
  );
  expect(screen.queryByRole("dialog")).toBeNull();
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await screen.findByRole("region", { name: "Feedback list" });
  await waitFor(() => expect(api.list).toHaveBeenCalled());
  const signal = vi.mocked(api.list).mock.calls[0]?.[2];
  await user.click(screen.getByRole("button", { name: "Close feedback" }));
  expect(signal?.aborted).toBe(false);
  const requests = vi.mocked(fetch).mock.calls.length;
  vi.mocked(fetch).mockImplementation(async () =>
    Response.json({
      ...signedInSession,
      signed_in: false,
      read_allowed: false,
      write_allowed: false,
    }),
  );
  act(() => channels.at(-1)?.onmessage?.());
  await waitFor(() => expect(fetch).toHaveBeenCalledTimes(requests + 1));
  await waitFor(() => expect(signal?.aborted).toBe(true));
});

test("the list composer sends page feedback directly and preserves text while picking or cancelling", async () => {
  const { api, user } = mount(fixture([report]));
  const app = appButton();
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  const text = await screen.findByRole("textbox", { name: "Feedback" });
  await settledPanel();
  expect(screen.queryByRole("button", { name: "Send feedback" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Pick element" })).toBeNull();
  expect(document.activeElement).not.toBe(text);
  await user.type(text, "Keep writing");
  expect(screen.getByRole("button", { name: `View ${report.report.text}` })).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Pick element" }));
  await user.click(screen.getByRole("button", { name: "Cancel" }));
  expect((screen.getByRole("textbox", { name: "Feedback" }) as HTMLTextAreaElement).value).toBe(
    "Keep writing",
  );
  await user.click(screen.getByRole("button", { name: "Pick element" }));
  await user.click(app);
  expect((screen.getByRole("textbox", { name: "Feedback" }) as HTMLTextAreaElement).value).toBe(
    "Keep writing",
  );
  await user.click(screen.getByRole("button", { name: "Remove selected element" }));
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await waitFor(() => expect(api.report).toHaveBeenCalledTimes(1));
  const input = vi.mocked(api.report).mock.calls[0]?.[0];
  expect(input).toMatchObject({ text: "Keep writing", page_path: "/" });
  expect(input).not.toHaveProperty("anchor");
  expect(input?.evidence).not.toHaveProperty("element");
});

test("read-only visitors can read threads but cannot place, reply, or resolve", async () => {
  vi.mocked(fetch).mockImplementation(async () =>
    Response.json({ ...signedInSession, write_allowed: false }),
  );
  const { api, user } = mount(fixture([report]));
  await openThread(user);
  expect(screen.queryByRole("button", { name: "Resolve" })).toBeNull();
  expect(screen.queryByRole("textbox", { name: "Reply" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Back to list" }));
  expect(screen.queryByRole("textbox", { name: "Feedback" })).toBeNull();
  await user.keyboard("c");
  expect(screen.queryByRole("button", { name: "Pick element" })).toBeNull();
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
  await screen.findByRole("link", { name: "Sign in" });
  expect(screen.queryByRole("textbox")).toBeNull();
  vi.mocked(fetch).mockImplementation(async () => Response.json(signedInSession));
  refocus();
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
  const account = await screen.findByRole("button", { name: "Account: Sam" });
  await settledPanel();
  await user.click(account);
  await screen.findByRole("menuitem", { name: "Sign out" });
  await waitFor(() => expect(screen.getByRole("menu").contains(document.activeElement)).toBe(true));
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
  expect(screen.queryByRole("region", { name: "Feedback list" })).toBeNull();
  expect(screen.queryByText(report.report.text)).toBeNull();
  expect(vi.mocked(api.list).mock.calls[0]?.[2]?.aborted).toBe(true);
  vi.mocked(fetch).mockImplementation(async (input) =>
    String(input).endsWith("/logout")
      ? new Response(null, { status: 204 })
      : Response.json({
          signed_in: false,
          service_id: signedInSession.service_id,
          read_allowed: false,
          write_allowed: false,
        }),
  );
  await user.click(screen.getByRole("button", { name: "Retry sign out" }));
  await screen.findByRole("link", { name: "Sign in" });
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
  await screen.findByRole("region", { name: "Feedback list" });
  expect((screen.getByRole("textbox", { name: "Feedback" }) as HTMLTextAreaElement).value).toBe("");
  const previous = screen.getByRole("textbox", { name: "Feedback" });
  vi.mocked(fetch).mockImplementation(async () => Response.json(signedInSession));
  refocus();
  await waitFor(() => expect(previous.isConnected).toBe(false));
  await settledPanel();
  await next.user.click(screen.getByRole("button", { name: "Account: Sam" }));
  expect(within(await screen.findByRole("menu")).getByText("Sam")).toBeTruthy();
  expect((screen.getByRole("textbox", { name: "Feedback" }) as HTMLTextAreaElement).value).toBe("");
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
  const signIn = await screen.findByRole("link", { name: "Sign in" });
  expect(signIn.getAttribute("target")).toBe("_blank");
  expect(screen.queryByRole("textbox")).toBeNull();
  expect(screen.queryByRole("button", { name: "Pick element" })).toBeNull();
  expect(api.list).not.toHaveBeenCalled();
  expect(api.report).not.toHaveBeenCalled();
  expect(api.append).not.toHaveBeenCalled();
});

test("denied feedback keeps the independently verified browser name without exposing content", async () => {
  vi.mocked(fetch).mockImplementation(async (input) =>
    String(input) === "/__tnl/team/session"
      ? Response.json({ signed_in: true, display_name: "Sam Rivera", visit_allowed: true })
      : new Response(null, { status: 403 }),
  );
  const { user, api } = mount(fixture([report]));
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await screen.findByText("Feedback is unavailable for this preview.");
  expect(screen.getByRole("dialog").getAttribute("data-layout")).toBe("compact");
  await user.click(screen.getByRole("button", { name: "Account: Sam Rivera" }));
  expect(within(await screen.findByRole("menu")).getByText("Sam Rivera")).toBeTruthy();
  expect(screen.queryByText("This account cannot access feedback.")).toBeNull();
  expect(screen.queryByRole("textbox")).toBeNull();
  expect(api.list).not.toHaveBeenCalled();
  expect(api.report).not.toHaveBeenCalled();
});

test("a denied feedback response does not imply a signed-in account", async () => {
  vi.mocked(fetch).mockImplementation(async (input) =>
    String(input) === "/__tnl/team/session"
      ? Response.json({ signed_in: false })
      : new Response(null, { status: 403 }),
  );
  const { user, api } = mount();
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await screen.findByRole("link", { name: "Sign in" });
  await waitFor(() => expect(screen.queryByRole("button", { name: "Account" })).toBeNull());
  expect(screen.queryByText(/signed in as/i)).toBeNull();
  expect(api.list).not.toHaveBeenCalled();
});

test("an unavailable identity check never fabricates an account name", async () => {
  vi.mocked(fetch).mockImplementation(
    async (input) =>
      new Response(null, { status: String(input) === "/__tnl/team/session" ? 503 : 403 }),
  );
  const { user } = mount();
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await user.click(await screen.findByRole("button", { name: "Account" }));
  await within(await screen.findByRole("menu")).findByText("Could not check sign-in.");
  expect(screen.queryByText(/signed in as/i)).toBeNull();
});

test("signing out fences a late independent identity check", async () => {
  const identity = Promise.withResolvers<Response>();
  let signedIn = true;
  vi.mocked(fetch).mockImplementation(async (input) => {
    if (String(input).endsWith("/logout")) {
      signedIn = false;
      return new Response(null, { status: 204 });
    }
    if (String(input) === "/__tnl/team/session")
      return signedIn ? identity.promise : Response.json({ signed_in: false });
    return new Response(null, { status: signedIn ? 403 : 401 });
  });
  const { user } = mount();
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await user.click(await screen.findByRole("button", { name: "Account" }));
  await user.click(await screen.findByRole("menuitem", { name: "Sign out" }));
  await screen.findByRole("link", { name: "Sign in" });
  await act(async () => {
    identity.resolve(Response.json({ signed_in: true, display_name: "Previous account" }));
  });
  expect(screen.queryByRole("button", { name: /Account/ })).toBeNull();
  expect(screen.queryByText("Previous account")).toBeNull();
});

test("picking an element prevents app activation and attaches context automatically", async () => {
  const { api, user } = mount();
  const app = appButton();
  const clicked = vi.fn();
  app.addEventListener("click", clicked);
  await openDraft(user, app);
  expect(clicked).not.toHaveBeenCalled();
  expect(api.report).not.toHaveBeenCalled();
  await user.type(screen.getByRole("textbox", { name: "Feedback" }), "Improve this label");
  expect(screen.queryByRole("checkbox")).toBeNull();
  expect(screen.queryByText(/"selectors"/)).toBeNull();
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await waitFor(() => expect(api.report).toHaveBeenCalledTimes(1));
  expect(vi.mocked(api.report).mock.calls[0]?.[0]).toMatchObject({
    schema_version: 1,
    text: "Improve this label",
    anchor: { schema_version: 1, selectors: expect.arrayContaining(["#save"]) },
    evidence: {
      failed_requests: [{ method: "POST", path: "/api", status: 500, duration_ms: 25 }],
    },
  });
});

test("context is fetched only on send and a failed context request does not block feedback", async () => {
  const { api, user } = mount();
  const app = appButton();
  await user.click(app);
  await openDraft(user, app);
  vi.mocked(api.evidence).mockRejectedValueOnce(new FeedbackError("unavailable"));
  expect(api.evidence).not.toHaveBeenCalled();
  expect(api.report).not.toHaveBeenCalled();
  await user.type(screen.getByRole("textbox", { name: "Feedback" }), "Only this report");
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await waitFor(() => expect(api.report).toHaveBeenCalledTimes(1));
  expect(vi.mocked(api.report).mock.calls[0]?.[0].evidence).toMatchObject({
    element: { label: "Save" },
    actions: expect.arrayContaining([{ type: "click", label: "Save" }]),
    failed_requests: [],
  });
  expect(api.evidence).toHaveBeenCalledTimes(1);
});

test("automatic context is bounded and frozen across closing and manual retry", async () => {
  const { api, user } = mount();
  const app = appButton();
  for (let index = 0; index < 25; index++) await user.click(app);
  await openDraft(user, app);
  expect(api.evidence).not.toHaveBeenCalled();
  expect(api.report).not.toHaveBeenCalled();
  await user.type(screen.getByRole("textbox", { name: "Feedback" }), "Automatic context");
  vi.mocked(api.report).mockRejectedValueOnce(new Error("lost reply"));
  await user.click(screen.getByRole("button", { name: "Send feedback" }));
  await screen.findByRole("alert");
  await user.click(screen.getByRole("button", { name: "Close feedback" }));
  await user.click(app);
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await user.click(await screen.findByRole("button", { name: "Send feedback" }));
  await waitFor(() => expect(api.report).toHaveBeenCalledTimes(2));
  const [first, second] = vi.mocked(api.report).mock.calls;
  expect(first?.[0].evidence.actions).toHaveLength(20);
  expect(first?.[0].evidence.failed_requests).toEqual([
    { method: "POST", path: "/api", status: 500, duration_ms: 25 },
  ]);
  expect(second?.slice(0, 2)).toEqual(first?.slice(0, 2));
  expect(api.evidence).toHaveBeenCalledTimes(1);
});

test("clearing and closing removes an unsent draft without creating a server thread", async () => {
  const { api, user } = mount();
  await openDraft(user, appButton());
  await user.type(screen.getByRole("textbox", { name: "Feedback" }), "Unsent");
  await user.clear(screen.getByRole("textbox", { name: "Feedback" }));
  await user.click(screen.getByRole("button", { name: "Close feedback" }));
  expect(api.report).not.toHaveBeenCalled();
  expect(screen.queryByRole("textbox", { name: "Feedback" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  expect(
    ((await screen.findByRole("textbox", { name: "Feedback" })) as HTMLTextAreaElement).value,
  ).toBe("");
  expect(screen.queryByRole("button", { name: "Send feedback" })).toBeNull();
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
  await screen.findByRole("button", { name: "Resolve" });
  expect(
    within(screen.getByRole("list", { name: "History" })).getAllByRole("listitem"),
  ).toHaveLength(4);
});

test("the list spans pages and its tabs select the matching status", async () => {
  const { api, user } = mount(fixture([report]));
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  await waitFor(() =>
    expect(api.list).toHaveBeenCalledWith(undefined, undefined, expect.any(AbortSignal), "open"),
  );
  await user.click(await screen.findByRole("tab", { name: "Resolved" }));
  await waitFor(() =>
    expect(api.list).toHaveBeenCalledWith(
      undefined,
      undefined,
      expect.any(AbortSignal),
      "resolved",
    ),
  );
  expect(screen.getByRole("tab", { name: "Resolved" }).getAttribute("aria-selected")).toBe("true");
  expect(screen.getByRole("tabpanel", { name: "Resolved" })).toBeTruthy();
});

test("switching accounts clears old content and resumes when the original window receives focus", async () => {
  const { api, user } = mount(fixture([report]));
  await user.click(screen.getByRole("button", { name: "Open tnl feedback" }));
  const input = await screen.findByRole("textbox", { name: "Feedback" });
  await settledPanel();
  await user.type(input, "Sam's private draft");
  expect(JSON.stringify(sessionStorage)).toContain("Sam's private draft");
  await user.click(screen.getByRole("button", { name: "Account: Sam" }));
  await screen.findByRole("menu");
  const form = document.querySelector('form[action^="/__tnl/team/switch"]');
  if (!form) throw new Error("missing switch-account form");
  fireEvent.submit(form);
  await screen.findByText("Switching account…");
  expect(screen.queryByRole("region", { name: "Feedback list" })).toBeNull();
  expect(JSON.stringify(sessionStorage)).not.toContain("Sam's private draft");
  vi.mocked(fetch).mockImplementation(async () =>
    Response.json({ ...signedInSession, identity_id: "alex", display_name: "Alex" }),
  );
  vi.mocked(api.list).mockResolvedValue({ schema_version: 1, threads: [], event_cursor: "1" });
  fireEvent.focus(window);
  await screen.findByRole("button", { name: "Account: Alex" });
  expect((screen.getByRole("textbox", { name: "Feedback" }) as HTMLTextAreaElement).value).toBe("");
  expect(screen.queryByText(report.report.text)).toBeNull();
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

test("a missing anchor keeps its conversation readable", async () => {
  const missing = {
    ...report,
    anchor: { schema_version: 1 as const, selectors: ["#removed"], x: 0.5, y: 0.5 },
  };
  const { user } = mount(fixture([missing]));
  await openThread(user);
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

test("the closed sheet loads annotations without activating placement shortcuts", async () => {
  sessionStorage.clear();
  const { api } = mount();
  fireEvent.keyDown(document, { key: "c" });
  fireEvent.keyDown(document, { key: ".", metaKey: true });
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(screen.getByRole("button", { name: "Open tnl feedback" })).toBeTruthy();
  await waitFor(() => expect(api.list).toHaveBeenCalled());
  expect(fetch).toHaveBeenCalled();
  expect(screen.queryByRole("dialog")).toBeNull();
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
