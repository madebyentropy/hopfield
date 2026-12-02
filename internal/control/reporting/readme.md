# control reporting

`Queue` bounds observation work before it borrows a database connection.
Public publisher reports, private ingress reports, and standalone's ingress
adapter use the same queue. Callers wait for a committed result; admission does
not acknowledge a report.

```text
publisher / ingress       reporting queue          control state
        |-- report ------------>|                       |
        |                       | reserve memory        |
        |                       | resolve saved owner   |
        |                       | collect without SQL   |
        |                       |-- bounded write ----->|
        |                       |<-- commit/result -----|
        |<-- acknowledgement ---|                       |
```

State resolves immutable saved ownership. A 128-entry grouping cache reuses
single-service ownership; it reserves 64 KiB within the process byte budget.
Multi-service ingress reports resolve their full owner set. Cold misses add a
read; the cache does not authenticate a sender. Every write checks the original
run credential or ingress lease again.

## bounds

The experimental daemon configuration uses `TrialConfig`:

| Resource             | Process limit                                              | Exhaustion                                           |
| -------------------- | ---------------------------------------------------------- | ---------------------------------------------------- |
| Admission bytes      | 16 MiB, including the grouping cache                       | Reject before another owner lookup                   |
| Outstanding events   | 8,192                                                      | Reject before another owner lookup                   |
| Outstanding requests | 512                                                        | Reject before another owner lookup                   |
| One saved owner      | Half each process admission limit                          | Reject that request without consuming another writer |
| Writers              | Two across both report sources                             | Wait without a database connection                   |
| One owner            | One active flush                                           | Let unrelated owners proceed                         |
| Publisher flush      | 16 reports, 256 total events, 256 KiB encoded observations | Flush the bounded group                              |
| Oldest queued report | 100 ms before a writer may take it                         | Flush when a writer and its owners are available     |

An earlier request deadline shortens collection to half the remaining request
budget at queue insertion. Writer availability can still cause a deadline failure.

Outstanding includes ownership resolution, pending reports, and active writes.
An ingress report can span several owners and reserves its entire charge against
each; the process total counts it once. A full queue returns `ErrFull`.

Byte admission charges each request for twice its encoded observations,
4 KiB per slot in its decoded event slice, and 16 KiB of request and writer
scratch. The charge remains held during SQL and rollback. This is a conservative
reservation model, not an RSS measurement. Decode/body limits still apply at the
API boundary; event slices with more than twice the wire event limit are rejected.

Publisher reports for one owner combine in arrival order. Ingress reports retain
their existing single-report transaction. They share writer and owner limits,
but are not merged with publisher reports. A busy owner does not block selection
of an unrelated eligible owner.

## cancellation and shutdown

Receipt time stays separate from write-attempt authorization time. Every
publisher request context participates in the combined state operation. Ingress
uses its original request context and receipt time with the current write clock.
No queue or cache extends request, credential, delivery-grace, or lease deadlines.

A canceled pending request leaves the queue. A canceled active request waits for
its writer and independent cleanup result. A known rejection or successful
rollback permits one split into individual publisher reports. Unknown database
errors, typed uncertain commits, rollback failures, and cancellation joined with
an independent failure are not retried.

The daemon starts `Run` before exposing the API. `Close` stops admission and
flushes accepted work, then cancels it at the drain deadline. `Run` joins all
writers and ownership lookups before returning. Independent failures during
drain remain in the shutdown result and keep their memory reservation until the
join completes.

The metrics source reads only counters and bounded in-memory state. It does not
query PostgreSQL or expose owner keys, service/run IDs, addresses, hostnames,
URLs, event bodies, or application success.
