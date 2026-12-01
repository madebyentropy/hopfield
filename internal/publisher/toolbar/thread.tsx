import { useRef } from "preact/hooks";
import { Popover } from "./popover.tsx";
import { Composer } from "./composer.tsx";
import { supportedAnchor } from "./anchors.ts";
import type { ReplyDraft } from "./drafts.ts";
import { relativeTime } from "./time.ts";
import type { FeedbackAPI } from "./api.ts";
import { mutationKey } from "./async.ts";
import type { BrowserEvent, Summary } from "./model.ts";
import { useConversation } from "./queries.ts";
import { safeFeedbackMessage } from "./errors.ts";
import { Avatar, CommentMeta } from "./author.tsx";
import { PixelIcon } from "./icon.tsx";

export function ThreadView({
  api,
  summary,
  writable,
  draft,
  changed,
  back,
  path,
  document,
  fallback,
  close,
}: {
  api: FeedbackAPI;
  summary: Summary;
  writable: boolean;
  draft: ReplyDraft;
  changed: (draft: ReplyDraft) => void;
  back: () => void;
  path: string;
  document: Document;
  fallback: Element;
  close: () => void;
}) {
  const id = summary.id;
  const keys = useRef(mutationKey());
  const { query, append, history } = useConversation(api, id);
  const thread = query.data?.thread ?? summary;
  const error = append.error ?? history.error ?? query.error;
  const quote = supportedAnchor(thread.anchor)?.selection?.text;
  function send(type: BrowserEvent): void {
    if (!writable || append.isPending || (type === "reply" && !draft.text.trim())) return;
    append.mutate(
      {
        type,
        text: type === "reply" ? draft.text.trim() : "",
        key: type === "reply" ? draft.key : keys.current({ id, type }),
      },
      {
        onSuccess: () => {
          if (type === "reply") changed({ text: "", key: crypto.randomUUID() });
          keys.current = mutationKey();
        },
      },
    );
  }
  return (
    <Popover
      document={document}
      fallback={fallback}
      title="tnl feedback"
      close={close}
      back={back}
      anchor={thread.scope.page_path === path ? supportedAnchor(thread.anchor) : undefined}
      pinId={thread.scope.page_path === path ? id : undefined}
      actions={
        writable && (
          <button
            type="button"
            class="icon-button resolve-button"
            aria-label={thread.state === "open" ? "Resolve" : "Reopen"}
            title={thread.state === "open" ? "Resolve" : "Reopen"}
            data-resolved={thread.state === "resolved"}
            disabled={append.isPending}
            onClick={() => send(thread.state === "open" ? "thread.resolved" : "thread.reopened")}
          >
            <PixelIcon name="check" />
          </button>
        )
      }
    >
      <section class="conversation" aria-label="Feedback thread">
        <div class="messages">
          {thread.scope.page_path !== path && (
            <a class="page-link" href={thread.scope.page_path}>
              {thread.scope.page_title || thread.scope.page_path}
            </a>
          )}
          <div class="message">
            <Avatar author={thread.report.author} />
            <div class="message-body">
              <CommentMeta author={thread.report.author} at={thread.report.created_at} />
              <h2>{thread.report.text}</h2>
              {quote && <blockquote>{quote}</blockquote>}
            </div>
          </div>
          <ol aria-label="History">
            {(query.data?.events ?? [])
              .filter((event) => event.type !== "thread.created")
              .map((event) => (
                <li key={event.cursor} class={event.text ? undefined : "status-event"}>
                  {event.text ? (
                    <div class="message">
                      <Avatar author={event.author} />
                      <div class="message-body">
                        <CommentMeta author={event.author} at={event.at} />
                        <p>{event.text}</p>
                      </div>
                    </div>
                  ) : (
                    <div class="comment-meta">
                      <span>{event.author?.display_name ?? "Reviewer"}</span>
                      <span>{event.type === "thread.resolved" ? "resolved" : "reopened"}</span>
                      <span aria-hidden="true">·</span>
                      <time dateTime={event.at}>{relativeTime(event.at)}</time>
                    </div>
                  )}
                </li>
              ))}
          </ol>
          {query.data?.olderCursor !== undefined && (
            <button
              type="button"
              class="text-button"
              disabled={history.isPending || append.isPending}
              onClick={() => history.mutate(query.data?.olderCursor ?? "0")}
            >
              More replies
            </button>
          )}
          {error && !append.error && <p role="status">{safeFeedbackMessage(error)}</p>}
        </div>
        {writable ? (
          <Composer
            label="Reply"
            placeholder="Reply…"
            text={draft.text}
            pending={append.isPending}
            error={append.error ? safeFeedbackMessage(append.error) : undefined}
            changed={(text) => {
              append.reset();
              changed({ text, key: crypto.randomUUID() });
            }}
            send={() => send("reply")}
          />
        ) : (
          <p class="muted read-only">You can read comments, but cannot reply.</p>
        )}
      </section>
    </Popover>
  );
}
