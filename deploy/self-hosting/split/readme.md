# split server

This Compose file runs control, two ingress processes, and two relay services
against your PostgreSQL database on one host. Separate containers do not provide
independent host failure boundaries. Bring an existing HTTPS edge for control.

In a private deployment directory, copy `compose.yaml`, `.env.example` to `.env`,
`control.env.example` to `control.env`, and `process-enrollment.example.json` to
`process-enrollment.json`.

Generate distinct enrollment keys for the ingress pool and each relay service.
Copy each key into its matching inventory entry and `.env` variable. Use at least
32 random bytes per key, and a separate credential for ingress-to-relay forwarding.

Workers enroll directly with private control, receive a credential for their
exact process run, then register and renew their leases. No enrollment service
or cloud identity provider is required. Control trusts enrollment-key holders to
supply process addresses within their configured service scope.

Set each relay's exact connector address in `.env`. Its DNS must point only to
that process, not a shared load balancer. Keep these files private and make the
enrollment file readable by the control container. Removing or changing a key
invalidates its process credentials; update all controls and replace the affected
workers together. A worker keeps its run credential only in memory.

Follow [self-hosting](https://tnl.dev/docs/self-hosting) for DNS, certificates,
sign-in, migrations, and startup checks.
