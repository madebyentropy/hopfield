// generated from contracts/publisher/browser/v1/openapi.yaml with @hey-api/openapi-ts; do not edit.

import * as z from "zod/mini";

export const serviceIdSchema = z.string().check(z.regex(/^svc_[A-Za-z0-9]{22}$/));

export const serviceRunIdSchema = z.string().check(z.regex(/^srun_[A-Za-z0-9]{22}$/));

export const resourceIdSchema = z
  .string()
  .check(z.minLength(1), z.maxLength(256), z.regex(/^\S(?:.*\S)?$/));

/**
 * Review data format version; writers currently emit 1. Separate from revisions and service run numbers.
 */
export const reviewSchemaVersionSchema = z.int().check(z.gte(1));

export const feedbackThreadStateSchema = z.enum(["open", "resolved"]);

export const feedbackEventTypeSchema = z.enum([
  "thread.created",
  "reply",
  "update",
  "thread.resolved",
  "thread.reopened",
]);

export const feedbackScopeSchema = z.strictObject({
  preview_id: resourceIdSchema,
  service_id: serviceIdSchema,
  service_run_id: serviceRunIdSchema,
  run_number: z.string().check(z.regex(/^[0-9]+$/)),
  page_path: z.string().check(z.minLength(1), z.maxLength(2048), z.regex(/^\//)),
  page_title: z.optional(z.string().check(z.maxLength(256))),
  service: z.string().check(z.minLength(1), z.maxLength(32)),
});

export const feedbackAuthorSchema = z.strictObject({
  identity_id: z.optional(resourceIdSchema),
  display_name: z.string().check(z.minLength(1), z.maxLength(256)),
  verified: z.boolean(),
});

export const feedbackReportSchema = z.strictObject({
  text: z.string().check(z.minLength(1), z.maxLength(4000)),
  author: z.optional(feedbackAuthorSchema),
  created_at: z.iso.datetime(),
});

export const feedbackSelectorsSchema = z
  .array(z.string().check(z.minLength(1), z.maxLength(512)))
  .check(z.minLength(1), z.maxLength(6));

export const feedbackTextBoundarySchema = z.strictObject({
  selectors: feedbackSelectorsSchema,
  text_node: z.int().check(z.gte(0), z.lte(65535)),
  offset: z.int().check(z.gte(0), z.lte(1048576)),
});

export const feedbackAnchorSchema = z.strictObject({
  schema_version: reviewSchemaVersionSchema,
  selectors: feedbackSelectorsSchema,
  x: z.number().check(z.gte(0), z.lte(1)),
  y: z.number().check(z.gte(0), z.lte(1)),
  selection: z.optional(
    z.strictObject({
      start: feedbackTextBoundarySchema,
      end: feedbackTextBoundarySchema,
      text: z.string().check(z.minLength(1), z.maxLength(2000)),
    }),
  ),
});

export const feedbackElementSchema = z.strictObject({
  role: z.optional(z.string().check(z.maxLength(128))),
  label: z.optional(z.string().check(z.maxLength(256))),
  test_id: z.optional(z.string().check(z.maxLength(128))),
  html: z.optional(z.string().check(z.maxLength(4096))),
});

export const feedbackEvidenceSchema = z.strictObject({
  schema_version: reviewSchemaVersionSchema,
  element: z.optional(feedbackElementSchema),
  actions: z
    .array(
      z.strictObject({
        type: z.enum(["navigation", "click", "submit"]),
        path: z.optional(z.string().check(z.maxLength(2048))),
        label: z.optional(z.string().check(z.maxLength(256))),
        test_id: z.optional(z.string().check(z.maxLength(128))),
      }),
    )
    .check(z.maxLength(20)),
  failed_requests: z
    .array(
      z.strictObject({
        method: z.string().check(z.minLength(1), z.maxLength(12)),
        path: z.string().check(z.minLength(1), z.maxLength(2048), z.regex(/^\//)),
        status: z.int().check(z.gte(0), z.lte(599)),
        duration_ms: z.int().check(z.gte(0), z.lte(600000)),
      }),
    )
    .check(z.maxLength(20)),
});

export const sourceFileStateSchema = z.strictObject({
  path: z.string().check(z.minLength(1), z.maxLength(512)),
  status: z.enum(["added", "modified", "deleted"]),
  blob_id: z.optional(z.string().check(z.regex(/^(?:[0-9a-f]{40}|[0-9a-f]{64})$/))),
  mode: z.optional(z.string().check(z.regex(/^100(?:644|755)$/))),
});

/**
 * Git identifiers captured for one project directory. Compare HEAD, project_path, and changed_files only when both captures are complete. Branch names, staging, and ignored files do not affect matching. File contents and absolute paths are not stored; truncated or unsupported captures are incomplete.
 */
export const sourceStateSchema = z.strictObject({
  schema_version: reviewSchemaVersionSchema,
  head_commit: z.string().check(z.regex(/^(?:[0-9a-f]{40}|[0-9a-f]{64})?$/)),
  project_path: z.string().check(z.maxLength(512)),
  branch: z.string().check(z.maxLength(128)),
  changed_files: z.array(sourceFileStateSchema).check(z.maxLength(64)),
  complete: z.boolean(),
});

export const feedbackThreadSchema = z.strictObject({
  message_count: z.string().check(z.regex(/^[0-9]+$/)),
  latest_event_cursor: z.string().check(z.regex(/^[0-9]+$/)),
  schema_version: reviewSchemaVersionSchema,
  id: resourceIdSchema,
  state: feedbackThreadStateSchema,
  scope: feedbackScopeSchema,
  report: feedbackReportSchema,
  anchor: z.optional(feedbackAnchorSchema),
  evidence: feedbackEvidenceSchema,
  source_at_report: sourceStateSchema,
});

export const feedbackThreadSummarySchema = z.strictObject({
  message_count: z.string().check(z.regex(/^[0-9]+$/)),
  latest_event_cursor: z.string().check(z.regex(/^[0-9]+$/)),
  schema_version: reviewSchemaVersionSchema,
  id: resourceIdSchema,
  state: feedbackThreadStateSchema,
  scope: feedbackScopeSchema,
  report: feedbackReportSchema,
  anchor: z.optional(feedbackAnchorSchema),
});

export const feedbackThreadPageSchema = z.strictObject({
  schema_version: reviewSchemaVersionSchema,
  threads: z.array(feedbackThreadSummarySchema).check(z.maxLength(100)),
  next_cursor: z.optional(resourceIdSchema),
  event_cursor: z.string().check(z.regex(/^[0-9]+$/)),
});

export const feedbackEventSchema = z.strictObject({
  schema_version: reviewSchemaVersionSchema,
  cursor: z.string().check(z.regex(/^[0-9]+$/)),
  feedback_id: resourceIdSchema,
  type: feedbackEventTypeSchema,
  actor: z.enum(["implementer", "reviewer"]),
  author: z.optional(feedbackAuthorSchema),
  at: z.iso.datetime(),
  text: z.optional(z.string().check(z.minLength(1), z.maxLength(4000))),
  evidence: z.optional(feedbackEvidenceSchema),
  source_state: z.optional(sourceStateSchema),
});

export const feedbackEventPageSchema = z.strictObject({
  schema_version: reviewSchemaVersionSchema,
  events: z.array(feedbackEventSchema).check(z.maxLength(25)),
  next_cursor: z.optional(z.string().check(z.regex(/^[0-9]+$/))),
  event_cursor: z.string().check(z.regex(/^[0-9]+$/)),
});

export const browserFeedbackSessionSchema = z.strictObject({
  signed_in: z.boolean(),
  service_id: serviceIdSchema,
  identity_id: z.optional(z.string().check(z.minLength(1), z.maxLength(256))),
  display_name: z.optional(z.string().check(z.maxLength(256))),
  read_allowed: z.boolean(),
  write_allowed: z.boolean(),
});

export const browserAccessStatusSchema = z.strictObject({
  schema_version: reviewSchemaVersionSchema,
  allowed: z.boolean(),
  preview_id: resourceIdSchema,
  service_id: serviceIdSchema,
  service_run_id: serviceRunIdSchema,
  run_number: z.string().check(z.regex(/^[0-9]+$/)),
  access_method: z.optional(z.enum(["anonymous", "share", "team", "visitor"])),
  expires_at: z.optional(z.iso.datetime()),
  reason: z.optional(z.enum(["TNL_VISITOR_ACCESS_DENIED"])),
});

/**
 * Submit feedback with a current signed-in browser session and preview permission. Control derives the verified author; a share or visitor token alone cannot author feedback.
 */
export const browserFeedbackReportRequestSchema = z.strictObject({
  schema_version: reviewSchemaVersionSchema,
  text: z.string().check(z.minLength(1), z.maxLength(4000)),
  page_path: z.string().check(z.minLength(1), z.maxLength(2048), z.regex(/^\//)),
  page_title: z.optional(z.string().check(z.maxLength(256))),
  anchor: z.optional(feedbackAnchorSchema),
  evidence: feedbackEvidenceSchema,
});

export const browserFeedbackEventRequestSchema = z.strictObject({
  schema_version: reviewSchemaVersionSchema,
  type: z.enum(["reply", "thread.resolved", "thread.reopened"]),
  text: z.optional(z.string().check(z.minLength(1), z.maxLength(4000))),
});

export const browserFailedRequestSchema = z.strictObject({
  method: z.string().check(z.minLength(1), z.maxLength(12)),
  path: z.string().check(z.minLength(1), z.maxLength(2048), z.regex(/^\//)),
  status: z.int().check(z.gte(0), z.lte(599)),
  duration_ms: z.int().check(z.gte(0), z.lte(600000)),
});

export const browserFeedbackEvidenceSchema = z.strictObject({
  schema_version: reviewSchemaVersionSchema,
  failed_requests: z.array(browserFailedRequestSchema).check(z.maxLength(20)),
});

export const feedbackIdSchema = resourceIdSchema;

/**
 * Reuse for retries of one mutation; at most 128 bytes
 */
export const idempotencyKeySchema = z.string().check(z.minLength(1), z.maxLength(128));
