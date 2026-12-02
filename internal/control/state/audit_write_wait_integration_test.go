package state

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type auditWriteOwner struct {
	TeamID  pgtype.Text
	GuestID pgtype.Text
}

// holdAuditWrites installs an explicit test-only wait at audit persistence.
// the deferred trigger exercises final expiry checks and rollback after writes.
// its shared lock does not order reporters; only the fixture's exclusive gate
// blocks them. production audit inserts have neither this trigger nor a clock.
func holdAuditWrites(ctx context.Context, gate pgx.Tx, owner auditWriteOwner) (retErr error) {
	setup, err := pgx.ConnectConfig(ctx, gate.Conn().Config())
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, setup.Close(context.Background())) }()
	if _, err := setup.Exec(ctx, `
		CREATE OR REPLACE FUNCTION control.test_audit_write_wait() RETURNS trigger
		LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock_shared(hashtextextended(
				'tnl:test:audit-write:'||COALESCE(NEW.team_id,'guest/'||NEW.guest_id),0));
			RETURN NULL;
		END;
		$$;
		DROP TRIGGER IF EXISTS test_audit_write_wait ON control.service_audit_events;
		CREATE CONSTRAINT TRIGGER test_audit_write_wait
		AFTER INSERT ON control.service_audit_events
		DEFERRABLE INITIALLY DEFERRED
		FOR EACH ROW EXECUTE FUNCTION control.test_audit_write_wait();
	`); err != nil {
		return err
	}
	_, err = gate.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(
		'tnl:test:audit-write:'||COALESCE($1::text,'guest/'||$2::text),0))`, owner.TeamID, owner.GuestID)
	return err
}
