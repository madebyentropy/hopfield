package state

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/failure"
)

func TestIntegrationQueuedLogoutDoesNotExcludeSiblingService(t *testing.T) {
	for _, boundary := range []string{"credential", "exact run"} {
		for _, reader := range []string{"session", "token", "feedback"} {
			t.Run(boundary+"/"+reader, func(t *testing.T) {
				f := newServiceHTTPFixture(t)
				f.run = f.publish(t, f.service)
				sibling := f.local(t, "sibling", nil)
				run := f.publish(t, sibling)
				preview := f.preview(t, "logout-isolation", f.service)
				cookie := feedbackBrowserSecret(t, t.Context(), f, preview.ID, f.project.ActorID)
				secret := base64.RawURLEncoding.EncodeToString(cookie)
				digest, err := browserDigest(secret)
				if err != nil {
					t.Fatal(err)
				}
				d := f.database
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				gate, err := d.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackTestTransaction(t, gate)
				query, id := `SELECT token_digest FROM control.service_http_browser_sessions WHERE token_digest=$1 FOR UPDATE`, any(digest)
				if boundary == "exact run" {
					query, id = `SELECT id FROM control.service_runs WHERE id=$1 FOR SHARE`, f.run.RunID
				}
				if _, err := gate.Exec(ctx, query, id); err != nil {
					t.Fatal(err)
				}
				workers := newIntegrationWorkers(t, cancel)
				defer workers.stop()
				logout := make(chan error, 1)
				workers.Go(func() {
					_, err := d.ServiceBrowserSession(ctx, f.auth(), secret, true, time.Now())
					logout <- err
				})
				writer := waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), logout)
				late := make(chan error, 1)
				workers.Go(func() {
					var err error
					switch reader {
					case "session":
						_, err = d.ServiceBrowserSession(ctx, f.auth(), secret, false, time.Now())
					case "token":
						_, err = d.IssueVisitorToken(ctx, testVisitorIssuer, f.auth().Subject, BrowserSessionTokenSource{Secret: secret}, time.Now())
					case "feedback":
						_, err = d.AuthorizeReviewerFeedback(ctx, f.auth(), preview.ID, "read",
							FeedbackActor{Kind: "reviewer", SourceIP: "192.0.2.9", BrowserCookieSecret: cookie}, time.Now())
					}
					late <- err
				})
				waitForPostgresBlock(t, ctx, d, writer, late)
				call, stop := context.WithTimeout(ctx, 2*time.Second)
				err = d.AuthorizeConnectorPeerWatch(call, sibling.ID, run.RunID, run.RunNumber, run.Token, time.Now())
				stop()
				if err != nil {
					t.Error("queued logout excluded another service's watch", err)
				}
				if err := gate.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err := awaitIntegrationResult(t, ctx, logout); err != nil {
					t.Fatal(err)
				}
				if err := awaitIntegrationResult(t, ctx, late); !failure.Only(err, ErrVisitorSignIn) &&
					!failure.Only(err, ErrVisitorPermission) && !failure.Only(err, ErrFeedbackAccess) {
					t.Fatal("late session read bypassed queued logout", err)
				}
				for _, run := range []ServiceRunState{f.run, run} {
					if err := d.CloseServiceRun(ctx, run.ServiceID, run.RunID, run.Token, time.Now()); err != nil {
						t.Error(err)
					}
				}
				assertAssignmentTotals(t, d.pool, 0)
			})
		}
	}
}
