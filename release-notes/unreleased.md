# unreleased

Regional cutover fixes are recorded in [0.2.0-rc.2](v0.2.0-rc.2.md).

## native API HTTP clients

Native control, authority, and process-enrollment HTTPS clients now require
verified TLS 1.3 with `X25519MLKEM768`, including reconnects and HTTPS proxies.
Control uses the same policy for human OIDC discovery, token exchange, and
signing-key retrieval, and for invitation delivery. Installation-linked
telemetry also uses strict transport. External workload identity integrations
remain a separately documented provider boundary.

This is part of the owner-approved coordinated post-quantum compatibility
break. Configure hybrid-capable endpoints and trusted certificates before
upgrading. Remote plaintext proxies and custom TLS dial overrides are rejected;
an opaque Go `http.RoundTripper` cannot silently bypass the policy. Go SDK users
may supply a standard `http.Transport` with their roots, client certificates,
timeouts, and network dialer. Loopback HTTP must connect to a loopback peer.
The visitor compatibility option does not weaken any of these API connections.
No credential, database, or client-state reset is required by this transport step.

## strict relay and private control TLS

Relay WSS and private control HTTPS now require TLS 1.3 with
`X25519MLKEM768`. QUIC, internal forwarding, and inner connector sessions retain
the same hybrid requirement. Strict connections no longer resume TLS sessions;
each connection establishes fresh hybrid keys.

This is an owner-approved compatibility break to protect recorded credentials
and traffic against future quantum decryption. Browsers and Workers that offer
only classical key agreement can no longer connect or publish through relays.
The pinned local workerd is one such runtime; Chrome passes the hybrid check.
Use a qualified browser or native `tnl` rather than enabling a relay fallback.

Upgrade ingress, relay, publisher, and connector binaries together. Keep the
database, storage key, and client state; this change adds no migration. Public
control HTTPS still depends on its deployment proxy, and visitor and target TLS
retain their separate policies. No hosted deployment or MFA change is included
in this step.

## PostgreSQL hybrid TLS

Control and standalone pools and `tnld migrate` now require verified TLS 1.3
with `X25519MLKEM768` on remote database connections, including alternate hosts
and reconnects. `sslmode=require` is strengthened to full certificate and
hostname verification. `allow`, `prefer`, and `verify-ca` are rejected.
Plaintext is limited to loopback and Unix sockets; private network addresses
are not an exception.

This owner-approved compatibility break requires a PQ-capable PostgreSQL or
pooler endpoint and a trusted certificate. Configure the endpoint and trust
before upgrading; do not disable verification or reset the database. Local
container networks also need verified hybrid TLS unless PostgreSQL shares the
process's loopback network. Database schema, runtime grants, storage keys, and
saved data are unchanged.
