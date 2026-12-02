package state

import (
	"context"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/madebyentropy/tnl/internal/failure"
)

const publisherRevocationAttempts = 8

var errPublisherRevocationInventoryChanged = errors.New("publisher publication references changed during revocation")

// one admitted revocation gets at most eight complete attempts, using its
// original context and recorded mutation time. changed inventory rolls back and
// releases every lock and connection before waiting; cleanup failures never retry.
func retryPublisherRevocation(ctx context.Context, work func() error) error {
	for attempt := range publisherRevocationAttempts {
		err := work()
		if !failure.Only(err, errPublisherRevocationInventoryChanged) || attempt+1 == publisherRevocationAttempts {
			return err
		}
		pause := time.NewTimer(min(time.Duration(attempt+1)*5*time.Millisecond, 50*time.Millisecond))
		select {
		case <-ctx.Done():
			pause.Stop()
			return context.Cause(ctx)
		case <-pause.C:
		}
	}
	panic("unreachable publisher revocation attempt")
}

// first lock parents in the published team -> service -> publisher order.
// after taking the publisher's FOR UPDATE fence, compare a fresh fingerprint
// without acquiring another parent lock. grants and new runs reference that
// publisher; their foreign-key locks fence publication before the fresh read.
// changed inventory restarts the whole attempt, never upgrades a parent late.
func publisherRevocationParents(ctx context.Context, tx pgx.Tx, team, publisher, grant string, lockParents bool) (result [sha256.Size]byte, retErr error) {
	_, err := tx.Exec(ctx, `DECLARE publisher_revocation_parents NO SCROLL CURSOR FOR
	WITH referenced_services AS (
		SELECT service_id,closed_at IS NULL AS requires_writer FROM control.service_runs
			WHERE publisher_identity_id=$2 AND ($3='' OR publisher_grant_id=$3)
		UNION ALL
		SELECT service_id,false FROM control.publisher_grants
			WHERE publisher_identity_id=$2 AND kind='service' AND ($3='' OR id=$3)
		UNION ALL
		SELECT service.service_id,false FROM control.deployment_publisher_members member
			JOIN control.applied_project_services service ON service.deployment_id=member.deployment_id
			WHERE member.publisher_identity_id=$2 AND $3='' AND service.service_id IS NOT NULL
	)
	SELECT service.id,bool_or(parent_reference.requires_writer) FROM control.services service
	JOIN referenced_services parent_reference ON parent_reference.service_id=service.id
	WHERE service.team_id=$1 GROUP BY service.id ORDER BY service.id COLLATE "C"`, team, publisher, grant)
	if err != nil {
		return result, err
	}
	type parent struct {
		id        string
		exclusive bool
	}
	// the transaction-local cursor retains at most 256 parent records in Go,
	// without rescanning all historical references for each page. rollback owns
	// its cleanup on failure; close it before publication waits on success.
	fingerprint := sha256.New()
	for {
		rows, err := tx.Query(ctx, `FETCH FORWARD 256 FROM publisher_revocation_parents`)
		if err != nil {
			return result, err
		}
		parents, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (parent, error) {
			var result parent
			err := row.Scan(&result.id, &result.exclusive)
			return result, err
		})
		if err != nil {
			return result, err
		}
		for _, parent := range parents {
			mode := byte(0)
			if parent.exclusive {
				mode = 1
			}
			// postgresql text cannot contain NUL, so this terminator separates
			// each exact id and required lock mode without retaining the list.
			_, _ = fingerprint.Write([]byte(parent.id))
			_, _ = fingerprint.Write([]byte{0, mode})
			if lockParents {
				lock := `SELECT id FROM control.services WHERE id=$1 AND team_id=$2 FOR KEY SHARE`
				if parent.exclusive {
					lock = `SELECT id FROM control.services WHERE id=$1 AND team_id=$2 FOR UPDATE`
				}
				var id string
				if err := tx.QueryRow(ctx, lock, parent.id, team).Scan(&id); err != nil {
					return result, err
				}
			}
		}
		if len(parents) < 256 {
			break
		}
	}
	_, err = tx.Exec(ctx, `CLOSE publisher_revocation_parents`)
	if err != nil {
		return result, err
	}
	copy(result[:], fingerprint.Sum(nil))
	return result, nil
}
