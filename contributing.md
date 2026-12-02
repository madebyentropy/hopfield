# contributing

Use [architecture](architecture.md) to find the code and [AGENTS.md](AGENTS.md)
for repository rules.

## get set up

Install [mise](https://mise.jdx.dev), then run from the repository root:

```sh
mise trust
mise install
mise exec -- pnpm install --frozen-lockfile
mise exec -- uv sync --frozen --project packages/py
```

Run repository commands through `mise exec --` to use the pinned tools.

## check your change

Run the checks for the code you changed:

```sh
mise exec -- task go:test
mise exec -- task go:lint
mise exec -- task js:check
mise exec -- task py:check
mise exec -- task connect:check
```

For one Go package or test:

```sh
mise exec -- task go:test:focused PACKAGES=./internal/publisher/target RUN=Test
```

For a race-sensitive test, add `FLAGS='-race -shuffle=on' COUNT=10`.
Keep tests beside the code they check.

Inspect server configuration without starting it:

```sh
mise exec -- go run ./cmd/tnld config show --config path/to/tnl.yml
```

The JSON shows resolved values and their source, with credentials redacted.
Explicit settings for another server role are rejected. Split ingress reads its
port inventory from control; it does not need a second copy of those ranges.

Find other checks with `mise exec -- task --list-all`. Integration tasks create
and clean up their own services; they need Docker. Some CLI suites require Linux.
`go:test:integration:deployment-database` also needs `psql` 16 or newer on `PATH`.
Browser tests need Chrome. Hosted Worker tests also need a Wrangler login:
`mise exec -- wrangler login --device --browser=false`.

Check first-run setup against real Vite and Next.js development servers with
`mise exec -- task go:test:integration:cli:init`.
`task js:keepalive:test:browser` checks Keepalive's built page in Chrome with
protocol fixtures; it does not need a deployed server.
`task js:keepalive:coordination` runs an opt-in virtual-time gossip simulation;
`task js:keepalive:coordination:check` checks its complete and memory-bounded reports.
`task js:keepalive:load:check` checks the reader load generator on loopback.
See [Keepalive checks](demos/keepalive/tests/readme.md) for workload settings and
the separate live-ramp safety requirements.

For example, to check PostgreSQL migrations:

```sh
mise exec -- task go:test:integration:state:shard RUN='^TestIntegration.*Migration'
```

For repeated PostgreSQL interleavings, add `COUNT=10 FLAGS='-shuffle=on'`.
The state target already enables the race detector and owns its disposable database.

For ingress bookkeeping benchmarks:

```sh
mise exec -- task go:test:load:ingress COUNT=5 CPU=1,4
```

`BENCH` selects a benchmark and `TIME` sets its duration. Collect CPU, mutex, or
block profiles separately with `FLAGS='-cpuprofile=/absolute/path/cpu.pb.gz'`
(or `-mutexprofile` and `-blockprofile`). Profiles perturb timings; compare
unprofiled runs with the same workload and CPU count.

For Linux process measurements, `task go:test:load:runtime` owns a disposable
separated topology. `CPU_PROFILE=1 CAPACITY_ONLY=1 HELD_STREAMS=100
HELD_MEASURE=40s` captures ingress and relay CPU profiles concurrently during
steady traffic. Keep profiles separate from capacity comparisons and measure
completed work as well as process CPU.

`task go:test:load:tunnel-frames` measures return framing without socket I/O.
It accepts the same benchmark selectors and CPU/profile settings as the ingress
benchmark target. Treat its allocation and framing costs separately from network CPU.

The same task accepts controlled capacity experiments:

```sh
mise exec -- task go:test:load:runtime CAPACITY_ONLY=1 \
  RPS=200 HELD_STREAMS=100 HELD_WARMUP=5s HELD_MEASURE=30s \
  INGRESS_PROCS=1 RELAY_PROCS=1 \
  FORWARDING_TRANSPORT=quic PUBLISHER_TRANSPORT=quic
```

`INGRESS_PROCS` and `RELAY_PROCS` default to `0` (Go's automatic worker count).
`FORWARDING_TRANSPORT` selects `auto`, `quic`, or `wss` on ingress-to-relay
connections. `PUBLISHER_TRANSPORT` selects `mixed`, `quic`, or `tcp` (WSS).
`HELD_INTERVAL` defaults to `100ms`; `0s` leaves held connections idle after
their verified opening tick, and `1s` sends one five-byte tick per second.
`RPS=0` removes fresh requests from capacity measurement windows.
`RESPONSE_BYTES` defaults to `32768`. `REUSE=1` shares one HTTP/1.1 transport
per visitor and phase instead of making a new TLS connection for each request.
Changed cadences and reuse require `CAPACITY_ONLY=1`; fault tests retain their
existing workload. Results include requested settings, actual per-process
worker counts, authenticated transports, connection reuse, and held bytes.
Do not compare profiling runs with unprofiled CPU measurements.

To run one state or runtime shard:

```sh
mise exec -- task go:test:integration:state:shard SHARD=1/16
mise exec -- task go:test:integration:runtime:shard SHARD=1/16
```

Run `SHARD=1/16` through `SHARD=16/16` to cover each suite once.

For complete shared-service publisher workflows:

```sh
mise exec -- task go:test:load:database RUN='^TestLoadSharedPublisherCompleteWorkflow$' WORKFLOWS=32 DELAY=5ms
```

`WORKFLOWS` and `START_PARALLEL` default to 32. The burst and paired-cohort
cases keep watches and renewals running across sibling startup and replacement.
`CONTROLS` selects one or two serving pools; `POOL_CONNS` selects 8, 16, or 32
connections per pool while lifecycle admission stays at six calls per control.
`DELAY` adds time after each successful database command; it does not emulate
network RTT. State comparisons share one bounded pass per control. Separate HTTP
integration covers actual request batching; neither suite qualifies visitor transport.

## edit generated sources

Edit the source, then regenerate and format:

```sh
mise exec -- task generate
mise exec -- task format
```

```text
contracts/                 -> HTTP APIs and validators
state migrations + queries -> SQL access code
internal/config            -> configuration schema and SDK types
```

Generated file headers name their source. [Generation tasks](tasks/generate.yml)
list the full pipeline. `pkg/protocol/tunnelv1` is handwritten.
Go embeds `internal/client/project/loader.ts` directly, so edits to the loader
do not need generation.

Add numbered SQL migrations and test supported upgrades with existing data.
Rewriting an initial migration and its pinned hash requires an explicitly
approved schema reset under [AGENTS.md](AGENTS.md#stability).

`task format-check` is read-only. `task generate-check` regenerates and compares
with `HEAD`; commit intended generated changes first.

For Markdown-only changes, format just the edited files:

```sh
mise exec -- pnpm exec oxfmt --write contributing.md
mise exec -- pnpm exec oxfmt --check contributing.md
```

## work on the feedback toolbar

To work on the feedback toolbar without a server or sign-in:

```sh
mise exec -- task js:toolbar:dev
```

Open the local URL Vite prints. The sample chat app uses local canned replies;
**Settings** contains the theme toggle and **Reset feedback**.
Edit `internal/publisher/toolbar/*.tsx` or
`toolbar.css`; changes appear automatically. CSS updates keep the current draft;
component updates remount the toolbar; reopening feedback restores tab-local edits.
Saved mock feedback survives both updates
and page reloads. **Reset feedback** or restarting Vite restores the sample threads.
The playground uses mock accounts and feedback, not real authorization or storage.
Mock sign-in belongs to each browser session. Feedback is shared between sessions.
The Preact aliases in Vite, Vitest, and the production build must agree: Base UI
and TanStack use `preact/compat`. Vitest also aliases the external-store shim,
whose CommonJS imports otherwise bypass its React alias. Floating UI
positions text selections and annotation pins. Browser validators are generated
as Zod Mini. The Base UI patch in `patches/` adds missing type imports only;
`react-compat.d.ts` maps React type names to Preact without skipping strict checks.
Retain the Shadow DOM, menu, selection, and mobile keyboard browser assertions
when updating these dependencies.

Run the feedback journeys in installed Chrome:

```sh
mise exec -- task js:toolbar:test
mise exec -- task js:toolbar:test FLAGS='--project=desktop --grep "element comment"'
mise exec -- task js:toolbar:test FLAGS='--ui'
```

These Playwright tests use the committed `toolbar.js`, so run `task generate`
after changing toolbar source. Each test gets a fresh browser context and mock API;
desktop and touch viewports cover posting, drafts, account actions, and moving
annotations. The playground tests cover its chat/composer flows, Settings integration,
and scrolling layout, not router or theme-library internals.
Use request gates and web-first assertions instead of sleeps. CI runs the same
suite through `task js:test:browser` and uploads traces, screenshots, and the HTML
report on failure. Open a local report with `mise exec -- pnpm exec playwright show-report`.

To visit it from another machine, run this in a second terminal:

```sh
mise exec -- task js:toolbar:publish
```

This builds `./tnl` from this checkout and uses `tnl.config.ts` to publish the
playground on port 5174 with access for the `tnl-dev` team. Sign in to tnl first. Restart Vite
with the printed hostname allowed:

```sh
mise exec -- task js:toolbar:dev HOST=the-printed-hostname
```

Keep both commands running. The HTTPS URL supports hot reload too. The published
preview requires real browser sign-in; toolbar accounts and feedback remain mock
data. If the public URL shows access denied, open
`/__tnl/team/login?return=%2F` on that hostname to sign in.

## try the local stack

With Docker running:

```sh
mise exec -- task local:up
mise exec -- task local:trust
mise exec -- task local:login
mise exec -- task local:tnl -- team current
```

`local:trust` adds development certificates to the macOS login keychain.
State lives in `.local/`. `local:down` stops the stack and keeps its data;
`local:reset` removes the data, containers, volumes, and local trust.

## build packages

```sh
mise exec -- task package
```

This builds and checks native archives, npm packages, and Python wheels.
The npm step lints the packed launcher with `publint`, then installs the tarballs
with npm and pnpm to check the CLI and SDK.
All include `LICENSE`, `NOTICE`, and `THIRD_PARTY_LICENSES.txt`. Add dependency
licenses only to `THIRD_PARTY_LICENSES.txt`.

For publishing, use the [release skill](.opencode/skills/release/SKILL.md).

## send a pull request

Open a PR for each change. Use semantic commit messages and a title such as
`fix: reconnect after a relay restart`. Explain what changes, why, and which
checks passed.
