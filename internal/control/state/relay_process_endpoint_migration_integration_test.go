package state

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/madebyentropy/tnl/internal/naming"
)

func TestIntegrationRelayProcessEndpointMigrationPreservesServingPools(t *testing.T) {
	for _, version := range []int64{1, 13} {
		t.Run(fmt.Sprintf("from-v%d", version), func(t *testing.T) {
			_, direct, runtime, previous := publisherHistoryMigrationFixture(t, version)
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			if _, err := previous.Exec(ctx, `INSERT INTO control.relay_services
				(relay_service_id,region,relay_address,tls_server_name,created_at,updated_at)
				VALUES('old-relay','local','relay.example.test:443','relay.example.test',$1,$1)`, now); err != nil {
				t.Fatal(err)
			}
			if _, err := previous.Exec(ctx, `INSERT INTO control.relay_leases
				(relay_id,relay_service_id,relay_run_id,relay_lease_revision,protocol_version,internal_relay_address,
					connection_capacity,stream_capacity,registered_at,renewed_at,lease_expires_at,serving_until)
				VALUES('old-node','old-relay','old-run',1,1,'10.0.0.1:9445',8,32,$1,$1,$2,$2)`, now, now.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			connection, err := previous.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer connection.Release()
			// retain an old SELECT * statement: adding columns to relay_leases
			// would invalidate this prepared result even with compatible defaults.
			statement, err := connection.Conn().Prepare(ctx, "old_relay_read", `SELECT * FROM control.relay_leases WHERE relay_id=$1`)
			if err != nil {
				t.Fatal(err)
			}
			readOld := func(pool *pgxpool.Pool) {
				t.Helper()
				rows, err := pool.Query(ctx, `SELECT * FROM control.relay_leases WHERE relay_id=$1`, "old-node")
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				if len(rows.FieldDescriptions()) != len(statement.Fields) || !rows.Next() {
					t.Fatal("old relay result shape changed", rows.Err())
				}
			}
			before := publisherHistoryMigrationSnapshot(t, previous)
			if err := Migrate(ctx, direct); err != nil {
				t.Fatal(err)
			}
			rows, err := connection.Query(ctx, "old_relay_read", "old-node")
			if err != nil {
				t.Fatal("old prepared read stopped serving", err)
			}
			if !rows.Next() || len(rows.FieldDescriptions()) != len(statement.Fields) {
				t.Fatal("old prepared read lost its result shape")
			}
			rows.Close()
			connection.Release()
			if _, err := previous.Exec(ctx, `UPDATE control.relay_leases SET reported_streams=2 WHERE relay_id='old-node'`); err != nil {
				t.Fatal("old writer stopped serving", err)
			}
			readOld(previous)
			d, err := Open(ctx, runtime, testStorageKey, "", naming.ManagedURLModeGenerated)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			if publisherHistoryMigrationSnapshot(t, d.pool) != before {
				t.Fatal("migration changed saved publisher data or credentials")
			}
			registration := relayLifecycleRegistration("new-relay")
			registration.ConnectorTLSServerName = "node-1." + registration.TLSServerName
			registration.ConnectorAddress = registration.ConnectorTLSServerName + ":443"
			if _, err := d.RegisterRelay(ctx, registration, now, time.Minute); err != nil {
				t.Fatal("runtime role cannot register process endpoints", err)
			}
			var excess bool
			if err := d.pool.QueryRow(ctx, `SELECT has_schema_privilege(current_user,'control','CREATE')
				OR has_table_privilege(current_user,'control.relay_process_endpoints','DELETE')`).Scan(&excess); err != nil || excess {
				t.Fatal("endpoint migration granted excess runtime authority", err)
			}
			if err := d.Readiness(ctx); err != nil {
				t.Fatal(err)
			}
			reopened, err := pgxpool.NewWithConfig(ctx, previous.Config())
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			readOld(reopened)
		})
	}
}
