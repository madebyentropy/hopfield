package state

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

func TestOIDCSessionAuthorityRetainsOriginalDeadline(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	for _, shortest := range []string{"assertion", "intent", "authentication", "eligibility", "pre-refresh eligibility"} {
		t.Run(shortest, func(t *testing.T) {
			deadlines := map[string]time.Time{
				"assertion": now.Add(time.Hour), "intent": now.Add(time.Hour),
				"authentication": now.Add(time.Hour), "eligibility": now.Add(time.Hour),
				"pre-refresh eligibility": now.Add(time.Hour),
			}
			deadlines[shortest] = now.Add(time.Minute)
			authority := oidcSessionAuthority{expiresAt: deadlines["assertion"]}
			for _, name := range []string{"intent", "authentication", "eligibility", "pre-refresh eligibility"} {
				authority.bound(deadlines[name])
			}
			// absent optional facts and later extensions cannot slide the budget.
			authority.bound(time.Time{})
			authority.bound(now.Add(2 * time.Hour))
			if !authority.expiresAt.Equal(now.Add(time.Minute)) {
				t.Fatal("original deadline was extended", authority.expiresAt)
			}
		})
	}
}

type oidcPublicationDB struct {
	t                  *testing.T
	flushed, checked   bool
	proofValid         bool
	flushErr, proofErr error
}

func (d *oidcPublicationDB) Exec(_ context.Context, query string, _ ...any) (pgconn.CommandTag, error) {
	d.t.Helper()
	if !strings.Contains(query, "-- name: FlushChangePublications") {
		d.t.Fatal("unexpected OIDC publication statement", query)
	}
	d.flushed = true
	return pgconn.CommandTag{}, d.flushErr
}

func (d *oidcPublicationDB) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	d.t.Helper()
	if !d.flushed || !strings.Contains(query, "-- name: CompanySessionRefreshValid") {
		d.t.Fatal("company authority was not checked after publication", query)
	}
	d.checked = true
	return oidcPublicationRow{valid: d.proofValid, err: d.proofErr}
}

func (d *oidcPublicationDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	d.t.Fatal("unexpected OIDC publication rows")
	return nil, errors.New("unexpected OIDC publication rows")
}

type oidcPublicationRow struct {
	valid bool
	err   error
}

func (r oidcPublicationRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*dest[0].(*pgtype.Bool) = pgtype.Bool{Bool: r.valid, Valid: true}
	return nil
}

func TestOIDCSessionAuthorityChecksAfterPublication(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	independent := errors.New("independent publication failure")
	for _, check := range []struct {
		name               string
		company, valid     bool
		expires            time.Time
		flushErr, proofErr error
		want               error
		wantProof          bool
	}{
		{"personal", false, false, now.Add(time.Hour), nil, nil, nil, false},
		{"current company", true, true, now.Add(time.Hour), nil, nil, nil, true},
		{"deadline equality", true, true, now, nil, nil, ErrControlAuthentication, false},
		{"expired", true, true, now.Add(-time.Minute), nil, nil, ErrControlAuthentication, false},
		{"current proof denied", true, false, now.Add(time.Hour), nil, nil, ErrControlAuthentication, true},
		{"proof error", true, false, now.Add(time.Hour), nil, independent, independent, true},
		{"publication error", true, true, now.Add(time.Hour), independent, nil, independent, false},
	} {
		t.Run(check.name, func(t *testing.T) {
			db := &oidcPublicationDB{t: t, proofValid: check.valid, flushErr: check.flushErr, proofErr: check.proofErr}
			authority := oidcSessionAuthority{expiresAt: check.expires, company: check.company}
			err := authority.publish(t.Context(), controlstatedb.New(db), "identity", "session", newAuthorizationClock(now))
			if err != check.want || !db.flushed || db.checked != check.wantProof {
				t.Fatal("post-publication authority result", err, db.flushed, db.checked)
			}
		})
	}
}

func TestOIDCSessionAuthorityPreservesIndependentCleanupErrors(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	independent := errors.New("independent publication failure")
	cleanup := errors.New("independent rollback failure")
	for _, publicationErr := range []error{nil, errors.Join(context.Canceled, independent)} {
		tx := &rollbackTransaction{failure: cleanup, t: t}
		db := &oidcPublicationDB{t: t, flushErr: publicationErr}
		authority := oidcSessionAuthority{expiresAt: now}
		err := func() (retErr error) {
			defer rollback(t.Context(), tx, "OIDC publication", &retErr)()
			return authority.publish(t.Context(), controlstatedb.New(db), "identity", "session", newAuthorizationClock(now))
		}()
		operationErr := publicationErr
		if operationErr == nil {
			operationErr = ErrControlAuthentication
		}
		var failure *RollbackFailure
		if !tx.called || !errors.As(err, &failure) || failure.OperationErr != operationErr || !errors.Is(err, cleanup) {
			t.Fatal("operation/cleanup failure was lost", err)
		}
		if publicationErr != nil && (!errors.Is(err, context.Canceled) || !errors.Is(err, independent)) {
			t.Fatal("joined publication failure was reduced to cancellation", err)
		}
	}
}
