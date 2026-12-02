package state

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/madebyentropy/tnl/internal/observability"
)

// WorkPoolLimit bounds one process-local class before it acquires connections.
// outstanding includes active calls; waiting never extends caller authority.
type WorkPoolLimit struct {
	Connections int32
	Outstanding int
}

// WorkPoolConfig opts into experimental, independent work limits. all three
// limits must be explicit. ReserveConnections also assigns physical pools within
// the URL's total pool_max_conns, leaving at least one general connection.
// without it the same work limits share the original pool, for matched tests.
// neither mode reserves backends in a shared transaction pooler.
type WorkPoolConfig struct {
	Serving, Reporting, Finalization WorkPoolLimit
	ReserveConnections               bool
}

type databaseWork uint8

const (
	generalDatabaseWork databaseWork = iota
	servingDatabaseWork
	reportingDatabaseWork
	finalizationDatabaseWork
	databaseWorkCount
)

var databaseWorkNames = [...]string{"general", "serving", "reporting", "finalization"}

type workPools struct {
	pools     [databaseWorkCount]*pgxpool.Pool
	admission [databaseWorkCount]*publicationAdmission
}

func (c WorkPoolConfig) split(config *pgxpool.Config) ([databaseWorkCount]*pgxpool.Config, error) {
	var result [databaseWorkCount]*pgxpool.Config
	result[generalDatabaseWork] = config.Copy()
	if c == (WorkPoolConfig{}) {
		return result, nil
	}
	reserved := int64(0)
	limits := [...]WorkPoolLimit{{}, c.Serving, c.Reporting, c.Finalization}
	for work := servingDatabaseWork; work < databaseWorkCount; work++ {
		limit := limits[work]
		if limit.Connections < 1 || limit.Outstanding < int(limit.Connections) {
			return result, fmt.Errorf("controlstate: %s work requires positive connections and at least as many outstanding calls", databaseWorkNames[work])
		}
		reserved += int64(limit.Connections)
		result[work] = config.Copy()
		result[work].MaxConns = limit.Connections
	}
	if reserved >= int64(config.MaxConns) {
		return result, errors.New("controlstate: work reservations must leave at least one general connection within pool_max_conns")
	}
	if !c.ReserveConnections {
		return [databaseWorkCount]*pgxpool.Config{config.Copy()}, nil
	}
	result[generalDatabaseWork].MaxConns -= int32(reserved)
	// URL minimums describe the total too. distribute each once rather than
	// applying it independently to every reservation.
	minimum, idle := config.MinConns, config.MinIdleConns
	for _, part := range result {
		part.MinConns, part.MinIdleConns = min(minimum, part.MaxConns), min(idle, part.MaxConns)
		minimum -= part.MinConns
		idle -= part.MinIdleConns
	}
	return result, nil
}

func (c WorkPoolConfig) admissions() [databaseWorkCount]*publicationAdmission {
	var result [databaseWorkCount]*publicationAdmission
	if c == (WorkPoolConfig{}) {
		return result
	}
	for work, limit := range [...]WorkPoolLimit{{}, c.Serving, c.Reporting, c.Finalization} {
		if work == int(generalDatabaseWork) {
			continue
		}
		a := newPublicationAdmission(limit.Connections)
		a.concurrency, a.capacity = int(limit.Connections), limit.Outstanding
		result[work] = a
	}
	return result
}

func publicationDatabaseWork(kind observability.ControlAdmissionKind) databaseWork {
	switch kind {
	case observability.ControlAdmissionRenew:
		return servingDatabaseWork
	case observability.ControlAdmissionAudit:
		return reportingDatabaseWork
	case observability.ControlAdmissionClose, observability.ControlAdmissionRevoke:
		return finalizationDatabaseWork
	default:
		return generalDatabaseWork
	}
}

func (d *Database) poolFor(work databaseWork) *pgxpool.Pool {
	if pool := d.work.pools[work]; pool != nil {
		return pool
	}
	return d.pool
}

func (d *Database) admissionFor(work databaseWork) *publicationAdmission {
	if a := d.work.admission[work]; a != nil {
		return a
	}
	return d.publicationAdmission
}

// WorkPoolStats returns every application pool once, without database I/O.
// diagnostics and DNS challenge sockets remain separately counted connections.
func (d *Database) WorkPoolStats() map[string]*pgxpool.Stat {
	result := make(map[string]*pgxpool.Stat)
	if d == nil || d.pool == nil {
		return result
	}
	result[databaseWorkNames[generalDatabaseWork]] = d.pool.Stat()
	for work := servingDatabaseWork; work < databaseWorkCount; work++ {
		if pool := d.work.pools[work]; pool != nil {
			result[databaseWorkNames[work]] = pool.Stat()
		}
	}
	return result
}
