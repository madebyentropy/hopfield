import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import {
  Link,
  Outlet,
  useNavigate,
  useParams,
  useRouterState,
  useSearch,
} from "@tanstack/react-router";
import { useChats } from "./chat-state.tsx";
import { defaultConversationId } from "./conversations.ts";
import { ThemeToggle } from "./theme.ts";
import { Drawer } from "@base-ui/react/drawer";

function SettingsDialog({ open, close }: { open: boolean; close: () => void }) {
  const settings = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    const dialog = settings.current;
    if (!dialog) return;
    if (open && !dialog.open) dialog.showModal();
    if (!open && dialog.open) dialog.close();
  }, [open]);

  return (
    <dialog
      class="settings"
      id="settings"
      aria-labelledby="settings-title"
      ref={settings}
      onCancel={(event) => {
        event.preventDefault();
        close();
      }}
      onClose={() => {
        if (open) close();
      }}
    >
      <div class="settings-header">
        <h2 id="settings-title">Settings</h2>
        <form method="dialog">
          <button class="icon-button" type="submit" aria-label="Close settings" autofocus>
            <svg viewBox="0 0 24 24" aria-hidden="true">
              <path d="m6 6 12 12M6 18 18 6" />
            </svg>
          </button>
        </form>
      </div>
      <div class="settings-row">
        <div>
          <h3>Appearance</h3>
          <p>Make yourself at home.</p>
        </div>
        <ThemeToggle />
      </div>
      <div class="settings-row demo-settings">
        <div>
          <h3>Feedback playground</h3>
          <p>Restore the sample feedback threads.</p>
        </div>
        <button
          class="reset-button"
          id="reset"
          type="button"
          onClick={() => {
            void fetch("/__playground/reset", { method: "POST" }).then(() => location.reload());
          }}
        >
          Reset feedback
        </button>
      </div>
    </dialog>
  );
}

export function AppShell() {
  const { chats } = useChats();
  const navigate = useNavigate();
  const { chatId } = useParams({ strict: false });
  const settingsOpen = useSearch({ from: "__root__" }).settings === true;
  const pathname = useRouterState({ select: (state) => state.location.pathname });
  const current = chats.find(
    (chat) => chat.id === (chatId ?? (pathname === "/" ? defaultConversationId : "")),
  );
  const title = current?.title ?? (pathname === "/new" ? "New chat" : "Conversation not found");
  const [sidebarOpen, setSidebarOpen] = useState(false);
  const [mobile, setMobile] = useState(() => matchMedia("(max-width: 700px)").matches);
  const sidebarToggle = useRef<HTMLButtonElement>(null);
  const newChat = useRef<HTMLAnchorElement>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const previousPath = useRef(pathname);
  const sidebarPath = useRef(pathname);

  function setSettings(open: boolean): void {
    void navigate({ to: ".", search: open ? { settings: true } : {}, replace: !open });
  }

  useEffect(() => {
    document.title = `${title} — tnl chat`;
  }, [title]);
  useLayoutEffect(() => {
    if (previousPath.current === pathname) return;
    previousPath.current = pathname;
    setSidebarOpen(false);
    heading.current?.focus({ preventScroll: true });
  }, [pathname]);
  useEffect(() => {
    const media = matchMedia("(max-width: 700px)");
    const changed = () => {
      setMobile(media.matches);
      setSidebarOpen(false);
    };
    media.addEventListener("change", changed);
    return () => media.removeEventListener("change", changed);
  }, []);

  const navigation = (
    <>
      <Link className="brand" to="/" aria-label="tnl chat home">
        <svg viewBox="0 0 24 24" aria-hidden="true">
          <path d="M20 11a8 8 0 0 1-8 8H5l-3 3V11a9 9 0 0 1 18 0Z" />
        </svg>
        tnl chat
      </Link>
      <Link
        className="new-chat"
        id="new-chat"
        to="/new"
        ref={newChat}
        onClick={() => setSidebarOpen(false)}
      >
        <svg viewBox="0 0 24 24" aria-hidden="true">
          <path d="M12 5v14M5 12h14" />
        </svg>
        New chat
      </Link>
      <nav class="chat-history" aria-label="Conversations">
        <h2>Recent</h2>
        <div id="chat-list">
          {chats.map((chat) => (
            <Link
              key={chat.id}
              to={chat.id === defaultConversationId ? "/" : "/chat/$chatId"}
              params={{ chatId: chat.id }}
              aria-current={current?.id === chat.id ? "page" : undefined}
              onClick={() => setSidebarOpen(false)}
            >
              {chat.title}
            </Link>
          ))}
        </div>
      </nav>
      <button
        class="profile"
        id="settings-open"
        type="button"
        aria-label="Settings"
        aria-haspopup="dialog"
        onClick={() => setSettings(true)}
      >
        <span class="avatar" aria-hidden="true">
          S
        </span>
        <span>
          Sam <small>Personal workspace</small>
        </span>
        <svg viewBox="0 0 24 24" aria-hidden="true">
          <path d="M5 7h14M5 17h14M9 4v6M15 14v6" />
        </svg>
      </button>
    </>
  );
  return (
    <>
      <Drawer.Root
        open={sidebarOpen}
        modal={false}
        swipeDirection="left"
        onOpenChange={(open, details) => {
          if (settingsOpen) {
            details.cancel();
            return;
          }
          if (open) sidebarPath.current = pathname;
          setSidebarOpen(open);
        }}
      >
        <div class="app-shell">
          {!mobile && (
            <aside class="sidebar" aria-label="Sidebar">
              {navigation}
            </aside>
          )}
          <main class="chat">
            <header class="chat-header">
              <Drawer.Trigger
                className="icon-button sidebar-toggle"
                id="sidebar-toggle"
                type="button"
                aria-label="Toggle sidebar"
                ref={sidebarToggle}
              >
                <svg viewBox="0 0 24 24" aria-hidden="true">
                  <rect x="3" y="4" width="18" height="16" rx="3" />
                  <path d="M9 4v16" />
                </svg>
              </Drawer.Trigger>
              <h1 id="chat-title" tabIndex={-1} ref={heading}>
                {title}
              </h1>
              <span class="model-label">Assistant</span>
            </header>
            <Outlet />
          </main>
        </div>
        {mobile && (
          <Drawer.Portal>
            <Drawer.Viewport className="sidebar-viewport">
              <Drawer.Popup
                className="sidebar"
                initialFocus={newChat}
                finalFocus={() =>
                  sidebarPath.current === pathname ? sidebarToggle.current : heading.current
                }
              >
                <Drawer.Title className="sr-only">Sidebar</Drawer.Title>
                {navigation}
              </Drawer.Popup>
            </Drawer.Viewport>
          </Drawer.Portal>
        )}
      </Drawer.Root>
      <SettingsDialog open={settingsOpen} close={() => setSettings(false)} />
    </>
  );
}
