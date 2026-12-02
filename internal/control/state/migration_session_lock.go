package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const migrationSessionTryLockSQL = `SELECT pg_try_advisory_lock(hashtextextended('tnl:schema-migration',0))`

// a blocking advisory-lock SELECT would retain its statement snapshot while
// waiting, making another migrator's concurrent index build wait for it.
// finish each unsuccessful attempt before waiting outside PostgreSQL.
func acquireMigrationSessionLock(ctx context.Context, session *sql.Conn) error {
	tick := time.NewTicker(bootstrapRetryDelay)
	defer tick.Stop()
	for {
		var acquired bool
		if err := session.QueryRowContext(ctx, migrationSessionTryLockSQL).Scan(&acquired); err != nil {
			return err
		}
		if acquired {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// the caller reserves this direct session until migration and unlock finish.
// a session guard holds no transaction snapshot across concurrent index builds.
func releaseMigrationSessionLock(session *sql.Conn) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var released bool
	if err := session.QueryRowContext(ctx,
		`SELECT pg_advisory_unlock(hashtextextended('tnl:schema-migration',0))`).Scan(&released); err != nil {
		return fmt.Errorf("controlstate: migrate: release session lock: %w", err)
	}
	if !released {
		return errors.New("controlstate: migrate: session lock was not held")
	}
	return nil
}
