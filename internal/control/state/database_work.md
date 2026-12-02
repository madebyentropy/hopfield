# control database work

`Database` owns SQL, transaction-held authority, and process-local admission.
Callers own their request and worker deadlines. Waiting for admission, a
connection, or a PostgreSQL lock spends that same time; none grants permission
or extends a lease.

## current capacity

By default all serving work uses one `pgxpool`. `pool_max_conns` in the pooled URL
limits this process's total application pools, not the deployment or PgBouncer.
Diagnostic connections are separate.
Each running control, including an overlapping replacement, has its own limits.

Selected publication calls enter `publicationAdmission` before acquiring a
connection. By default it allows `max(1, pool_max_conns - 2)` active calls and
`max(64, 64 * pool_max_conns)` outstanding calls, including active work.
`PoolConfig.PublicationAdmission` can set those two bounds independently of
connection capacity. Both must be positive; active calls must fit within the
existing headroom and outstanding calls must include them.

Only one call per admission key runs at a time. Waiters for that key do not
occupy active slots. They still count toward the outstanding bound. A full
queue returns `ErrPublicationAdmissionFull` before SQL; queued cancellation
removes the call without canceling an active predecessor.

This is containment, not a connection reservation. Renewals share the selected
budget with reporting and startup. Watches, process leases, management changes,
and background workers still compete for the same physical pool. Separate
application limits also do not reserve PostgreSQL backends when every
connection uses one transaction pooler.

## experimental work reservations

`PoolConfig.WorkPools` opts into separate process-local limits for renewal,
reporting, and finalization. Each class specifies positive connection capacity
and an outstanding-call bound including active calls. General publication work
keeps `PublicationAdmission`. Full admission rejects before acquiring a
connection; cancellation and expiry spend the original request budget.

With `ReserveConnections`, physical application pools protect these classes:

| Class        | Work                                                                                                                                       |
| ------------ | ------------------------------------------------------------------------------------------------------------------------------------------ |
| Serving      | Service-run renewals, publisher watch authorization/comparison, visitor-policy refresh, ingress routing, ingress/relay renewals, readiness |
| Reporting    | Publisher and ingress audit reports                                                                                                        |
| Finalization | Service-run closure, publisher/grant revocation, ingress/relay drain                                                                       |
| General      | All remaining operations, including startup and maintenance                                                                                |

The three reservations are subtracted from the URL's total. At least one
connection remains for general work. URL minimum-open and minimum-idle counts
are distributed once, not multiplied. Passive metrics sum all application pools;
`WorkPoolStats` also exposes their individual fixed class names.

Omitting `ReserveConnections` while specifying the same work limits retains one
physical pool. This permits matched comparisons without changing reporting
writer concurrency or admission bounds. Omitting the entire configuration retains
the existing single pool and shared publication admission.

Daemon configuration exposes this option through
`experimental-database-work-pools=shared|reserved`, with explicit class limits
and publication admission. The default is `off`; no partition is selected as a
production default. Configuration inspection validates the same state-owned
limits without opening connections and redacts the database URL.
The load workload's trial layout uses two serving connections, two reporting
connections and one finalization connection; the general pool gets the remainder.
The reporting limit is two active writes in both `shared` and `reserved` modes.

These are application reservations, not PostgreSQL lock isolation or guaranteed
backend reservations. Conflicting authority edits still wait. A shared PgBouncer
can still delay these connections when other controls, overlapping deployments,
or other consumers occupy its backends. The disposable test verifies its shared
45-backend transaction pool, but that does not establish production topology or
safe fleet-wide limits. Diagnostic and DNS sockets are counted separately and
must be included in deployment sizing.

## operation boundaries

The table groups operations by their transaction and authority boundary, not
their HTTP endpoint. "Current" means a fresh permission and deadline check, not
a previously successful API lookup. Its admission column describes the default
shared budget; the experimental classes above replace that shared admission
for their selected operations.

