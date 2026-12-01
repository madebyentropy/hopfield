import {
  QueryCache,
  QueryClient,
  QueryClientProvider,
  useMutation,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";
import * as Menu from "@radix-ui/react-dropdown-menu";
import {
  Check,
  EyeOff,
  LogOut,
  MessageCircle,
  MessagesSquare,
  Monitor,
  Moon,
  Sun,
  UserRound,
  ArrowLeft,
} from "lucide-preact";
import { useEffect, useMemo, useRef, useState } from "preact/hooks";
import logo from "../../browserpage/favicon.svg?raw";
import { restoreAnchor, supportedAnchor, type AnchorTarget } from "./anchors.ts";
import type { FeedbackAPI } from "./api.ts";
import { FeedbackError } from "./errors.ts";
import { boundedText, observeActions } from "./evidence.ts";
import { clearDrafts, loadDrafts, saveDrafts, type Drafts } from "./drafts.ts";
import { FeedbackList, type ListFilters } from "./list.tsx";
import type { Action, Summary } from "./model.ts";
import { Pins } from "./pins.tsx";
import { Placement, SelectionHint } from "./placement.tsx";
import { Popover } from "./popover.tsx";
import { usePageFeedback } from "./queries.ts";
import { ReportForm } from "./report.tsx";
import { ThreadView } from "./thread.tsx";
import { feedbackSession } from "./session.ts";
import { useAppearance, type Appearance } from "./theme.ts";

type Props = { api: FeedbackAPI; document: Document; host: Element };
type Command = { kind: "placing" | "list" | "report"; id: number };
type View =
  | { kind: "closed" | "placing" | "list" | "report" }
  | { kind: "thread"; thread: Summary };
const activationKey = "tnl-feedback-active";
function remembered(document: Document): boolean {
  try {
    return document.defaultView?.sessionStorage.getItem(activationKey) === "true";
  } catch {
    return false;
  }
}

function FeedbackLayer({ api, document, host }: Props) {
  const client = useQueryClient();
  const [active, setActive] = useState(() => remembered(document));
  const [menuOpen, setMenuOpen] = useState(false);
  const [blocked, setBlocked] = useState(false);
  const [command, setCommand] = useState<Command>();
  const launcher = useRef<HTMLButtonElement>(null);
  const handingOffFocus = useRef(false);
  const drafts = useRef(new Map<string, Drafts>());
  const previousAccount = useRef<string | undefined>(undefined);
  const logoutGate = useRef(false);
  const [appearance, changeAppearance] = useAppearance(document, host);
  const session = useQuery({
    queryKey: ["feedback-session"],
    queryFn: async ({ signal }) => {
      const result = await feedbackSession(document, signal);
      signal.throwIfAborted();
      if (!logoutGate.current) setBlocked(false);
      return result;
    },
    enabled: active && !logoutGate.current,
    retry: false,
    refetchInterval: active ? 30_000 : false,
  });
  const account =
    session.data?.signed_in && session.data.identity_id
      ? session.data.service_id + ":" + session.data.identity_id
      : undefined;
  useEffect(() => {
    if (account && previousAccount.current && account !== previousAccount.current) {
      drafts.current.clear();
      clearDrafts(document);
      setCommand(undefined);
    }
    if (account) previousAccount.current = account;
  }, [account, document]);
  useEffect(() => {
    try {
      document.defaultView?.sessionStorage.setItem(activationKey, String(active));
    } catch {
      /* activation still works without storage */
    }
  }, [document, active]);
  useEffect(() => {
    const channel =
      typeof BroadcastChannel === "undefined"
        ? undefined
        : new BroadcastChannel("tnl-feedback-session");
    if (channel)
      channel.onmessage = () => {
        setBlocked(true);
        drafts.current.clear();
        clearDrafts(document);
        if (active) void session.refetch();
      };
    return () => channel?.close();
  }, [document, active]);
  function forget(): void {
    setBlocked(true);
    drafts.current.clear();
    clearDrafts(document);
    setCommand(undefined);
  }
  const logout = useMutation({
    onMutate: () => {
      logoutGate.current = true;
      forget();
      return client.cancelQueries({ queryKey: ["feedback-session"] });
    },
    mutationFn: async () => {
      const response = await document.defaultView?.fetch("/__tnl/team/logout", {
        method: "POST",
        credentials: "same-origin",
      });
      if (!response?.ok) throw new FeedbackError("unavailable");
    },
    onSuccess: async () => {
      await client.cancelQueries({ queryKey: ["feedback-session"] });
      logoutGate.current = false;
      client.setQueryData(["feedback-session"], {
        signed_in: false,
        service_id: "",
        read_allowed: false,
        write_allowed: false,
      });
      if (typeof BroadcastChannel !== "undefined") {
        const channel = new BroadcastChannel("tnl-feedback-session");
        channel.postMessage("changed");
        channel.close();
      }
      setBlocked(false);
    },
  });
  const allowed = active && !blocked && !session.isError && session.data?.read_allowed && account;
  function choose(kind: Command["kind"]): void {
    handingOffFocus.current = true;
    setCommand({ kind, id: Date.now() });
    setMenuOpen(false);
  }
  const path = document.location.pathname + document.location.search;
  const expired = session.error instanceof FeedbackError && session.error.code === "access_expired";
  return (
    <>
      <div class="toolbar">
        <Menu.Root
          open={menuOpen}
          modal={false}
          onOpenChange={(open) => {
            setMenuOpen(open);
            if (open) setActive(true);
          }}
        >
          <Menu.Trigger asChild>
            <button ref={launcher} type="button" class="launcher" aria-label="Open tnl feedback">
              <span aria-hidden="true" dangerouslySetInnerHTML={{ __html: logo }} />
            </button>
          </Menu.Trigger>
          <Menu.Content
            className="menu surface"
            side="top"
            align="end"
            sideOffset={12}
            collisionPadding={12}
            onCloseAutoFocus={(event) => {
              if (handingOffFocus.current) {
                event.preventDefault();
                handingOffFocus.current = false;
              }
            }}
          >
            <Menu.Label className="menu-label">tnl feedback</Menu.Label>
            {session.isPending && (
              <p role="status" class="menu-message">
                Checking access…
              </p>
            )}
            {session.error && (
              <div class="menu-message">
                <p role="status">
                  {expired ? "This account cannot access feedback." : "Could not check access."}
                </p>
                <button type="button" onClick={() => void session.refetch()}>
                  Retry
                </button>
              </div>
            )}
            {!session.isPending && !allowed && !logout.isPending && !logout.error && (
              <Menu.Item asChild>
                <a
                  href={"/__tnl/team/login?return=" + encodeURIComponent(path)}
                  target="_blank"
                  rel="noopener noreferrer"
                >
                  <UserRound size={16} />
                  Sign in to view feedback
                </a>
              </Menu.Item>
            )}
            {allowed && (
              <>
                <Menu.Item
                  disabled={!session.data?.write_allowed}
                  onSelect={() => choose("placing")}
                >
                  <MessageCircle size={16} />
                  Comment<kbd>C</kbd>
                </Menu.Item>
                <Menu.Item onSelect={() => choose("list")}>
                  <MessagesSquare size={16} />
                  Feedback list
                </Menu.Item>
                {(drafts.current.get(account)?.report ?? loadDrafts(document, account).report) && (
                  <Menu.Item onSelect={() => choose("report")}>Resume draft</Menu.Item>
                )}
                {!session.data?.write_allowed && (
                  <p class="menu-message muted">You have read-only feedback access.</p>
                )}
              </>
            )}
            <Menu.Separator className="menu-separator" />
            <Menu.Label className="menu-label">Appearance</Menu.Label>
            <Menu.RadioGroup
              value={appearance}
              onValueChange={(value) => {
                if (value === "system" || value === "light" || value === "dark")
                  changeAppearance(value);
              }}
            >
              {(
                [
                  ["system", Monitor, "System"],
                  ["light", Sun, "Light"],
                  ["dark", Moon, "Dark"],
                ] as const
              ).map(([value, Icon, label]: readonly [Appearance, typeof Sun, string]) => (
                <Menu.RadioItem value={value} key={value}>
                  <Icon size={16} />
                  {label}
                  <Menu.ItemIndicator className="menu-check">
                    <Check size={14} />
                  </Menu.ItemIndicator>
                </Menu.RadioItem>
              ))}
            </Menu.RadioGroup>
            <Menu.Separator className="menu-separator" />
            {(session.data?.signed_in || expired) && (
              <>
                <Menu.Label className="menu-label">
                  {session.data?.display_name ?? "Account"}
                </Menu.Label>
                <form
                  method="POST"
                  target="_blank"
                  action={"/__tnl/team/switch?return=" + encodeURIComponent(path)}
                  onSubmit={forget}
                >
                  <Menu.Item asChild>
                    <button type="submit">
                      <UserRound size={16} />
                      Switch account
                    </button>
                  </Menu.Item>
                </form>
                <Menu.Item
                  disabled={logout.isPending}
                  onSelect={(event) => {
                    event.preventDefault();
                    logout.mutate();
                  }}
                >
                  <LogOut size={16} />
                  {logout.isPending ? "Signing out…" : "Sign out"}
                </Menu.Item>
              </>
            )}
            {logout.error && (
              <div class="menu-message" role="alert">
                Could not sign out.
                <button type="button" onClick={() => logout.mutate()}>
                  Retry sign out
                </button>
              </div>
            )}
            <Menu.Item
              onSelect={() => {
                setActive(false);
                setCommand(undefined);
              }}
            >
              <EyeOff size={16} />
              Hide feedback
            </Menu.Item>
          </Menu.Content>
        </Menu.Root>
      </div>
      {allowed && (
        <AccountFeedback
          key={account}
          api={api}
          document={document}
          host={host}
          account={account}
          name={session.data?.display_name ?? ""}
          writable={session.data?.write_allowed === true}
          command={command}
          fallback={launcher.current ?? host}
          initial={drafts.current.get(account) ?? loadDrafts(document, account)}
          remember={(value) => {
            drafts.current.set(account, value);
            saveDrafts(document, account, value);
          }}
          accessLost={(hide) => {
            if (hide) {
              setBlocked(true);
              setCommand(undefined);
              setMenuOpen(true);
            }
            void session.refetch();
          }}
        />
      )}
    </>
  );
}

function AccountFeedback(
  props: Props & {
    account: string;
    name: string;
    writable: boolean;
    command: Command | undefined;
    fallback: Element;
    initial: Drafts;
    remember: (drafts: Drafts) => void;
    accessLost: (hide: boolean) => void;
  },
) {
  const notify = useRef(props.accessLost);
  notify.current = props.accessLost;
  const [client] = useState(
    () =>
      new QueryClient({
        queryCache: new QueryCache({
          onError: (error) => {
            if (
              error instanceof FeedbackError &&
              (error.code === "sign_in_required" || error.code === "access_expired")
            )
              notify.current(true);
          },
        }),
        defaultOptions: {
          queries: { retry: false, gcTime: 60_000 },
          mutations: {
            retry: false,
            onError: (error) => {
              if (
                error instanceof FeedbackError &&
                (error.code === "sign_in_required" || error.code === "access_expired")
              )
                notify.current(error.code === "sign_in_required");
            },
          },
        },
      }),
  );
  useEffect(
    () => () => {
      void client.cancelQueries();
      client.clear();
    },
    [client],
  );
  return (
    <QueryClientProvider client={client}>
      <AuthorizedFeedback {...props} />
    </QueryClientProvider>
  );
}

function AuthorizedFeedback({
  api,
  document,
  host,
  name,
  writable,
  command,
  fallback,
  initial,
  remember,
}: Parameters<typeof AccountFeedback>[0]) {
  const [path, setPath] = useState(document.location.pathname + document.location.search);
  const [view, setView] = useState<View>({ kind: "closed" });
  const [drafts, setDrafts] = useState(initial);
  const [filters, setFilters] = useState<ListFilters>({ pages: "current", state: "open" });
  const actions = useRef<Action[]>([{ type: "navigation", path: document.location.pathname }]);
  const client = useQueryClient();
  const query = usePageFeedback(api, path);
  const threads = useMemo(
    () => [
      ...new Map(
        (query.data?.pages.flatMap((page) => page.threads) ?? []).map((thread) => [
          thread.id,
          thread,
        ]),
      ).values(),
    ],
    [query.data],
  );
  const current =
    view.kind === "thread"
      ? (threads.find((thread) => thread.id === view.thread.id) ?? view.thread)
      : undefined;
  const update = (value: Drafts) => {
    remember(value);
    setDrafts(value);
  };
  useEffect(() => {
    if (command)
      setView({ kind: command.kind === "placing" && drafts.report ? "report" : command.kind });
  }, [command]);
  useEffect(
    () =>
      observeActions(document, host, (action) => {
        actions.current = [...actions.current.slice(-19), action];
      }),
    [document, host],
  );
  useEffect(() => {
    const window = document.defaultView;
    if (!window) return;
    const check = () => {
      const next = document.location.pathname + document.location.search;
      if (next !== path) {
        setPath(next);
        setView({ kind: "closed" });
      }
    };
    // history methods do not emit popstate; this small check runs only while active.
    const timer = window.setInterval(check, 500);
    window.addEventListener("popstate", check);
    return () => {
      window.clearInterval(timer);
      window.removeEventListener("popstate", check);
    };
  }, [document, path]);
  useEffect(() => {
    const key = (event: KeyboardEvent) => {
      if (event.defaultPrevented || event.isComposing) return;
      if (event.key === "Escape" && view.kind === "placing") {
        event.preventDefault();
        setView({ kind: "closed" });
      }
      const target = event.composedPath()[0];
      if (
        target instanceof Element &&
        target.closest("input,textarea,select,[contenteditable], [role=menu]")
      )
        return;
      if (
        event.key.toLowerCase() === "c" &&
        !event.metaKey &&
        !event.ctrlKey &&
        !event.altKey &&
        writable
      ) {
        event.preventDefault();
        setView({ kind: drafts.report ? "report" : "placing" });
      }
    };
    document.addEventListener("keydown", key);
    return () => document.removeEventListener("keydown", key);
  }, [document, writable, view.kind, drafts.report]);
  function newDraft(target?: AnchorTarget): void {
    update({
      ...drafts,
      report: {
        id: crypto.randomUUID(),
        path,
        title: boundedText(document.title, 256),
        text: "",
        target,
        actions: actions.current.slice(-20),
        includeActivity: false,
      },
    });
    setView({ kind: "report" });
  }
  function select(thread: Summary): void {
    setView({ kind: "thread", thread });
    if (thread.scope.page_path === path) {
      const anchor = supportedAnchor(thread.anchor);
      const element = anchor ? restoreAnchor(document, anchor)?.element : undefined;
      if (element instanceof HTMLElement) element.scrollIntoView?.({ block: "nearest" });
    }
  }
  const anchor = current?.scope.page_path === path ? supportedAnchor(current.anchor) : undefined;
  return (
    <>
      <Pins
        document={document}
        threads={
          current?.scope.page_path === path && !threads.some((thread) => thread.id === current.id)
            ? [...threads, current]
            : threads
        }
        selectedId={current?.id}
        select={(id) => {
          const thread = threads.find((thread) => thread.id === id) ?? current;
          if (thread) select(thread);
        }}
      />
      {view.kind === "placing" && writable && (
        <>
          <div class="placement-instruction surface" role="status">
            <span>Click anywhere to comment · Esc to cancel</span>
            <button type="button" onClick={() => newDraft()}>
              Comment on this page
            </button>
          </div>
          <Placement document={document} host={host} picked={newDraft} />
          <SelectionHint document={document} picked={newDraft} />
        </>
      )}
      {(view.kind === "list" ||
        current ||
        (view.kind === "report" && drafts.report && writable)) && (
        <Popover
          document={document}
          anchor={
            view.kind === "report" && drafts.report?.path === path
              ? drafts.report.target?.anchor
              : anchor
          }
          fallback={fallback}
          title={view.kind === "report" ? "New feedback" : current ? "Feedback" : "Feedback list"}
          close={() => setView({ kind: "closed" })}
        >
          {view.kind === "report" && drafts.report && writable && (
            <>
              {drafts.report.path !== path && (
                <p class="muted">
                  Draft on{" "}
                  <a href={document.location.origin + drafts.report.path}>{drafts.report.path}</a>
                </p>
              )}
              <ReportForm
                api={api}
                draft={drafts.report}
                changed={(report) => update({ ...drafts, report })}
                browserName={name}
                discard={() => {
                  update({ ...drafts, report: undefined });
                  setView({ kind: "closed" });
                }}
                saved={(thread) => {
                  update({ ...drafts, report: undefined });
                  void client.invalidateQueries({ queryKey: ["feedback-page"] });
                  select(thread);
                }}
              />
            </>
          )}
          {current && (
            <>
              <button type="button" class="text-button" onClick={() => setView({ kind: "list" })}>
                <ArrowLeft size={14} />
                Back to list
              </button>
              {current.scope.page_path !== path && (
                <p class="muted">
                  On{" "}
                  <a href={document.location.origin + current.scope.page_path}>
                    {current.scope.page_title || current.scope.page_path}
                  </a>
                </p>
              )}
              {anchor && !restoreAnchor(document, anchor) && (
                <p class="muted">
                  The element is no longer on this page; the conversation is still here.
                </p>
              )}
              <ThreadView
                key={current.id}
                api={api}
                id={current.id}
                signedIn={writable}
                draft={drafts.replies[current.id] ?? { text: "", key: crypto.randomUUID() }}
                changed={(draft) =>
                  update({
                    ...drafts,
                    replies: {
                      ...Object.fromEntries(Object.entries(drafts.replies).slice(-9)),
                      [current.id]: draft,
                    },
                  })
                }
              />
            </>
          )}
          {view.kind === "list" && (
            <>
              <FeedbackList
                api={api}
                path={path}
                filters={filters}
                changed={setFilters}
                select={select}
              />
            </>
          )}
        </Popover>
      )}
    </>
  );
}

export function Toolbar(props: Props) {
  const [client] = useState(
    () =>
      new QueryClient({
        defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
      }),
  );
  useEffect(
    () => () => {
      void client.cancelQueries();
      client.clear();
    },
    [client],
  );
  return (
    <QueryClientProvider client={client}>
      <FeedbackLayer {...props} />
    </QueryClientProvider>
  );
}
