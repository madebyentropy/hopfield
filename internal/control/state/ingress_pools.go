package state

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	ingresspool "github.com/madebyentropy/tnl/internal/naming/ingresspool"
	"github.com/madebyentropy/tnl/internal/naming/tcpport"
)

const PrimaryIngressPoolID = string(ingresspool.PrimaryID)

var ErrIngressPoolInvalid = errors.New("invalid ingress pool")
var ErrIngressPoolAddressMismatch = errors.New("ingress address set differs from the enabled pool; apply the change with tnld ingress-pool apply")

type IngressPoolState string

const (
	IngressPoolDisabled IngressPoolState = "disabled"
	IngressPoolEnabled  IngressPoolState = "enabled"
	IngressPoolDraining IngressPoolState = "draining"
)

// IngressPool identifies one public ingress address group shared by ingress processes.
type IngressPool struct {
	ID            string
	IPv4Addresses []netip.Addr
	IPv6Addresses []netip.Addr
	State         IngressPoolState
}

// EnsurePrimaryIngressPool pins the complete public ingress address set.
func (d *Database) EnsurePrimaryIngressPool(ctx context.Context, ipv4, ipv6 []string, now time.Time) (retErr error) {
	if now.IsZero() {
		return ErrIngressPoolInvalid
	}
	v4, v6, err := ingresspool.ParseAddresses(ipv4, ipv6)
	if err != nil {
		return errors.Join(ErrIngressPoolInvalid, err)
	}
	if err := d.requireOpen(); err != nil {
		return err
	}
	tx, err := d.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("begin ingress pool provisioning: %w", err)
	}
	defer rollback(ctx, tx, "provision ingress pool", &retErr)()
	queries := controlstatedb.New(tx)
	pool, err := queries.LockIngressPoolForProvision(ctx, PrimaryIngressPoolID)
	if err != nil {
		return fmt.Errorf("lock primary ingress pool: %w", err)
	}
	if IngressPoolState(pool.State) == IngressPoolDisabled {
		if _, err := queries.EnableIngressPool(ctx, controlstatedb.EnableIngressPoolParams{
			ID: PrimaryIngressPoolID, Ipv4Addresses: v4, Ipv6Addresses: v6, UpdatedAt: timestamptz(now),
		}); err != nil {
			return fmt.Errorf("enable primary ingress pool: %w", err)
		}
	} else if IngressPoolState(pool.State) != IngressPoolEnabled || !slices.Equal(pool.Ipv4Addresses, v4) || !slices.Equal(pool.Ipv6Addresses, v6) {
		return ErrIngressPoolAddressMismatch
	}
	return tx.Commit(ctx)
}

func (d *Database) GetIngressPool(ctx context.Context, id string) (IngressPool, error) {
	if !validStateText(id) {
		return IngressPool{}, ErrIngressPoolInvalid
	}
	if err := d.requireOpen(); err != nil {
		return IngressPool{}, err
	}
	row, err := controlstatedb.New(d.pool).GetIngressPool(ctx, id)
	if err != nil {
		return IngressPool{}, fmt.Errorf("read ingress pool: %w", err)
	}
	result := IngressPool{ID: row.ID, State: IngressPoolState(row.State)}
	result.IPv4Addresses, result.IPv6Addresses = row.Ipv4Addresses, row.Ipv6Addresses
	return result, nil
}

// ApplyPrimaryIngressPool replaces addresses and ports atomically. startup never
// applies an address change on behalf of an independently configured replica.
func (d *Database) ApplyPrimaryIngressPool(ctx context.Context, ipv4, ipv6 []string, ports []tcpport.Range, now time.Time) (retErr error) {
	v4, v6, err := ingresspool.ParseAddresses(ipv4, ipv6)
	if err != nil {
		return errors.Join(ErrIngressPoolInvalid, err)
	}
	if now.IsZero() {
		return ErrIngressPoolInvalid
	}
	inventory, err := tcpport.NewInventory(ports)
	if err != nil {
		return err
	}
	if err := d.requireOpen(); err != nil {
		return err
	}
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(ctx, tx, "apply primary ingress pool", &retErr)()
	if err := configureIngressServicePorts(ctx, tx, PrimaryIngressPoolID, inventory, true); err != nil {
		return err
	}
	saved, err := controlstatedb.New(tx).LockIngressPoolForProvision(ctx, PrimaryIngressPoolID)
	if err != nil {
		return err
	}
	if IngressPoolState(saved.State) == IngressPoolDraining {
		return ErrIngressPoolAddressMismatch
	}
	if slices.Equal(saved.Ipv4Addresses, v4) && slices.Equal(saved.Ipv6Addresses, v6) && IngressPoolState(saved.State) == IngressPoolEnabled {
		return tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx, `UPDATE control.ingress_pools SET ipv4_addresses=$2,ipv6_addresses=$3,
	    state='enabled',updated_at=GREATEST(updated_at,$4) WHERE id=$1`, PrimaryIngressPoolID, v4, v6, now); err != nil {
		return err
	}
	// fence in-flight DNS work and replace all active records in the pool.
	if _, err := tx.Exec(ctx, `UPDATE control.service_endpoints SET dns_state='pending',
	    dns_revision=dns_revision+1,dns_available_at=$2,dns_consecutive_errors=0,dns_last_error=NULL,
	    dns_work_owner=NULL,dns_work_expires_at=NULL
	    WHERE ingress_pool_id=$1 AND retired_at IS NULL AND public AND dns_automation
	      AND NOT wildcard_dns AND dns_state NOT IN ('removing','removed')`, PrimaryIngressPoolID, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE control.publisher_alias_wildcards SET verified_until=NULL,
	    ipv4_addresses='{}',ipv6_addresses='{}',available_at=$2,consecutive_errors=0,
	    work_epoch=work_epoch+1,work_owner=NULL,work_expires_at=NULL WHERE ingress_pool_id=$1`, PrimaryIngressPoolID, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
