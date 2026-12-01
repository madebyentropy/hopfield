import type { Summary } from "./model.ts";
import { relativeTime } from "./time.ts";

type Author = Summary["report"]["author"];

export function Avatar({ author }: { author: Author }) {
  const name = author?.display_name.trim() || "Reviewer";
  const words = name.split(/\s+/u);
  const initials = [words[0], ...(words.length > 1 ? [words.at(-1)] : [])]
    .map((word) => Array.from(word ?? "")[0] ?? "")
    .join("")
    .toLocaleUpperCase();
  let tone = 0;
  for (const character of author?.identity_id ?? name)
    tone = (tone * 31 + (character.codePointAt(0) ?? 0)) % 5;
  return (
    <span class="avatar" data-tone={tone} aria-hidden="true">
      {initials}
    </span>
  );
}

export function CommentMeta({ author, at }: { author: Author; at: string }) {
  return (
    <div class="comment-meta">
      <span>{author?.display_name || "Reviewer"}</span>
      <time dateTime={at} title={new Date(at).toLocaleString()}>
        {relativeTime(at)}
      </time>
    </div>
  );
}
