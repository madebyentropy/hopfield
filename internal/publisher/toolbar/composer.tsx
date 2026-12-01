import type { ComponentChildren } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";

export function Composer({
  label,
  placeholder,
  text,
  pending,
  error,
  changed,
  send,
  focusRequest = 0,
  children,
}: {
  label: string;
  placeholder: string;
  text: string;
  pending: boolean;
  error?: string | undefined;
  changed: (text: string) => void;
  send: () => void;
  focusRequest?: number;
  children?: ComponentChildren;
}) {
  const input = useRef<HTMLTextAreaElement>(null);
  const [engaged, setEngaged] = useState(false);
  const expanded = engaged || focusRequest > 0 || !!text || !!error;
  const ready = !!text.trim() && !pending;
  useEffect(() => {
    if (focusRequest) input.current?.focus({ preventScroll: true });
  }, [focusRequest]);
  return (
    <form
      class="composer"
      data-expanded={expanded}
      onFocus={() => setEngaged(true)}
      onSubmit={(event) => {
        event.preventDefault();
        if (ready) send();
      }}
    >
      {error && <p role="alert">{error}</p>}
      <textarea
        ref={input}
        data-autofocus={focusRequest > 0 || undefined}
        aria-label={label}
        placeholder={placeholder}
        rows={expanded ? 3 : 1}
        required
        maxLength={4000}
        value={text}
        disabled={pending}
        onInput={(event) => changed(event.currentTarget.value)}
        onKeyDown={(event) => {
          if (
            event.key === "Enter" &&
            (event.metaKey || event.ctrlKey) &&
            !event.isComposing &&
            ready
          ) {
            event.preventDefault();
            send();
          }
        }}
      />
      {expanded && (
        <div class="composer-actions">
          <div class="composer-tools">{children}</div>
          {!!text.trim() && (
            <button
              type="submit"
              class="primary"
              aria-label={`Send ${label.toLowerCase()}`}
              disabled={!ready}
            >
              {pending ? "Sending…" : error ? "Retry" : "Send"}
            </button>
          )}
        </div>
      )}
    </form>
  );
}
