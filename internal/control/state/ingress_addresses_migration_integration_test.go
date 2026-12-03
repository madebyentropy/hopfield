package state

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/naming"
	ingresspool "github.com/madebyentropy/tnl/internal/naming/ingresspool"
)

func TestIntegrationIngressAddressMigrationPreservesRecordsAndRuntimeGrants(t *testing.T) {
	for _, version := range []int64{1, 12} {
		t.Run(fmt.Sprintf("from-v%d", version), func(t *testing.T) {
			_, directURL, runtimeURL, previous := publisherHistoryMigrationFixture(t, version)
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			if _, err := previous.Exec(ctx, `UPDATE control.ingress_pools SET state='enabled',
			    ipv4_address='192.0.2.10',ipv6_address='2001:db8::10' WHERE id='ingress-a'`); err != nil {
				t.Fatal(err)
			}
			if version >= 3 {
				authority := seedControlServiceAuthority(t, &Database{pool: previous}, now, "address-upgrade")
				if _, err := previous.Exec(ctx, `INSERT INTO control.publisher_alias_wildcards
				    (parent,team_id,domain_id,domain_revision,ingress_pool_id,zone_id,ipv4_address,ipv6_address,verified_until,available_at)
				    VALUES ('publishers.address-upgrade.example.test',$1,$2,1,'ingress-a','ZOLD',
				        '192.0.2.10','2001:db8::10',$3,$4)`, authority.TeamID, authority.DomainID, now.Add(time.Minute), now); err != nil {
					t.Fatal(err)
				}
			}
			before := publisherHistoryMigrationSnapshot(t, previous)
			// the cutover changes ingress storage, not accounts or publisher keys.
			previous.Close()
			if err := Migrate(ctx, directURL); err != nil {
				t.Fatal(err)
			}
			d, err := Open(ctx, runtimeURL, testStorageKey, "", naming.ManagedURLModeGenerated)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			var ownsSchema bool
			if err := d.pool.QueryRow(ctx, `SELECT has_schema_privilege(current_user,'control','CREATE')`).Scan(&ownsSchema); err != nil || ownsSchema {
				t.Fatal("runtime role gained schema authority", err)
			}
			if version == 1 {
				var excess bool
				if err := d.pool.QueryRow(ctx, `SELECT has_table_privilege(current_user,'control.publisher_alias_wildcards','INSERT')
				    OR has_table_privilege(current_user,'control.publisher_alias_wildcards','DELETE')`).Scan(&excess); err != nil || excess {
					t.Fatal("address apply gained unrelated wildcard insert/delete grants", err)
				}
			}
			if publisherHistoryMigrationSnapshot(t, d.pool) != before {
				t.Fatal("address migration changed publisher identities or credentials")
			}
			pool, err := d.GetIngressPool(ctx, PrimaryIngressPoolID)
			if err != nil || !slices.Equal(ingresspool.AddressStrings(pool.IPv4Addresses), []string{"192.0.2.10"}) ||
				!slices.Equal(ingresspool.AddressStrings(pool.IPv6Addresses), []string{"2001:db8::10"}) {
				t.Fatal("migration lost the saved ingress addresses", pool, err)
			}
			if version >= 3 {
				var preserved bool
				if err := d.pool.QueryRow(ctx, `SELECT ipv4_addresses=ARRAY['192.0.2.10']::inet[]
				    AND ipv6_addresses=ARRAY['2001:db8::10']::inet[] AND verified_until=$1
				    FROM control.publisher_alias_wildcards WHERE parent='publishers.address-upgrade.example.test'`, now.Add(time.Minute)).Scan(&preserved); err != nil || !preserved {
					t.Fatal("migration lost the complete wildcard proof", err)
				}
			}
			if err := d.ApplyPrimaryIngressPool(ctx, []string{"192.0.2.20", "192.0.2.21"},
				[]string{"2001:db8::20", "2001:db8::21"}, nil, now); err != nil {
				t.Fatal("migrated runtime role cannot apply address sets", err)
			}
			if version >= 3 {
				var withdrawn bool
				if err := d.pool.QueryRow(ctx, `SELECT verified_until IS NULL AND cardinality(ipv4_addresses)=0
				    AND cardinality(ipv6_addresses)=0 AND available_at=$1 FROM control.publisher_alias_wildcards
				    WHERE parent='publishers.address-upgrade.example.test'`, now).Scan(&withdrawn); err != nil || !withdrawn {
					t.Fatal("cutover retained a proof for the old address set", err)
				}
			}
			if err := d.Readiness(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}
