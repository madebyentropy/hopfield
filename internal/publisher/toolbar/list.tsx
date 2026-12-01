import { useLayoutEffect, useRef } from "preact/hooks";
import type { Summary } from "./model.ts";
import type { usePageFeedback } from "./queries.ts";
import { Avatar, CommentMeta } from "./author.tsx";
import { safeFeedbackMessage } from "./errors.ts";
import { PixelIcon } from "./icon.tsx";
import { Tabs } from "@base-ui/react/tabs";
import type { ComponentChildren } from "preact";

export type FeedbackStatus = "open" | "resolved";
export type ListPosition = { top: number };

export function FeedbackTabs({
  status,
  change,
  grouped,
  children,
}: {
  status: FeedbackStatus;
  change: (status: FeedbackStatus) => void;
  grouped: boolean;
  children: ComponentChildren;
}) {
  if (grouped) return <div class="list-panel">{children}</div>;
  return (
    <Tabs.Root
      className="list-panel"
      value={status}
      onValueChange={(value) => {
        if (value === "open" || value === "resolved") change(value);
      }}
    >
      <Tabs.List className="feedback-tabs" aria-label="Feedback status" activateOnFocus>
        {(["open", "resolved"] as const).map((value) => (
          <Tabs.Tab key={value} value={value}>
            {value === "open" ? "Open" : "Resolved"}
          </Tabs.Tab>
        ))}
      </Tabs.List>
      {(["open", "resolved"] as const).map((value) => (
        <Tabs.Panel key={value} className="list-panel" value={value}>
          {status === value ? children : null}
        </Tabs.Panel>
      ))}
    </Tabs.Root>
  );
}

export function FeedbackList({
  query,
  threads,
  resolved,
  select,
  restored,
  position,
}: {
  query: ReturnType<typeof usePageFeedback>;
  threads: Summary[];
  resolved: boolean;
  select: (thread: Summary) => void;
  restored?: string | undefined;
  position?: ListPosition | undefined;
}) {
  const root = useRef<HTMLElement>(null);
  useLayoutEffect(() => {
    if (root.current && position && !query.isPending) root.current.scrollTop = position.top;
  }, [position, query.isPending]);
  useLayoutEffect(() => {
    if (restored)
      root.current?.querySelector<HTMLButtonElement>(`[data-thread="${restored}"]`)?.focus();
  }, [restored]);
  return (
    <section
      ref={root}
      class="feedback-list"
      aria-label="Feedback list"
      aria-busy={query.isPending}
      onScroll={(event) => {
        const list = event.currentTarget;
        if (position && !query.isPending && list.isConnected && list.clientHeight > 0)
          position.top = list.scrollTop;
      }}
    >
      {query.isPending && <p role="status">Loading…</p>}
      {query.error && (
        <p role="status">
          {safeFeedbackMessage(query.error)}{" "}
          <button type="button" onClick={() => void query.refetch()}>
            Retry
          </button>
        </p>
      )}
      {!query.isPending && !query.error && !threads.length && (
        <p class="empty">{resolved ? "No resolved comments." : "No comments yet."}</p>
      )}
      <ul class="feedback-cards">
        {threads.map((thread) => (
          <li key={thread.id}>
            <button
              type="button"
              class="feedback-row"
              data-thread={thread.id}
              data-autofocus={restored === thread.id || undefined}
              aria-label={`View ${thread.report.text}`}
              onClick={() => select(thread)}
            >
              <Avatar author={thread.report.author} />
              <div class="feedback-row-content">
                <CommentMeta author={thread.report.author} at={thread.report.created_at} />
                <p>{thread.report.text}</p>
              </div>
              <PixelIcon name="next" />
            </button>
          </li>
        ))}
      </ul>
      {query.hasNextPage && (
        <button
          type="button"
          class="text-button"
          disabled={query.isFetchingNextPage}
          onClick={() => void query.fetchNextPage()}
        >
          More comments
        </button>
      )}
    </section>
  );
}
