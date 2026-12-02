package state

import (
	"fmt"
	"net/url"
	"testing"
)

func TestIntegrationPublicationAdmissionConfiguration(t *testing.T) {
	d, _ := newControlStateIntegrationDatabase(t, "admission_configuration")
	for _, connections := range []int{8, 16, 32} {
		t.Run(fmt.Sprint(connections), func(t *testing.T) {
			u, err := url.Parse(d.pool.Config().ConnString())
			if err != nil {
				t.Fatal(err)
			}
			params := u.Query()
			params.Set("pool_max_conns", fmt.Sprint(connections))
			u.RawQuery = params.Encode()
			caller, err := (PoolConfig{
				URL: u.String(), PublicationAdmission: PublicationAdmissionConfig{Active: 6, Outstanding: 512},
			}).Open(t.Context(), testStorageKey, "", d.managedURLMode)
			if err != nil {
				t.Fatal(err)
			}
			defer caller.Close()
			if caller.pool.Config().MaxConns != int32(connections) ||
				caller.publicationAdmission.concurrency != 6 || caller.publicationAdmission.capacity != 512 {
				t.Fatal("opening a larger pool changed selected active work or outstanding calls")
			}
			if err := caller.Readiness(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
