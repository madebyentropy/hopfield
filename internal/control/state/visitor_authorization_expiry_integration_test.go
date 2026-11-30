package state

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
)

type visitorDecisionWaitKey struct{}

type visitorDecisionWaitTracer struct {
	*connectionTracer
	boundary string
	reached  chan struct{}
	release  chan struct{}
	once     sync.Once
}

func (r *visitorDecisionWaitTracer) TraceAcquireStart(ctx context.Context, pool *pgxpool.Pool, data pgxpool.TraceAcquireStartData) context.Context {
	ctx = r.connectionTracer.TraceAcquireStart(ctx, pool, data)
	if r.boundary == "pool" && ctx.Value(visitorDecisionWaitKey{}) != nil {
		r.once.Do(func() { close(r.reached) })
	}
	return ctx
}

func (r *visitorDecisionWaitTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = r.connectionTracer.TraceQueryStart(ctx, conn, data)
	if r.boundary == "publication" && ctx.Value(visitorDecisionWaitKey{}) != nil &&
		strings.Contains(data.SQL, "SET CONSTRAINTS ALL IMMEDIATE") {
		return context.WithValue(ctx, visitorDecisionWaitKey{}, "publication")
	}
	return ctx
}

func (r *visitorDecisionWaitTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	r.connectionTracer.TraceQueryEnd(ctx, conn, data)
	if ctx.Value(visitorDecisionWaitKey{}) == "publication" && data.Err == nil {
		r.once.Do(func() {
			close(r.reached)
			select {
			case <-r.release:
			case <-ctx.Done():
			}
		})
	}
}

