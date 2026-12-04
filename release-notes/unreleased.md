# unreleased

Regional cutover fixes are recorded in [0.2.0-rc.2](v0.2.0-rc.2.md).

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