| Work and source                                                               | Authority and protected state                                                                                                             | Current admission                        | Success means                                                                                          |
| ----------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------- | ------------------------------------------------------------------------------------------------------ |
| Enrollment creation, `deployment_publishers.go`                               | Current manager or management credential; shared team/project, exclusive selected deployment; captured service IDs and idempotency digest | Team/project/selector key                | Enrollment and management audit commit together, or the original usable enrollment is recovered        |
| Enrollment redemption, `deployment_publisher.go`                              | Exact enrollment secret and deadline, current captured bindings; enrollment member allowance and publisher key                            | Enrollment ID                            | One identity/member approval commits, or the verified original result is recovered                     |
| Run preparation, `service_run_preparation.go`                                 | Current publisher grant, service owner, service/run limits, certificate plan and endpoint                                                 | Service ID                               | A fixed run preparation commits; it is not serving readiness                                           |
| Run start, `service_runs.go`                                                  | Same publisher, preparation, run number and unexpired authority                                                                           | Run ID                                   | Current service run and assignments commit                                                             |
| Run heartbeat, `service_run_preparation.go`                                   | Current run credential, grant, serving deadline, readiness and assignments                                                                | Renewal/run ID                           | Required lease update and repairs commit; the response is not an asynchronous renewal promise          |
| Run closure, `service_run_preparation.go`                                     | Exact run and credential; run coordination, connection slots and audit                                                                    | Run ID, shared with publisher audit      | Closure and required audit commit; no later report can revive the run                                  |
| Publisher/grant revocation, `publisher_grants.go`, `deployment_publishers.go` | Current manager; exclusive team guard fences affected publication inventory before identity/grant locks                                   | Publisher ID                             | Revocation and affected closures commit together                                                       |
| Publisher observations, `connector_service_audit.go`                          | Exact run credential and number; owner, run coordination, captured connector audit bindings and observation times                         | Run ID, shared with closure              | Events commit, or stored IDs are verified against the same facts; ambiguous commit is an error         |
| Ingress observations, `service_audit.go`                                      | Current ingress lease, checked observation source and historical delivery time                                                            | No publication admission                 | The validated batch commits, with the same duplicate-fact checks                                       |
| Visitor policy and connector authorization                                    | Current visitor/publisher capability, service revisions, run/lease deadlines and endpoint facts                                           | No publication admission                 | Checked facts for that caller and resource; cached data alone grants nothing                           |
| Publisher watches, `connector_peer_watch.go` and API `PublisherWatch`         | Per-caller authorization; consistent run revisions and expiry                                                                             | No publication admission                 | Current comparison or authorized state; refresh failure cannot advance a bookmark                      |
| Ingress routing reads and `ingress_read_cache.go`                             | Current ingress lease, run deadlines, connected relay claims, policy and DNS revisions                                                    | No publication admission                 | A lease-bound routing result; unchanged checked inputs may be reused                                   |
| Ingress/relay lease work                                                      | Exact process identity, process run ID, current lease revision and credential                                                             | No publication admission                 | A durable lease or claim update, not merely a queued renewal                                           |
| Publisher-process and connector-owner leases                                  | Signed process/session identity and fixed expiry; current resource bindings                                                               | No publication admission                 | Durable owner/session state under its original authority deadline                                      |
| Certificate work, `service_certificates*.go`, `relay_certificates*.go`        | Current run/grant/plan or relay identity; claimed issuance and retry state                                                                | Worker limits, not publication admission | A durable claim, authorization or installed result; external CA/DNS work stays outside the transaction |
| Project, service, team, domain and login changes                              | Current owning authority; operation-specific parent/subject locks, unique constraints, revisions and idempotency                          | No publication admission                 | Mutation and required management audit commit atomically                                               |
| Retention and expiry, `internal/control/maintenance`                          | Server-owned cleanup under stored expiry and bounded batch selection                                                                      | Worker loops, not publication admission  | The reported batch commits; cancellation and cleanup errors remain visible                             |

## lock and publication costs

Take authority parents before selected resources and identity/grant locks.
Enrollment uses shared parents and an exclusive deployment. Authority changes
keep exclusive parents. Acquire audit ordering clocks and change cursors only
at final publication. Recheck authorization and fixed deadlines after waits.
Older writers can still take exclusive parents; readers join the same queue.