func TestIntegrationVisitorDecisionsIncludeAllWaitsInExpiry(t *testing.T) {
	for _, operation := range []string{"browser handoff", "share", "logout", "certificate", "status"} {
		boundaries := []string{"pool", "owner", "service", "credential", "publication"}
		if operation != "status" {
			boundaries = append(boundaries, "exact run")
		}
		for _, boundary := range boundaries {
			t.Run(operation+"/"+boundary, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				var d *Database
				var service ServiceRecord
				var run ServiceRunState
				var request func(context.Context, *Database, time.Time) error
				var credentialSQL string
				var credentialID any
				var check func()
				switch operation {
				case "browser handoff", "share", "logout":
					f := newServiceHTTPFixture(t)
					f.run = f.publish(t, f.service)
					d, service, run = f.database, f.service, f.run
					switch operation {
					case "share":
						preview := f.preview(t, "expiry", f.service)
						secret := bytes.Repeat([]byte{19}, 32)
						share := f.share(t, preview.ID, "expiry", secret, f.service)
						credentialSQL, credentialID = `SELECT share_id FROM control.share_services WHERE share_id=$1 FOR UPDATE`, share.ID
						request = func(ctx context.Context, control *Database, at time.Time) error {
							_, err := control.RedeemShare(ctx, f.auth(), share.ID, secret, nil, at)
							return err
						}
						check = func() {
							var count int
							if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM control.share_cookies WHERE share_id=$1`, share.ID).Scan(&count); err != nil || count != 0 {
								t.Error("expired share decision committed a cookie", count, err)
							}
						}
					case "browser handoff":
						handoff, _ := f.browser(t, "", f.project.ActorID)
						digest, err := browserDigest(handoff.Token)
						if err != nil {
							t.Fatal(err)
						}
						credentialSQL, credentialID = `SELECT token_digest FROM control.service_http_browser_handoffs WHERE token_digest=$1 FOR UPDATE`, digest
						request = func(ctx context.Context, control *Database, at time.Time) error {
							_, err := control.RedeemServiceBrowserHandoff(ctx, f.auth(), handoff.Token, at)
							return err
						}
						check = func() {
							var consumed bool
							if err := d.pool.QueryRow(ctx, `SELECT consumed_at IS NOT NULL FROM control.service_http_browser_handoffs WHERE token_digest=$1`, digest).Scan(&consumed); err != nil || consumed {
								t.Error("expired handoff decision consumed its ticket", consumed, err)
							}
						}
					case "logout":
						preview := f.preview(t, "expiry", f.service)
						cookie := feedbackBrowserSecret(t, ctx, f, preview.ID, f.project.ActorID)
						secret := base64.RawURLEncoding.EncodeToString(cookie)
						digest, err := browserDigest(secret)
						if err != nil {
							t.Fatal(err)
						}
						credentialSQL, credentialID = `SELECT token_digest FROM control.service_http_browser_sessions WHERE token_digest=$1 FOR UPDATE`, digest
						request = func(ctx context.Context, control *Database, at time.Time) error {
							_, err := control.ServiceBrowserSession(ctx, f.auth(), secret, true, at)
							return err
						}
						check = func() {
							var revoked bool
							if err := d.pool.QueryRow(ctx, `SELECT revoked_at IS NOT NULL FROM control.service_http_browser_sessions WHERE token_digest=$1`, digest).Scan(&revoked); err != nil || revoked {
								t.Error("expired run committed a browser revocation", revoked, err)
							}
						}
					}
				default:
					f := newNativeServiceAdmissionFixture(t)
					d, service, run = f.database, f.service, f.run
					certificate := newServiceAdmissionCertificate(t, f)
					ingress := registerNativeServiceAdmissionIngress(t, ctx, f, "expiry")
					source := netip.MustParseAddr("192.0.2.30")
					visitor := mustOpaqueID(t, opaqueid.VisitorConnectionPrefix)
					admission, err := d.AdmitPublicServiceVisitor(ctx, ingress.IngressLeaseIdentity, PrimaryIngressPoolID,
						visitor, service.Endpoint.Port, source, time.Now())
					if err != nil {
						t.Fatal(err)
					}
					before := admission.ExpiresAt
					if operation == "status" {
						validity, err := d.AuthorizeServiceClientCertificate(ctx, service.ID, run.RunID, run.Token,
							visitor, run.RunNumber, source, service.Endpoint.Port, certificate, time.Now())
						if err != nil || !validity.Allowed {
							t.Fatal("status fixture lacks an authenticated visitor", err)
						}
						before = validity.ValidUntil
					}
					credentialSQL, credentialID = `SELECT visitor_connection_id FROM control.public_service_visitors WHERE visitor_connection_id=$1 FOR UPDATE`, visitor
					request = func(ctx context.Context, control *Database, at time.Time) error {
						if operation == "certificate" {
							_, err := control.AuthorizeServiceClientCertificate(ctx, service.ID, run.RunID, run.Token,
								visitor, run.RunNumber, source, service.Endpoint.Port, certificate, at)
							return err
						}
						status, err := control.PublicServiceVisitorStatus(ctx, ingress.IngressLeaseIdentity, visitor, source, at)
						if err == nil && status.State == PublicServiceVisitorDenied {
							return ErrServiceAccess
						}
						return err
					}
					check = func() {
						var after time.Time
						var authenticated bool
						if err := d.pool.QueryRow(ctx, `SELECT valid_until,identity_id IS NOT NULL FROM control.public_service_visitors WHERE visitor_connection_id=$1`, visitor).Scan(&after, &authenticated); err != nil ||
							!after.Equal(before) || authenticated != (operation == "status") {
							t.Error("expired decision committed visitor authority or an extension", after, before, authenticated, err)
						}
					}
				}
				control, trace := newVisitorDecisionExpiryControl(t, ctx, d, boundary)
				expires := time.Now().Add(time.Second)
				if _, err := d.pool.Exec(ctx, `UPDATE control.service_runs SET publisher_expires_at=$2,serving_until=$2 WHERE id=$1`, run.RunID, expires); err != nil {
					t.Fatal(err)
				}
				var release func()
				var blocker int32
				if boundary == "pool" {
					conn, err := control.pool.Acquire(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Release()
					release = conn.Release
				} else if boundary == "publication" {
					release = sync.OnceFunc(func() { close(trace.release) })
					defer release()
				} else {
					gate, err := d.pool.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer rollbackTestTransaction(t, gate)
					statement, id := credentialSQL, credentialID
					switch boundary {
					case "owner":
						statement, id = `SELECT id FROM control.teams WHERE id=$1 FOR UPDATE`, service.TeamID
					case "service":
						statement, id = `SELECT id FROM control.services WHERE id=$1 FOR UPDATE`, service.ID
					case "exact run":
						statement, id = `SELECT id FROM control.service_runs WHERE id=$1 FOR UPDATE`, run.RunID
					}
					if _, err := gate.Exec(ctx, statement, id); err != nil {
						t.Fatal(err)
					}
					blocker = int32(gate.Conn().PgConn().PID())
					release = func() {
						if err := gate.Commit(ctx); err != nil {
							t.Error(err)
						}
					}
				}
				workers := newIntegrationWorkers(t, cancel)
				defer workers.stop()
				done := make(chan error, 1)
				workers.Go(func() {
					call := context.WithValue(ctx, visitorDecisionWaitKey{}, true)
					done <- request(call, control, time.Now())
				})
				if blocker != 0 {
					waitForPostgresBlock(t, ctx, d, blocker, done)
				} else {
					select {
					case <-trace.reached:
					case err := <-done:
						t.Fatal("decision did not reach its held boundary", err)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
				timer := time.NewTimer(time.Until(expires.Add(10 * time.Millisecond)))
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				release()
				if err := awaitIntegrationResult(t, ctx, done); !failure.Only(err, ErrServiceAccess) {
					t.Fatal("expired run retained visitor authority or lost its denial", err)
				}
				check()
			})
		}
	}
}

func newVisitorDecisionExpiryControl(t *testing.T, ctx context.Context, d *Database, boundary string) (*Database, *visitorDecisionWaitTracer) {
	t.Helper()
	control, err := Open(ctx, d.pool.Config().ConnString(), testStorageKey, "", d.managedURLMode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(control.Close)
	config := control.pool.Config()
	trace := &visitorDecisionWaitTracer{connectionTracer: config.ConnConfig.Tracer.(*connectionTracer),
		boundary: boundary, reached: make(chan struct{}), release: make(chan struct{})}
	config.ConnConfig.Tracer, config.MaxConns = trace, 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	control.pool.Close()
	control.pool = pool
	return control, trace
}

// these deadlines belong to the credential, not the publisher. a live run must
// not let a ticket, cookie, share, or certificate survive a publication wait.
func TestIntegrationVisitorCredentialExpiryDuringPublication(t *testing.T) {
	for _, operation := range []string{"browser ticket", "browser access", "share", "share ticket", "certificate"} {
		t.Run(operation, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var d *Database
			var expire func(time.Time)
			var request func(context.Context, *Database) error
			var check func()
			if operation == "certificate" {
				f := newNativeServiceAdmissionFixture(t)
				d = f.database
				certificate := newServiceAdmissionCertificate(t, f)
				digest := sha256.Sum256(certificate)
				ingress := registerNativeServiceAdmissionIngress(t, ctx, f, "credential-expiry")
				source := netip.MustParseAddr("192.0.2.30")
				visitor := mustOpaqueID(t, opaqueid.VisitorConnectionPrefix)
				admission, err := d.AdmitPublicServiceVisitor(ctx, ingress.IngressLeaseIdentity, PrimaryIngressPoolID,
					visitor, f.service.Endpoint.Port, source, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				expire = func(at time.Time) {
					if _, err := d.pool.Exec(ctx, `UPDATE control.service_client_certificates SET expires_at=$2 WHERE certificate_digest=$1`, digest[:], at); err != nil {
						t.Fatal(err)
					}
				}
				request = func(ctx context.Context, control *Database) error {
					_, err := control.AuthorizeServiceClientCertificate(ctx, f.service.ID, f.run.RunID, f.run.Token,
						visitor, f.run.RunNumber, source, f.service.Endpoint.Port, certificate, time.Now())
					return err
				}
				check = func() {
					var until time.Time
					var identified bool
					if err := d.pool.QueryRow(ctx, `SELECT valid_until,identity_id IS NOT NULL FROM control.public_service_visitors WHERE visitor_connection_id=$1`, visitor).Scan(&until, &identified); err != nil || identified || !until.Equal(admission.ExpiresAt) {
						t.Error("expired certificate committed visitor authority", until, identified, err)
					}
				}
			} else {
				f := newServiceHTTPFixture(t)
				f.run = f.publish(t, f.service)
				d = f.database
				if strings.HasPrefix(operation, "browser") {
					handoff, _ := f.browser(t, "", f.project.ActorID)
					digest, err := browserDigest(handoff.Token)
					if err != nil {
						t.Fatal(err)
					}
					if operation == "browser ticket" {
						expire = func(at time.Time) {
							if _, err := d.pool.Exec(ctx, `UPDATE control.service_http_browser_handoffs SET expires_at=$2 WHERE token_digest=$1`, digest, at); err != nil {
								t.Fatal(err)
							}
						}
						request = func(ctx context.Context, control *Database) error {
							_, err := control.RedeemServiceBrowserHandoff(ctx, f.auth(), handoff.Token, time.Now())
							return err
						}
						check = func() {
							var consumed bool
							if err := d.pool.QueryRow(ctx, `SELECT consumed_at IS NOT NULL FROM control.service_http_browser_handoffs WHERE token_digest=$1`, digest).Scan(&consumed); err != nil || consumed {
								t.Error("expired ticket was consumed", consumed, err)
							}
						}
					} else {
						redemption, err := d.RedeemServiceBrowserHandoff(ctx, f.auth(), handoff.Token, time.Now())
						if err != nil {
							t.Fatal(err)
						}
						cookie, err := browserDigest(redemption.CookieSecret)
						if err != nil {
							t.Fatal(err)
						}
						expire = func(at time.Time) {
							if _, err := d.pool.Exec(ctx, `UPDATE control.control_sessions SET access_expires_at=$2
								WHERE id=(SELECT control_session_id FROM control.service_http_browser_sessions WHERE token_digest=$1)`, cookie, at); err != nil {
								t.Fatal(err)
							}
						}
						request = func(ctx context.Context, control *Database) error {
							_, err := control.ServiceBrowserSession(ctx, f.auth(), redemption.CookieSecret, false, time.Now())
							return err
						}
						check = func() {}
					}
				} else {
					target := f
					services := []ServiceRecord{f.service}
					if operation == "share ticket" {
						target.service = f.local(t, "api", nil)
						target.run = f.publish(t, target.service)
						services = append(services, target.service)
					}
					preview := f.preview(t, "credential-expiry", services...)
					secret := bytes.Repeat([]byte{21}, 32)
					share := f.share(t, preview.ID, "credential-expiry", secret, services...)
					var handoff []byte
					digest := sha256.Sum256(nil)
					if operation == "share ticket" {
						first, err := d.RedeemShare(ctx, f.auth(), share.ID, secret, nil, time.Now())
						if err != nil {
							t.Fatal(err)
						}
						link, err := url.Parse(first.NextURL)
						if err != nil {
							t.Fatal(err)
						}
						handoff, err = base64.RawURLEncoding.DecodeString(strings.TrimPrefix(link.Path, "/__tnl/share/handoff/"))
						if err != nil || len(handoff) != 32 {
							t.Fatal("invalid share ticket fixture", err)
						}
						digest = sha256.Sum256(handoff)
					}
					var before int
					if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM control.share_cookies WHERE share_id=$1`, share.ID).Scan(&before); err != nil {
						t.Fatal(err)
					}
					expire = func(at time.Time) {
						statement, id := `UPDATE control.shares SET expires_at=$2 WHERE id=$1`, any(share.ID)
						if operation == "share ticket" {
							statement, id = `UPDATE control.share_handoffs SET expires_at=$2 WHERE token_digest=$1`, digest[:]
						}
						if _, err := d.pool.Exec(ctx, statement, id, at); err != nil {
							t.Fatal(err)
						}
					}
					request = func(ctx context.Context, control *Database) error {
						id, key := share.ID, secret
						if handoff != nil {
							id, key = "", nil
						}
						_, err := control.RedeemShare(ctx, target.auth(), id, key, handoff, time.Now())
						return err
					}
					check = func() {
						var count int
						if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM control.share_cookies WHERE share_id=$1`, share.ID).Scan(&count); err != nil || count != before {
							t.Error("expired share credential committed a cookie", before, count, err)
						}
						if handoff != nil {
							var consumed bool
							if err := d.pool.QueryRow(ctx, `SELECT consumed_at IS NOT NULL FROM control.share_handoffs WHERE token_digest=$1`, digest[:]).Scan(&consumed); err != nil || consumed {
								t.Error("expired share ticket was consumed", consumed, err)
							}
						}
					}
				}
			}
			control, trace := newVisitorDecisionExpiryControl(t, ctx, d, "publication")
			release := sync.OnceFunc(func() { close(trace.release) })
			defer release()
			expires := time.Now().Add(time.Second)
			expire(expires)
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			done := make(chan error, 1)
			workers.Go(func() { done <- request(context.WithValue(ctx, visitorDecisionWaitKey{}, true), control) })
			select {
			case <-trace.reached:
			case err := <-done:
				t.Fatal("credential decision did not reach publication", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			timer := time.NewTimer(time.Until(expires.Add(10 * time.Millisecond)))
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			release()
			if err := awaitIntegrationResult(t, ctx, done); !failure.Only(err, ErrServiceAccess) {
				t.Fatal("expired credential retained authority", err)
			}
			check()
		})
	}
}
