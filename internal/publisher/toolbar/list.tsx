import { usePageFeedback } from "./queries.ts";
import type { FeedbackAPI } from "./api.ts";
import type { Summary } from "./model.ts";
import { relativeTime } from "./time.ts";

export type ListFilters = { pages: "current" | "all"; state: "open" | "resolved" | "all" };

export function FeedbackList({
  api,
  path,
  filters,
  changed,
  select,
}: {
  api: FeedbackAPI;
  path: string;
  filters: ListFilters;
  changed: (filters: ListFilters) => void;
  select: (thread: Summary, threads: Summary[]) => void;
}) {
  const query = usePageFeedback(
    api,
    filters.pages === "current" ? path : undefined,
    filters.state === "all" ? undefined : filters.state,
  );
  const threads = [
    ...new Map(
      (query.data?.pages.flatMap((page) => page.threads) ?? []).map((thread) => [
        thread.id,
        thread,
      ]),
    ).values(),
  ];
  return (
    <section aria-label="Feedback list">
      <div class="list-filters">
        <label>
          Pages
          <select
            value={filters.pages}
            onChange={(event) =>
              changed({
                ...filters,
                pages: event.currentTarget.value === "all" ? "all" : "current",
              })
            }
          >
            <option value="current">This page</option>
            <option value="all">All pages</option>
          </select>
        </label>
        <label>
          Status
          <select
            value={filters.state}
            onChange={(event) =>
              changed({
                ...filters,
                state:
                  event.currentTarget.value === "all"
                    ? "all"
                    : event.currentTarget.value === "resolved"
                      ? "resolved"
                      : "open",
              })
            }
          >
            <option value="open">Open</option>
            <option value="resolved">Resolved</option>
            <option value="all">All</option>
          </select>
        </label>
      </div>
      {query.isPending && <p role="status">loading feedback…</p>}
      {query.error && (
        <p role="status">
          {safeFeedbackMessage(query.error)}
          <button type="button" onClick={() => void query.refetch()}>
            Retry
          </button>
        </p>
      )}
      {!query.isPending && !query.error && !threads.length && (
        <p class="muted">no feedback here yet</p>
      )}
      <ul class="feedback-cards">
        {threads.map((thread) => (
          <li key={thread.id}>
            <button
              type="button"
              class="feedback-row"
              aria-label={`View ${thread.report.text}`}
              onClick={() => select(thread, threads)}
            >
              <div class="comment-meta">
                <span>
                  {thread.report.author?.display_name ?? "anonymous"}
                  {thread.report.author && !thread.report.author.verified && (
                    <small> · unverified</small>
                  )}
                </span>
                <time dateTime={thread.report.created_at}>
                  {relativeTime(thread.report.created_at)}
                </time>
              </div>
              <p>{thread.report.text}</p>
              <small>
                {filters.pages === "all" &&
                  `${thread.scope.page_title || thread.scope.page_path} · `}
                {thread.message_count} {thread.message_count === "1" ? "message" : "messages"}
              </small>
            </button>
          </li>
        ))}
      </ul>
      {query.hasNextPage && (
        <button
          type="button"
          disabled={query.isFetchingNextPage}
          onClick={() => {
            void query.fetchNextPage();
          }}
        >
          more feedback
        </button>
      )}
    </section>
  );
}
import { safeFeedbackMessage } from "./errors.ts";