An insert is not its complete database cost. Audit foreign keys protect service
and identity parents. Each audit statement queues its inserted events together.
A private transaction marker schedules one deferred publication callback. The
flush removes that marker; later writes can schedule another flush, including
after `SET CONSTRAINTS ALL IMMEDIATE` or a rolled-back savepoint.

Publication acquires owner ordering locks, assigns cursors, and changes
watch/routing counters in the same transaction. Cursor reassignment still uses
an ordered `SET cursor=DEFAULT` for each event; batching the queue does not
change the identity column or its allocation order.
`FlushChangePublications` also runs pending constraints before the final
permission check. Cancellation must roll back unpublished state and its audit.

Publisher reports allow bounded late delivery after the run's historical
authority; they do not extend serving authority. Keep observation time, receipt
time, event identity, sender authority, and duplicate facts distinct.

`IngestServiceRunObservationReports` commits several publisher reports for one
saved owner in one transaction. It checks each sender, preserves each receipt
time and input-order result, and combines at most 256 events and 256 KiB of
encoded observations. Service owners come from saved state, not a caller's
grouping hint. Run locks use run-ID order; final cursor publication follows
report/event order. An invalid report, cancellation, expiry, or uncertain commit
returns no partial counts. The function does not retry or split a failed batch.
`PublisherObservationCommitError` distinguishes an attempted, possibly uncertain
commit from a pre-commit rejection and retains the original cause.

Each original request context participates in the combined attempt. One
cancellation aborts that atomic transaction; the caller may separately schedule
unaffected reports only after a known rollback. Delivery grace is checked again
after final publication waits, before commit. Experimental audit reporting
composes this operation through `control/reporting`; the default still writes
reports directly. Combined reports share one ordered insert and one privacy-key
read per service. The insert carries each event's original report receipt, not
one batch-wide write time. Fresh IDs count toward their first report; later
occurrences count as duplicates. Saved-ID fact checks remain shared and atomic.
Every report retains its exact service/run/number/token tuple. Identical tuples
share one authority read only inside that transaction; different tuples for the
same run are rejected, not authenticated by an earlier report. Distinct runs keep
the existing exclusive guards and row locks in sorted run-ID order. Their locks
are pipelined before their reads, so every read uses a fresh statement snapshot
after all lock waits. No authority result survives the transaction. Batched
query-duration windows include earlier commands in the pipeline; they do not
identify the exact instant a PostgreSQL statement starts.
`SendBatch` counts describe driver batches, not wire round trips; preparing a
statement or communicating through a transaction pooler can add exchanges.

`IngestIngressObservationReport` keeps receipt time separate from authorization
after a queue wait. The original ingress entrypoint supplies one instant for
both. Ingress flushes final publications before rechecking its fixed lease
deadline, rather than allowing a publication wait to extend that lease.

The default single publisher-report path also spends one original delivery
clock across admission, locks, and its known-duplicate retry. Fresh insertion
pipelines final publication instead of commit; fresh and duplicate attempts
check grace again before committing. Receipt and event times stay unchanged.
This adds a separate commit after the final check; it is not an asynchronous
acknowledgement or a longer grace period.

## deadlines and measurements

State operations use the supplied context and authorization clock. API clients,
HTTP handlers, and worker loops choose their own earlier budgets. For example,
`PublisherWatch` bounds its shared comparison pass to one second and its
authorization work to three seconds. Maintenance workers set an attempt deadline
inside their joined lifetime. A new queue must use the earlier applicable
deadline rather than starting a fresh timeout when work leaves the queue.

Measure admission wait separately from connection wait and connection holding
time. Client statement/exchange counts exclude trigger work. Keep failures,
cancellations, rejected work, unattempted stages, duplicate acknowledgements,
uncertain commits, and rollback failures in the results. Query-plan, lock and
pooler diagnostics must not retain credentials, query arguments, customer
identities, addresses, hostnames, URLs, or payloads.
