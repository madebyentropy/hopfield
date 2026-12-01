package state

import (
	"context"
	"errors"
	"time"

	"github.com/madebyentropy/tnl/internal/client/state/clientstatedb"
)

// ClaimTelemetryActivity persists an attempt before any network work. failures
// do not retry today, and clock rollback cannot reopen an already claimed day.
func (d *Database) ClaimTelemetryActivity(ctx context.Context, kind string, ci bool, now time.Time, epoch int64) (bool, error) {
	if kind != "hosted" && kind != "self_hosted" || epoch < 0 {
		return false, errors.New("invalid activity claim")
	}
	var category int64
	if ci {
		category = 1
	}
	n, err := d.queries.ClaimTelemetryActivity(ctx, clientstatedb.ClaimTelemetryActivityParams{
		ServerKind: kind, Ci: category, Day: now.UTC().Format(time.DateOnly), Epoch: epoch,
	})
	return n == 1, err
}

// ShowTelemetryNotice commits the once-only marker only after the notice is
// written. another process cannot skip an uncommitted or failed disclosure.
func (d *Database) ShowTelemetryNotice(ctx context.Context, mode string, show func() error) error {
	if mode != "minimal" && mode != "usage" {
		return errors.New("invalid reporting notice")
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	n, err := clientstatedb.New(tx).ClaimTelemetryNotice(ctx, clientstatedb.ClaimTelemetryNoticeParams{Mode: mode, Version: 1})
	if err != nil {
		return err
	}
	if n == 1 {
		if err := show(); err != nil {
			return err
		}
	}
	return tx.Commit()
}
