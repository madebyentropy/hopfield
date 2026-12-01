import { browserFeedbackSessionSchema } from "../browserapi/model.gen.ts";
import * as z from "zod/mini";
import { FeedbackError } from "./errors.ts";
const sessionSchema = z.object(browserFeedbackSessionSchema.shape);
const browserSessionSchema = z.object({
  signed_in: z.boolean(),
  display_name: browserFeedbackSessionSchema.shape.display_name,
});

export async function browserSession(document: Document, signal: AbortSignal) {
  const response = await document.defaultView?.fetch("/__tnl/team/session", {
    credentials: "same-origin",
    cache: "no-store",
    signal,
  });
  if (response?.status === 401) return { signed_in: false };
  if (!response?.ok) throw new FeedbackError("unavailable");
  const value = browserSessionSchema.safeParse(await response.json());
  if (!value.success || (value.data.signed_in && !value.data.display_name?.trim()))
    throw new FeedbackError("response_invalid");
  return value.data;
}

export async function feedbackSession(document: Document, signal: AbortSignal) {
  const response = await document.defaultView?.fetch("/__tnl/feedback/session", {
    credentials: "same-origin",
    cache: "no-store",
    signal,
  });
  if (response?.status === 401)
    return { signed_in: false, service_id: "", read_allowed: false, write_allowed: false };
  if (response?.status === 403) throw new FeedbackError("access_expired");
  if (!response?.ok) throw new FeedbackError("unavailable");
  const value = sessionSchema.safeParse(await response.json());
  if (!value.success) throw new FeedbackError("response_invalid");
  if (value.data.signed_in && (!value.data.identity_id || !value.data.display_name))
    throw new FeedbackError("response_invalid");
  return value.data;
}
