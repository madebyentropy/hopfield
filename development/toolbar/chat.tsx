import { useLayoutEffect, useRef, useState } from "preact/hooks";
import { Link, useNavigate } from "@tanstack/react-router";
import { useChats, type Chat } from "./chat-state.tsx";

export function Conversation({ chat }: { chat?: Chat }) {
  const { setDraft, sendMessage } = useChats();
  const navigate = useNavigate();
  const [newDraft, setNewDraft] = useState("");
  const draft = chat?.draft ?? newDraft;
  const input = useRef<HTMLTextAreaElement>(null);
  const scroll = useRef<HTMLDivElement>(null);
  const messages = useRef<HTMLElement>(null);
  const previousCount = useRef(chat?.messages.length ?? 0);

  useLayoutEffect(() => {
    const count = chat?.messages.length ?? 0;
    if (count > previousCount.current && scroll.current && messages.current) {
      const sent = messages.current.querySelectorAll<HTMLElement>(".user-message");
      const last = sent[sent.length - 1];
      if (last) scroll.current.scrollTop = last.offsetTop - messages.current.offsetTop;
    }
    previousCount.current = count;
  }, [chat?.messages.length]);

  return (
    <>
      <div class="conversation-scroll" id="conversation-scroll" ref={scroll}>
        <section class="messages" id="messages" role="log" aria-label="Messages" ref={messages}>
          {chat?.messages.map((message, index) => (
            <article
              key={index}
              id={`message-${chat.id}-${index}`}
              class={`message ${message.role}-message`}
              aria-label={message.role === "user" ? "Your message" : "Assistant response"}
              // only trusted local fixtures supply assistant HTML; JSX escapes user messages.
              {...(message.role === "assistant"
                ? { dangerouslySetInnerHTML: { __html: message.content } }
                : {})}
            >
              {message.role === "user" ? message.content : undefined}
            </article>
          ))}
        </section>
        <div class="empty-chat" id="empty-chat" hidden={!!chat?.messages.length}>
          <h2>What can I help with?</h2>
          <p>Start a conversation.</p>
        </div>
      </div>
      <footer class="composer-area">
        <form
          class="composer"
          id="chat-form"
          onSubmit={(event) => {
            event.preventDefault();
            const id = sendMessage(chat?.id, draft);
            if (!id) return;
            if (!chat) void navigate({ to: "/chat/$chatId", params: { chatId: id } });
            input.current?.focus();
          }}
        >
          <label class="sr-only" for="chat-input">
            Message
          </label>
          <textarea
            id="chat-input"
            placeholder="Ask anything…"
            rows={1}
            maxLength={8000}
            value={draft}
            ref={input}
            onInput={(event) => {
              const value = event.currentTarget.value;
              if (chat) setDraft(chat.id, value);
              else setNewDraft(value);
            }}
            onKeyDown={(event) => {
              if (
                event.key !== "Enter" ||
                event.shiftKey ||
                event.isComposing ||
                matchMedia("(max-width: 700px)").matches
              )
                return;
              event.preventDefault();
              event.currentTarget.form?.requestSubmit();
            }}
          />
          <div class="composer-tools">
            <span>Assistant</span>
            <button
              class="send-button"
              id="chat-send"
              type="submit"
              aria-label="Send message"
              disabled={!draft.trim()}
            >
              <svg viewBox="0 0 24 24" aria-hidden="true">
                <path d="m6 11 6-6 6 6M12 5v14" />
              </svg>
            </button>
          </div>
        </form>
        <p class="demo-note">
          A <code>tnl</code> demo with simulated replies.
        </p>
      </footer>
    </>
  );
}

export function SavedConversation({ id }: { id: string }) {
  const { chats } = useChats();
  const chat = chats.find((item) => item.id === id);
  return chat ? <Conversation key={chat.id} chat={chat} /> : <MissingConversation />;
}

export function MissingConversation() {
  return (
    <div class="conversation-scroll">
      <div class="empty-chat">
        <h2>This conversation isn't available.</h2>
        <p>Demo conversations created here last until you reload.</p>
        <Link to="/new">Start a new chat</Link>
      </div>
    </div>
  );
}
