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
