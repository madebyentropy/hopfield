package state

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/madebyentropy/tnl/internal/naming"
	"github.com/madebyentropy/tnl/internal/observability"
)

func testWorkPoolConfig() WorkPoolConfig {
	return WorkPoolConfig{
		Serving:            WorkPoolLimit{Connections: 1, Outstanding: 16},
		Reporting:          WorkPoolLimit{Connections: 2, Outstanding: 16},
		Finalization:       WorkPoolLimit{Connections: 1, Outstanding: 16},
		ReserveConnections: true,
	}
}

func TestWorkPoolConfigurationRetainsTotal(t *testing.T) {
	config, err := pgxpool.ParseConfig("postgres://localhost/test?pool_max_conns=8&pool_min_conns=7&pool_min_idle_conns=5")
	if err != nil {
		t.Fatal(err)
	}
	parts, err := testWorkPoolConfig().split(config)
	if err != nil {
		t.Fatal(err)
	}
	var maximum, minimum, idle int32
	for kind, part := range parts {
		if part == config || part.ConnConfig == config.ConnConfig {
			t.Fatal("work pool changed the input connection configuration", kind)
		}
		maximum += part.MaxConns
		minimum += part.MinConns
		idle += part.MinIdleConns
		if part.MinConns > part.MaxConns || part.MinIdleConns > part.MaxConns {
			t.Fatal("work pool minimum exceeded its own maximum", kind)
		}
	}
	if maximum != 8 || minimum != 7 || idle != 5 || config.MaxConns != 8 || config.MinConns != 7 || config.MinIdleConns != 5 {
		t.Fatal("reservations multiplied or changed the URL budgets", maximum, minimum, idle)
	}
	if parts[generalDatabaseWork].MaxConns != 4 {
		t.Fatal("general work did not retain the unreserved connections")
	}
	shared := testWorkPoolConfig()
	shared.ReserveConnections = false
	sharedParts, err := shared.split(config)
	if err != nil || sharedParts[generalDatabaseWork].MaxConns != 8 || sharedParts[reportingDatabaseWork] != nil ||
		shared.admissions()[reportingDatabaseWork].concurrency != 2 {
		t.Fatal("shared comparison changed work limits or split physical capacity", err)
	}
	unchanged, err := (WorkPoolConfig{}).split(config)
	if err != nil || unchanged[generalDatabaseWork].MaxConns != 8 ||
		unchanged[servingDatabaseWork] != nil || unchanged[reportingDatabaseWork] != nil || unchanged[finalizationDatabaseWork] != nil {
		t.Fatal("omitted reservations changed the existing single pool", err)
	}
}

func TestWorkPoolConfigurationRejectsBeforeConnecting(t *testing.T) {
	partial := testWorkPoolConfig()
	partial.Serving = WorkPoolLimit{}
	tooLarge := testWorkPoolConfig()
	tooLarge.Reporting = WorkPoolLimit{Connections: 6, Outstanding: 6}
	tooSmall := testWorkPoolConfig()
	tooSmall.Reporting.Outstanding = 1
	negative := testWorkPoolConfig()
	negative.Finalization.Connections = -1
	overflow := testWorkPoolConfig()
	overflow.Serving = WorkPoolLimit{Connections: 1<<31 - 1, Outstanding: 1<<31 - 1}
	for _, limits := range []WorkPoolConfig{partial, tooLarge, tooSmall, negative, overflow} {
		d, err := (PoolConfig{URL: "postgres://127.0.0.1:1/test?pool_max_conns=8", WorkPools: limits}).
			Open(t.Context(), testStorageKey, "", naming.ManagedURLModeGenerated)
		if err == nil || d != nil || !strings.Contains(err.Error(), "work") {
			t.Fatal("invalid work budget reached connection acquisition", limits, d, err)
		}
	}
}

func TestWorkPoolAdmissionIsIndependent(t *testing.T) {
	limits := testWorkPoolConfig()
	admissions := limits.admissions()
	d := &Database{publicationAdmission: newPublicationAdmission(8), work: workPools{admission: admissions}}
	for _, kind := range []observability.ControlAdmissionKind{
		observability.ControlAdmissionPrepare, observability.ControlAdmissionRenew,
		observability.ControlAdmissionAudit, observability.ControlAdmissionClose,
	} {
		a := d.admissionFor(publicationDatabaseWork(kind))
		a.capacity = 1
	}
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	for _, kind := range []observability.ControlAdmissionKind{
		observability.ControlAdmissionPrepare, observability.ControlAdmissionAudit,
		observability.ControlAdmissionRenew, observability.ControlAdmissionRevoke,
	} {
		release, err := d.admitPublication(context.Background(), kind, "test", "one")
		if err != nil {
			t.Fatal("a different class consumed this work budget", kind, err)
		}
		releases = append(releases, release)
		if _, err := d.admitPublication(context.Background(), kind, "test", "two"); err != ErrPublicationAdmissionFull {
			t.Fatal("work class did not retain its own outstanding limit", kind, err)
		}
	}
	if d.admissionFor(servingDatabaseWork).concurrency != 1 || d.admissionFor(reportingDatabaseWork).concurrency != 2 {
		t.Fatal("work budgets lost their explicit connection bounds")
	}
}
