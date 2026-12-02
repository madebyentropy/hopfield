# unreleased

## audit history

Audit pagination uses insertion bookmarks. Events that commit while a reader
pages through history can appear behind its bookmark; start a fresh service/time
query to include them. `--after` and API `next_cursor` keep their existing shape,
but no longer promise a gap-free incremental feed.

This intentional behavior change was approved by the repository owner to remove
team-wide audit ordering and per-event cursor rewrites. Existing records and
cursor values are preserved. Management changes and their audit records still
commit together, and reporting acknowledgements still require committed events
or verified duplicates.

Consumers using saved cursors as export checkpoints must change to fresh,
overlapping history queries with event-ID deduplication. Such queries are
best-effort during concurrent writes; a complete export requires writers to
settle before reading the selected history.

Run `tnld migrate` through schema 11 before starting the new control or standalone
binary. Schemas 9 and 10 can serve through this migration with their existing
runtime grants. The audit bookmark semantics change when migration 11 commits,
including for older serving processes. A failed DDL lock wait leaves migration 11
unapplied; resolve the long-running transaction and retry. From schema 9, the
preceding history-index migration may already have completed as schema 10.
