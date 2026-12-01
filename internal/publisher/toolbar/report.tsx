import { useMutation, useQuery } from "@tanstack/react-query";
import { Send, Trash2 } from "lucide-preact";
import { useViewSignal } from "./queries.ts";
import type { FeedbackAPI } from "./api.ts";
import type { ReportDraft } from "./drafts.ts";
import type { Evidence, ReportInput, Thread } from "./model.ts";
import { EvidenceView } from "./evidence-view.tsx";
import { FeedbackError, safeFeedbackMessage } from "./errors.ts";

export function ReportForm({
  api,
  draft,
  changed,
  saved,
  discard,
  browserName,
}: {
  api: FeedbackAPI;
  draft: ReportDraft;
  changed: (draft: ReportDraft) => void;
  saved: (thread: Thread) => void;
  discard: () => void;
  browserName: string;
}) {
  const signal = useViewSignal();
  const failures = useQuery({
    queryKey: ["draft-context", draft.id],
    queryFn: async ({ signal }) => {
      const result = await api.evidence(signal);
      return result;
    },
    initialData: draft.failures,
    enabled: draft.includeActivity && !draft.submission,
    staleTime: Infinity,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });
  const evidence: Evidence = {
    schema_version: 1,
    ...(draft.target?.element ? { element: draft.target.element } : {}),
    actions: draft.includeActivity ? draft.actions : [],
    failed_requests: draft.includeActivity ? (draft.failures ?? failures.data ?? []) : [],
  };
  const send = useMutation({
    mutationFn: ({ input, key }: { input: ReportInput; key: string }) => {
      if (new TextEncoder().encode(input.text).length > 4000)
        throw new FeedbackError("text_too_long");
      return api.report(input, key, signal);
    },
    onSuccess: (thread) => {
      if (!signal.aborted) saved(thread);
    },
  });
  const ready =
    !!draft.text.trim() &&
    !send.isPending &&
    (!draft.includeActivity || !!draft.submission || !!draft.failures || failures.isSuccess);
  function submit(): void {
    if (!ready) return;
    const submission = draft.submission ?? {
      key: crypto.randomUUID(),
      input: {
        schema_version: 1 as const,
        text: draft.text.trim(),
        page_path: draft.path,
        page_title: draft.title,
        ...(draft.target ? { anchor: draft.target.anchor } : {}),
        evidence,
      },
    };
    changed({ ...draft, failures: failures.data, submission });
    send.mutate(submission);
  }
  return (
    <section aria-label="New feedback">
      <div class="comment-meta">
        <strong>{browserName}</strong>
        <span>{draft.target ? "Pinned comment" : "On this page"}</span>
      </div>
      {draft.target?.anchor.selection && (
        <blockquote>{draft.target.anchor.selection.text}</blockquote>
      )}
      {send.error && <p role="alert">{safeFeedbackMessage(send.error)}</p>}
      <form
        onSubmit={(event) => {
          event.preventDefault();
          submit();
        }}
      >
        <fieldset disabled={send.isPending}>
          <label>
            <span class="sr-only">Feedback</span>
            <textarea
              autoFocus
              required
              maxLength={4000}
              placeholder="Leave feedback…"
              value={draft.text}
              onInput={(event) =>
                changed({ ...draft, text: event.currentTarget.value, submission: undefined })
              }
              onKeyDown={(event) => {
                if (
                  event.key === "Enter" &&
                  (event.metaKey || event.ctrlKey) &&
                  !event.isComposing
                ) {
                  event.preventDefault();
                  submit();
                }
              }}
            />
          </label>
          <EvidenceView evidence={draft.submission?.input.evidence ?? evidence} />
          <label class="activity-choice">
            <input
              type="checkbox"
              checked={draft.includeActivity}
              onChange={(event) =>
                changed({
                  ...draft,
                  includeActivity: event.currentTarget.checked,
                  submission: undefined,
                })
              }
            />
            Include activity
          </label>
          {draft.includeActivity && (
            <small>
              Review context before sharing. Labels and paths may contain sensitive text.
            </small>
          )}
          {draft.includeActivity && failures.isPending && <small>Loading request context…</small>}
          {draft.includeActivity && failures.error && (
            <p role="status">
              Request context unavailable.
              <button type="button" onClick={() => void failures.refetch()}>
                Retry
              </button>
            </p>
          )}
          <div class="composer-actions">
            <button type="button" class="text-button" onClick={discard}>
              <Trash2 size={14} />
              Discard
            </button>
            <button type="submit" class="primary" disabled={!ready}>
              <Send size={14} />
              {send.isPending ? "Sending…" : "Send feedback"}
            </button>
          </div>
        </fieldset>
      </form>
    </section>
  );
}
