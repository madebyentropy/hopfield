package state

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/madebyentropy/tnl/pkg/protocol/tunnelv1"
)

// admission takes service -> run (when selected) -> credential -> pair. an
// exclusive saved-service parent also fences its run inventory for lifecycle work.
// separate statements keep identity -> grant -> key ordering independent of a
// query planner's join order. checks after waits still use the current clock.
func lockPublisherCredential(ctx context.Context, tx pgx.Tx, publisher, grant, key string) error {
	var found string
	if err := tx.QueryRow(ctx, `SELECT id FROM control.publisher_identities WHERE id=$1 FOR SHARE`, publisher).Scan(&found); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, `SELECT id FROM control.publisher_grants WHERE id=$1 AND publisher_identity_id=$2 FOR SHARE`, grant, publisher).Scan(&found); err != nil {
		return err
	}
	return tx.QueryRow(ctx, `SELECT id FROM control.publisher_identity_keys WHERE id=$1 AND publisher_identity_id=$2 FOR SHARE`, key, publisher).Scan(&found)
}

func lockRegisteredCredential(ctx context.Context, tx pgx.Tx, grant, key string) error {
	var publisher string
	if err := tx.QueryRow(ctx, `SELECT publisher_identity_id FROM control.publisher_grants WHERE id=$1`, grant).Scan(&publisher); err != nil {
		return err
	}
	if err := lockPublisherCredential(ctx, tx, publisher, grant, key); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT grant_id FROM control.deployment_management_services WHERE grant_id=$1 ORDER BY service,capability FOR SHARE`, grant)
	return err
}

// creating or recovering a preparation still requires the current key, even
// though an already started exact-service run can retain retired-key recovery.
func requireCurrentPublisherKey(ctx context.Context, tx pgx.Tx, publisher, key string) error {
	var current bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM control.publisher_identity_keys WHERE id=$1 AND publisher_identity_id=$2 AND retired_at IS NULL)`, key, publisher).Scan(&current); err != nil {
		return err
	}
	if !current {
		return ErrServiceAccess
	}
	return nil
}

func lockWorkloadAdmission(ctx context.Context, tx pgx.Tx, id string) error {
	var found string
	return tx.QueryRow(ctx, `SELECT id FROM control.workload_sessions WHERE id=$1 FOR SHARE`, id).Scan(&found)
}

// pair ownership is immutable, including on retirement. read only that key
// before locking its credential; the subsequent pair lock proves current state.
// negative retirement/cleanup never needs a live credential and keeps its own path.
func lockConnectorPairCredential(ctx context.Context, tx pgx.Tx, id string) error {
	var kind, subject, publisher, grant, key string
	if err := tx.QueryRow(ctx, `SELECT pair.subject_kind,pair.subject_id,run.publisher_identity_id,run.publisher_grant_id,run.publisher_key_id
		FROM control.connector_peer_pairs pair JOIN control.service_runs run ON run.id=pair.service_run_id
		WHERE pair.id=$1`, id).Scan(&kind, &subject, &publisher, &grant, &key); err != nil {
		return err
	}
	if err := lockPublisherCredential(ctx, tx, publisher, grant, key); err != nil {
		return err
	}
	switch kind {
	case tunnelv1.VisitorWorkloadSession:
		return lockWorkloadAdmission(ctx, tx, subject)
	case tunnelv1.VisitorRegisteredKey:
		grant, key, ok := strings.Cut(subject, ".")
		if !ok {
			return ErrServiceAccess
		}
		return lockRegisteredCredential(ctx, tx, grant, key)
	default:
		return nil
	}
}
