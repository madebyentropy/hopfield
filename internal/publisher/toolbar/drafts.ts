import * as z from "zod/mini";
import {
  actionSchema,
  anchorSchema,
  elementSchema,
  failureSchema,
  reportInputSchema,
} from "./model.ts";

const reportDraftSchema = z.object({
  id: z.string(),
  path: z.string().check(z.maxLength(2048)),
  title: z.string().check(z.maxLength(256)),
  text: z.string().check(z.maxLength(4000)),
  target: z.optional(z.object({ anchor: anchorSchema, element: elementSchema })),
  actions: z.array(actionSchema).check(z.maxLength(20)),
  includeActivity: z.boolean(),
  failures: z.optional(z.array(failureSchema).check(z.maxLength(20))),
  submission: z.optional(z.object({ key: z.string(), input: reportInputSchema })),
});
const replySchema = z.object({ text: z.string().check(z.maxLength(4000)), key: z.string() });
const draftsSchema = z.object({
  version: z.literal(1),
  report: z.optional(reportDraftSchema),
  replies: z.record(z.string(), replySchema),
});
export type ReportDraft = z.output<typeof reportDraftSchema>;
export type ReplyDraft = z.output<typeof replySchema>;
export type Drafts = z.output<typeof draftsSchema>;
const prefix = "tnl-feedback-drafts:";
const accountKey = "tnl-feedback-draft-account";

// the account owner keeps an in-memory copy even when tab storage is unavailable.
export function loadDrafts(document: Document, account: string): Drafts {
  try {
    const storage = document.defaultView?.sessionStorage;
    if (storage?.getItem(accountKey) && storage.getItem(accountKey) !== account)
      clearDrafts(document);
    storage?.setItem(accountKey, account);
    const raw = storage?.getItem(prefix + account);
    if (raw && raw.length < 256_000) {
      const parsed = draftsSchema.safeParse(JSON.parse(raw));
      if (parsed.success) return parsed.data;
    }
  } catch {
    /* a blocked or obsolete storage entry must not break the editor */
  }
  return { version: 1, replies: {} };
}
export function saveDrafts(document: Document, account: string, drafts: Drafts): void {
  try {
    document.defaultView?.sessionStorage.setItem(prefix + account, JSON.stringify(drafts));
  } catch {
    /* the account owner still holds the only current copy */
  }
}
export function clearDrafts(document: Document): void {
  try {
    const storage = document.defaultView?.sessionStorage;
    if (storage)
      for (const key of Object.keys(storage)) if (key.startsWith(prefix)) storage.removeItem(key);
    storage?.removeItem(accountKey);
  } catch {
    /* in-memory drafts are cleared by the caller */
  }
}
