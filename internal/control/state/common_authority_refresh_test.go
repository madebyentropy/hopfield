package state

import (
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

func TestCompanyEligibilityRefreshScope(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	connection := controlstatedb.ControlIdentityConnection{Revision: 7}
	previous := controlstatedb.ControlCompanyEligibility{
		IdentityID: "person", Subject: "directory/person", ConnectionRevision: 7,
		Eligible: true, ValidUntil: timestamptz(now.Add(time.Hour)),
	}
	request := ProvisionCompanyEligibilityRequest{
		Subject: previous.Subject, Eligible: true, ValidUntil: previous.ValidUntil.Time,
	}
	for _, check := range []struct {
		name   string
		change func(*controlstatedb.ControlCompanyEligibility, *ProvisionCompanyEligibilityRequest)
		want   bool
	}{
		{"same", func(*controlstatedb.ControlCompanyEligibility, *ProvisionCompanyEligibilityRequest) {}, true},
		{"extend", func(_ *controlstatedb.ControlCompanyEligibility, r *ProvisionCompanyEligibilityRequest) {
			r.ValidUntil = r.ValidUntil.Add(time.Hour)
		}, true},
		{"missing", func(p *controlstatedb.ControlCompanyEligibility, _ *ProvisionCompanyEligibilityRequest) {
			p.IdentityID = ""
		}, false},
		{"subject", func(_ *controlstatedb.ControlCompanyEligibility, r *ProvisionCompanyEligibilityRequest) {
			r.Subject = "other"
		}, false},
		{"source revision", func(p *controlstatedb.ControlCompanyEligibility, _ *ProvisionCompanyEligibilityRequest) {
			p.ConnectionRevision--
		}, false},
		{"reduction", func(_ *controlstatedb.ControlCompanyEligibility, r *ProvisionCompanyEligibilityRequest) {
			r.ValidUntil = r.ValidUntil.Add(-time.Minute)
		}, false},
		{"offboard", func(_ *controlstatedb.ControlCompanyEligibility, r *ProvisionCompanyEligibilityRequest) {
			r.Eligible = false
		}, false},
		{"reactivate", func(p *controlstatedb.ControlCompanyEligibility, _ *ProvisionCompanyEligibilityRequest) {
			p.Eligible = false
		}, false},
		{"expired", func(p *controlstatedb.ControlCompanyEligibility, _ *ProvisionCompanyEligibilityRequest) {
			p.ValidUntil = timestamptz(now)
		}, false},
		{"negative", func(p *controlstatedb.ControlCompanyEligibility, r *ProvisionCompanyEligibilityRequest) {
			p.Eligible, r.Eligible = false, false
			r.ValidUntil = now.Add(time.Minute)
		}, true},
	} {
		t.Run(check.name, func(t *testing.T) {
			p, r := previous, request
			check.change(&p, &r)
			if got := companyEligibilityRefresh(p, connection, r, now); got != check.want {
				t.Fatalf("routine refresh = %t, want %t", got, check.want)
			}
		})
	}
}

func TestDNSAuthorityWorkOriginalDeadline(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	work := DNSAuthorityWork{DNSAuthority: DNSAuthority{State: DNSAuthorityReady}, WorkExpiresAt: now.Add(time.Minute), ClaimExpiresAt: now.Add(30 * time.Second)}
	for _, check := range []struct {
		name string
		work DNSAuthorityWork
		at   time.Time
		want bool
	}{
		{"current", work, now, true},
		{"claim equality", work, work.ClaimExpiresAt, false},
		{"lease equality", work, work.WorkExpiresAt, false},
		{"lease expired", work, work.WorkExpiresAt.Add(time.Nanosecond), false},
	} {
		t.Run(check.name, func(t *testing.T) {
			if got := dnsAuthorityWorkCurrent(check.work, check.at); got != check.want {
				t.Fatalf("current = %t, want %t", got, check.want)
			}
		})
	}
	work.State = DNSAuthorityPending
	if !dnsAuthorityWorkCurrent(work, work.ClaimExpiresAt) {
		t.Fatal("a pending save must still record an expired claim outcome")
	}
	work.State, work.ClaimExpiresAt = DNSAuthorityReady, time.Time{}
	if !dnsAuthorityWorkCurrent(work, now) {
		t.Fatal("an authority without a claim deadline was rejected")
	}
}
