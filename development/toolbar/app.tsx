import {
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
  useParams,
} from "@tanstack/react-router";
import { ChatProvider } from "./chat-state.tsx";
import { Conversation, MissingConversation, SavedConversation } from "./chat.tsx";
import { defaultConversationId } from "./conversations.ts";
import { AppShell } from "./shell.tsx";
import { ThemeRoot } from "./theme.ts";

const rootRoute = createRootRoute({
  validateSearch: (search: Record<string, unknown>): { settings?: true } =>
    search.settings === true || search.settings === "true" ? { settings: true } : {},
  component: AppShell,
  notFoundComponent: MissingConversation,
});
const indexRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/",
  component: () => <SavedConversation id={defaultConversationId} />,
});
const newRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/new",
  component: () => <Conversation />,
});
const chatRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/chat/$chatId",
  component: () => {
    const { chatId } = useParams({ from: "/chat/$chatId" });
    return <SavedConversation id={chatId} />;
  },
});
const router = createRouter({
  routeTree: rootRoute.addChildren([indexRoute, newRoute, chatRoute]),
});

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}

export function App() {
  return (
    <ThemeRoot>
      <ChatProvider>
        <RouterProvider router={router} />
      </ChatProvider>
    </ThemeRoot>
  );
}
