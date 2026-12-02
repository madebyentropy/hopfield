# control database work

`Database` owns SQL, transaction-held authority, and process-local admission.
Callers own their request and worker deadlines. Waiting for admission, a
connection, or a PostgreSQL lock spends that same time; none grants permission
or extends a lease.

## current capacity

All serving work uses one `pgxpool`. `pool_max_conns` in the pooled URL limits
that pool, not the deployment or PgBouncer. Diagnostic connections are separate.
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

## operation boundaries

The table groups operations by their transaction and authority boundary, not
their HTTP endpoint. "Current" means a fresh permission and deadline check, not
a previously successful API lookup.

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
