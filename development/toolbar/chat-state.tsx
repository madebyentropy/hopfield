import { createContext, type ComponentChildren } from "preact";
import { useContext, useState } from "preact/hooks";
import { conversations } from "./conversations.ts";

type Message = { role: "user" | "assistant"; content: string };
export type Chat = {
  id: string;
  title: string;
  messages: Message[];
  draft: string;
  followup: string;
};
type ChatState = {
  chats: Chat[];
  setDraft: (id: string, text: string) => void;
  sendMessage: (id: string | undefined, text: string) => string | undefined;
};
const ChatContext = createContext<ChatState | undefined>(undefined);
const genericReply = `<p>Let's break that down into a small, concrete example. What have you tried
  so far, and what result are you looking for?</p>`;

function initialChats(): Chat[] {
  return conversations.map(({ id, title, question, answer, turns = [], followup }) => ({
    id,
    title,
    messages: [{ question, answer }, ...turns].flatMap<Message>((turn) => [
      { role: "user", content: turn.question },
      { role: "assistant", content: turn.answer },
    ]),
    draft: "",
    followup,
  }));
}

export function ChatProvider({ children }: { children: ComponentChildren }) {
  const [chats, setChats] = useState(initialChats);

  function setDraft(id: string, text: string): void {
    setChats((previous) =>
      previous.map((chat) => (chat.id === id ? { ...chat, draft: text } : chat)),
    );
  }

  function sendMessage(id: string | undefined, input: string): string | undefined {
    const text = input.trim();
    if (!text) return undefined;
    const existing = chats.find((chat) => chat.id === id);
    const chat: Chat = existing ?? {
      id: `local-${crypto.randomUUID()}`,
      title: text.replace(/\s+/g, " ").slice(0, 48),
      messages: [],
      draft: "",
      followup: genericReply,
    };
    const sent: Chat = {
      ...chat,
      draft: "",
      messages: [
        ...chat.messages,
        { role: "user", content: text },
        { role: "assistant", content: chat.followup },
      ],
    };
    setChats((previous) =>
      existing ? previous.map((item) => (item.id === id ? sent : item)) : [sent, ...previous],
    );
    return sent.id;
  }

  return (
    <ChatContext.Provider value={{ chats, setDraft, sendMessage }}>{children}</ChatContext.Provider>
  );
}

export function useChats(): ChatState {
  const state = useContext(ChatContext);
  if (!state) throw new Error("missing demo chat state");
  return state;
}
