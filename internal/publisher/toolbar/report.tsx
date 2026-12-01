import { useMutation } from "@tanstack/react-query";
import { PixelIcon } from "./icon.tsx";
import { useViewSignal } from "./queries.ts";
import type { FeedbackAPI } from "./api.ts";
import type { ReportDraft } from "./drafts.ts";
import type { Thread } from "./model.ts";
import { FeedbackError, safeFeedbackMessage } from "./errors.ts";
import { Composer } from "./composer.tsx";

export function ReportForm({
  api,
  draft,
  changed,
  saved,
  pick,
  focusRequest,
}: {
  api: FeedbackAPI;
  draft: ReportDraft;
  changed: (draft: ReportDraft) => void;
  saved: (thread: Thread) => void;
  pick: (() => void) | undefined;
  focusRequest: number;
}) {
  const signal = useViewSignal();
  const send = useMutation({
    mutationFn: async () => {
      if (new TextEncoder().encode(draft.text.trim()).length > 4000)
        throw new FeedbackError("text_too_long");
      let submission = draft.submission;
      if (!submission) {
        // context is best effort; a slow trail must not prevent a comment.
        const failures =
          draft.failures ??
          (await api
            .evidence(AbortSignal.any([signal, AbortSignal.timeout(1500)]))
            .catch(() => []));
        signal.throwIfAborted();
        submission = {
          key: crypto.randomUUID(),
          input: {
            schema_version: 1,
            text: draft.text.trim(),
            page_path: draft.path,
            page_title: draft.title,
            ...(draft.target ? { anchor: draft.target.anchor } : {}),
            evidence: {
              schema_version: 1,
              ...(draft.target ? { element: draft.target.element } : {}),
              actions: draft.actions,
              failed_requests: failures,
            },
          },
        };
        changed({ ...draft, failures, submission });
      }
      return api.report(submission.input, submission.key, signal);
    },
    onSuccess: (thread) => {
      if (!signal.aborted) saved(thread);
    },
  });
  return (
    <>
      {draft.target?.anchor.selection && (
        <blockquote class="draft-quote">{draft.target.anchor.selection.text}</blockquote>
      )}
      <Composer
        label="Feedback"
        placeholder="Leave feedback…"
        text={draft.text}
        pending={send.isPending}
        error={send.error ? safeFeedbackMessage(send.error) : undefined}
        focusRequest={focusRequest}
        changed={(text) => {
          send.reset();
          changed({ ...draft, text, submission: undefined });
        }}
        send={() => send.mutate()}
      >
        {draft.target ? (
          <button
            type="button"
            class="text-button target-chip"
            aria-label="Remove selected element"
            title={draft.target.element.label || "Selected element"}
            disabled={send.isPending}
            onClick={() => {
              send.reset();
              changed({ ...draft, target: undefined, submission: undefined });
            }}
          >
            <span>{draft.target.element.label || "Selected element"}</span>
            <PixelIcon name="close" />
          </button>
        ) : pick ? (
          <button
            type="button"
            class="text-button pick-element"
            disabled={send.isPending}
            onClick={pick}
          >
            <PixelIcon name="pick" />
            Pick element
          </button>
        ) : null}
      </Composer>
    </>
  );
}
