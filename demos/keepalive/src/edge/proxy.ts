import { parseMessage, type GossipMessage } from "../peers/gossip.ts";
import { PEERS_PATH, SHARED_HOST, hostIdentity } from "../peers/host.ts";
import { MAX_MESSAGE_BYTES } from "../peers/report.ts";
import { contentType, readAssetResponse, readJSON, type Release } from "../release.ts";
import { NO_HOST_HEADER, PEER_DISCOVERY_MS, TransportFailure } from "../network.ts";
import { rayID, upstreamFailure } from "./upstream.ts";
import {
  PATH_CHECK,
  PATH_BYTES,
  validPathChallenge,
  parsePathObservation,
  observePath,
} from "../path.ts";
import { pagePathTiming } from "../path-display.ts";

export function siteHeaders(type = "application/octet-stream") {
  return {
    // do not let the edge inject scripts or change the checked response bytes.
    "Cache-Control": "no-store, no-transform",
    "Content-Type": type,
    "X-Content-Type-Options": "nosniff",
    "Referrer-Policy": "no-referrer",
    "Content-Security-Policy":
      "default-src 'none'; script-src 'self' 'wasm-unsafe-eval'; worker-src blob:; " +
      "style-src 'self'; font-src 'self'; img-src 'self'; connect-src https: wss: 'self'; " +
      "frame-ancestors 'none'; base-uri 'none'; form-action 'none'",
  };
}

function unavailable(discoveredNoHost = false) {
  // keep empty navigations from becoming downloads in Safari.
  return new Response(null, {
    status: 503,
    headers: {
      ...siteHeaders("text/html; charset=utf-8"),
      ...(discoveredNoHost ? { [NO_HOST_HEADER]: "1" } : {}),
    },
  });
}

const ATTEMPTS = 3;
const ALTERNATE_AFTER_MS = 2_000;
const REFRESH_MS = 10_000;
const STALE_MS = 60_000;
const COOLDOWN_MS = 5_000;
const MAX_KNOWN_HOSTS = 5_000;
const ASSET_SEARCH_MS = 20_000;
const ASSET_READ_MS = 6_000;
const TRACE_BURST = 8;

type Retain = (work: Promise<void>) => void;
type Candidate = {
  runID: string;
  name: string | undefined;
  run: bigint;
  sequence: number;
  seenAt: number;
  endsAt: number;
  retryAt: number;
  stopped: boolean;
};

type ProxyAttempt = {
  kind: "asset" | "discovery";
  host: string | null;
  status: number | null;
  outcome:
    | "ok"
    | "header_timeout"
    | "deadline_or_canceled"
    | "transport_error"
    | "upstream_status"
    | "invalid_response";
  headerBudgetMs: number | null;
  headersMs: number | null;
  phase: "headers" | "body_or_validation" | "complete";
  bodyOrValidationMs: number | null;
  searchBudgetLeftMs: number;
  elapsedMs: number;
  upstream?: Awaited<ReturnType<typeof upstreamFailure>>;
};

type FileSelection = {
  knownHosts: number;
  eligibleHosts: number;
  attempts: ProxyAttempt[];
  searchEndsAt: number;
  result: "served" | "visitor_canceled" | "search_deadline" | "no_candidate" | "attempts_exhausted";
};

type FileTrace = Omit<FileSelection, "searchEndsAt"> & {
  ray: string | null;
  asset: string;
  status: number;
  elapsedMs: number;
  canceled: boolean;
  discoveryMs: number;
  suppressed: number;
};

export function createProxy(
  release: Release,
  fetchHost = fetch,
  reportFile?: (trace: FileTrace) => void,
) {
  const assets = new Map(release.assets.map((asset) => [asset.path, asset]));
  const known = new Map<string, Candidate>();
  let cursor = Math.floor(Math.random() * MAX_KNOWN_HOSTS);
  let refreshCursor = cursor;
  let refreshAt = 0;
  let refreshing = false;
  let audience: { until: number; message: GossipMessage } | undefined;
  let liveRevision = 0;
  let outageRevision = 0;
  let traceTokens = TRACE_BURST;
  let traceUpdated = performance.now();
  let traceSuppressed = 0;

  function takeFileTrace() {
    const now = performance.now();
    traceTokens = Math.min(TRACE_BURST, traceTokens + (now - traceUpdated) / 1000);
    traceUpdated = now;
    if (traceTokens < 1) {
      traceSuppressed++;
      return undefined;
    }
    traceTokens--;
    const count = traceSuppressed;
    traceSuppressed = 0;
    return count;
  }

  function remember(message: GossipMessage, now: number) {
    for (const host of [message.from, ...message.changes]) {
      const current = known.get(host.origin);
      const run = BigInt(host.runNumber);
      if (
        current !== undefined &&
        (run < current.run ||
          (run === current.run && (current.stopped || host.seq <= current.sequence)))
      ) {
        continue;
      }
      if (known.size < MAX_KNOWN_HOSTS || current !== undefined)
        known.set(host.origin, {
          runID: host.runID,
          name: host.name,
          run,
          sequence: host.seq,
          seenAt: Math.max(
            current?.run === run ? current.seenAt : 0,
            Math.min(now, host.reportedAt),
          ),
          endsAt: host.endsAt ?? Infinity,
          retryAt: current?.run === run ? current.retryAt : 0,
          stopped: host.left,
        });
    }
  }

  function candidates(now: number) {
    const origins: string[] = [];
    for (const [origin, host] of known) {
      if (host.endsAt <= now || host.seenAt + STALE_MS <= now) known.delete(origin);
      else if (!host.stopped && host.retryAt <= now) origins.push(origin);
    }
    return origins;
  }

  async function get<T>(
    origin: string,
    path: string,
    signal: AbortSignal,
    check: (response: Response) => Promise<T>,
    headerBudget?: number,
    selection?: FileSelection,
  ) {
    let response: Response | undefined;
    let target: URL | undefined;
    const started = selection === undefined ? undefined : performance.now();
    let headersMs: number | null = null;
    let outcome: ProxyAttempt["outcome"] = "invalid_response";
    let upstream: ProxyAttempt["upstream"];
    const headers = new AbortController();
    try {
      const timer =
        headerBudget === undefined ? undefined : setTimeout(() => headers.abort(), headerBudget);
      try {
        target = new URL(path, origin);
        response = await fetchHost(target, {
          cache: "no-store",
          credentials: "omit",
          redirect: "manual",
          signal: timer === undefined ? signal : AbortSignal.any([signal, headers.signal]),
        });
      } finally {
        clearTimeout(timer);
      }
      if (started !== undefined) headersMs = Math.round(performance.now() - started);
      if (selection && response.status >= 500) {
        outcome = "upstream_status";
        upstream = await upstreamFailure(response, signal);
        return undefined;
      }
      const value = await check(response);
      signal.throwIfAborted();
      if (value !== undefined) outcome = "ok";
      return value;
    } catch (error) {
      if (selection) {
        if (signal.aborted) outcome = "deadline_or_canceled";
        else if (headers.signal.aborted) outcome = "header_timeout";
        else if (response === undefined || error instanceof TransportFailure)
          outcome = "transport_error";
        else if (response.status !== 200) outcome = "upstream_status";
      }
      return undefined;
    } finally {
      if (started !== undefined && selection) {
        const elapsedMs = Math.round(performance.now() - started);
        selection.attempts.push({
          kind: path === PEERS_PATH ? "discovery" : "asset",
          host: target?.hostname ?? null,
          status: response?.status ?? null,
          outcome,
          headerBudgetMs: headerBudget ?? null,
          headersMs,
          phase:
            outcome === "ok" ? "complete" : headersMs === null ? "headers" : "body_or_validation",
          bodyOrValidationMs: headersMs === null ? null : Math.max(0, elapsedMs - headersMs),
          searchBudgetLeftMs: Math.max(0, Math.round(selection.searchEndsAt - started)),
          elapsedMs,
          ...(upstream === undefined ? {} : { upstream }),
        });
      }
      if (response?.bodyUsed === false) await response.body?.cancel().catch(() => {});
    }
  }

  async function probe(
    origin: string,
    shared: boolean,
    parent?: AbortSignal,
    selection?: FileSelection,
  ) {
    const revision = outageRevision;
    const timeout = AbortSignal.timeout(3_000);
    const signal = parent === undefined ? timeout : AbortSignal.any([parent, timeout]);
    return get(
      origin,
      PEERS_PATH,
      signal,
      async (response) => {
        const body = await readJSON(response, MAX_MESSAGE_BYTES, signal);
        const now = Date.now();
        const message = parseMessage(body, release.id, now);
        if (message === undefined || (!shared && origin !== message.from.origin)) return undefined;
        if (revision === outageRevision) remember(message, now);
        if (message.from.left || (message.from.endsAt ?? Infinity) <= now) return undefined;
        if (revision !== outageRevision) return message;
        liveRevision++;
        const current = known.get(message.from.origin);
        if (
          current?.run === BigInt(message.from.runNumber) &&
          current.sequence === message.from.seq
        ) {
          current.retryAt = 0;
          if (message.audience !== undefined)
            audience = { until: Math.min(now, message.from.reportedAt) + STALE_MS, message };
        }
        return message;
      },
      undefined,
      selection,
    );
  }

  function refresh(origins: string[], retain?: Retain) {
    const now = Date.now();
    if (retain === undefined || refreshing || now < refreshAt) return;
    const origin = origins[refreshCursor % origins.length];
    if (origin === undefined) return;
    refreshCursor++;
    refreshing = true;
    refreshAt = now + REFRESH_MS + Math.floor(Math.random() * 2_000);
    // only share the resulting data across requests, not a fetch owned by one request.
    retain(
      probe(origin, false)
        .then((message) => {
          if (message === undefined) coolDown(origin);
        })
        .finally(() => {
          refreshing = false;
        }),
    );
  }

  function coolDown(origin: string) {
    const host = known.get(origin);
    if (host !== undefined) host.retryAt = Date.now() + COOLDOWN_MS;
  }

  async function fromHost(
    request: Request,
    sharedHost: string,
    retain: Retain | undefined,
    read: (
      origin: string,
      signal: AbortSignal,
      alternate: boolean,
    ) => Promise<Response | undefined>,
    discover?: (message: GossipMessage) => Response,
    selection?: FileSelection,
  ): Promise<Response> {
    const searchMs = discover === undefined ? ASSET_SEARCH_MS : PEER_DISCOVERY_MS;
    if (selection) selection.searchEndsAt = performance.now() + searchMs;
    const deadline = AbortSignal.any([request.signal, AbortSignal.timeout(searchMs)]);
    const revision = liveRevision;
    let discovered = false;
    const attempted = new Set<string>();
    const initial = candidates(Date.now());
    if (selection) {
      selection.knownHosts = known.size;
      selection.eligibleHosts = initial.length;
    }
    refresh(initial, retain);
    const attempt = async (origin: string, signal: AbortSignal, alternate: boolean) => {
      const response = await read(origin, signal, alternate);
      if (response === undefined && !signal.aborted) coolDown(origin);
      return response;
    };
    const readAvailable = async (origin: string, alternate: boolean) => {
      if (discover !== undefined || !alternate) return attempt(origin, deadline, alternate);
      const pending = new Map<
        string,
        {
          lifetime: AbortController;
          work: Promise<{ origin: string; response: Response | undefined }>;
        }
      >();
      const launch = (origin: string, alternate: boolean) => {
        const lifetime = new AbortController();
        const signal = AbortSignal.any([deadline, lifetime.signal]);
        const work = attempt(origin, signal, alternate).then((response) => ({ origin, response }));
        const active = { origin, lifetime, work };
        pending.set(origin, active);
        return active;
      };
      const first = launch(origin, alternate);
      const all = [first];
      let timer: ReturnType<typeof setTimeout> | undefined;
      let winner: Response | undefined;
      let winnerOrigin: string | undefined;
      const failures: unknown[] = [];
      try {
        const next = Symbol();
        const result = await Promise.race([
          first.work,
          new Promise<typeof next>((resolve) => {
            timer = setTimeout(() => resolve(next), ALTERNATE_AFTER_MS);
          }),
        ]);
        if (result !== next) {
          winner = result.response;
          if (winner !== undefined) winnerOrigin = result.origin;
        } else {
          const origins = candidates(Date.now()).filter((value) => !attempted.has(value));
          const backup = origins[cursor % origins.length];
          if (backup !== undefined && attempted.size < ATTEMPTS && !deadline.aborted) {
            attempted.add(backup);
            // only verified, complete files race. keep the first host's original
            // read budget in case the other host is unavailable too.
            all.push(launch(backup, false));
          }
          while (pending.size > 0) {
            const result = await Promise.race([...pending.values()].map(({ work }) => work));
            pending.delete(result.origin);
            if (result.response !== undefined) {
              winner = result.response;
              winnerOrigin = result.origin;
              break;
            }
          }
        }
      } catch (error) {
        failures.push(error);
      } finally {
        clearTimeout(timer);
        for (const { origin, lifetime } of all) if (origin !== winnerOrigin) lifetime.abort();
        // the request owns both reads, including the discarded response.
        for (const result of await Promise.allSettled(all.map(({ work }) => work))) {
          if (result.status === "rejected") failures.push(result.reason);
          else if (result.value.response !== undefined && result.value.response !== winner) {
            try {
              await result.value.response.body?.cancel();
            } catch (error) {
              failures.push(error);
            }
          } else if (
            result.value.response === undefined &&
            winner !== undefined &&
            !deadline.aborted
          )
            coolDown(result.value.origin);
        }
      }
      if (failures.length > 0)
        throw new AggregateError([...new Set(failures)], "Could not finish alternate host reads.");
      return winner;
    };
    while (attempted.size < ATTEMPTS && !deadline.aborted) {
      let origins = candidates(Date.now()).filter((origin) => !attempted.has(origin));
      let origin = origins[cursor % origins.length];
      // after two cached aliases fail, use the remaining attempt on a host
      // answering the shared address. the roster may lag behind a turnover.
      if (!discovered && (origin === undefined || attempted.size === ATTEMPTS - 1)) {
        discovered = true;
        const message = await probe(sharedHost, true, deadline, selection);
        if (message !== undefined && discover !== undefined) return discover(message);
        origins = candidates(Date.now()).filter((value) => !attempted.has(value));
        origin =
          attempted.size > 0 && message !== undefined && origins.includes(message.from.origin)
            ? message.from.origin
            : origins[cursor % origins.length];
      }
      if (origin === undefined || deadline.aborted) break;
      // pick the starting position synchronously so concurrent requests rotate too.
      if (attempted.size === 0) cursor++;
      attempted.add(origin);
      const response = await readAvailable(origin, attempted.size < ATTEMPTS && origins.length > 1);
      if (response !== undefined) {
        if (selection) selection.result = "served";
        return response;
      }
    }
    // a newer successful probe wins over an overlapping failed search.
    const noHost =
      discover !== undefined && discovered && !deadline.aborted && revision === liveRevision;
    if (noHost) {
      audience = undefined;
      outageRevision++;
    }
    if (selection) {
      selection.result = request.signal.aborted
        ? "visitor_canceled"
        : deadline.aborted
          ? "search_deadline"
          : attempted.size >= ATTEMPTS
            ? "attempts_exhausted"
            : "no_candidate";
    }
    return unavailable(noHost);
  }

  return {
    async path(request: Request, sharedHost = SHARED_HOST) {
      const params = new URL(request.url).searchParams;
      const challenge = params.get("challenge");
      if (request.method !== "GET" || params.size !== 1 || !validPathChallenge(challenge))
        return new Response(null, { status: 400 });
      const started = performance.now();
      const edge = request.headers.get("CF-Ray")?.split("-").at(-1) ?? "";
      let attempts = 0;
      const lifetime = AbortSignal.any([request.signal, AbortSignal.timeout(6_000)]);
      const response = await fromHost(
        new Request(request, { signal: lifetime }),
        sharedHost,
        undefined,
        async (origin, parent) => {
          attempts++;
          const runID = known.get(origin)?.runID;
          const signal = AbortSignal.any([parent, AbortSignal.timeout(2_000)]);
          return get(origin, `${PATH_CHECK}?challenge=${challenge}`, signal, async (upstream) => {
            const parsed = parsePathObservation(await readJSON(upstream, PATH_BYTES, signal));
            if (
              !parsed ||
              parsed.challenge !== challenge ||
              parsed.releaseID !== release.id ||
              parsed.runID !== runID
            )
              return undefined;
            return Response.json(
              {
                path: parsed,
                host: new URL(origin).hostname,
                edge: /^[A-Z]{3}$/.test(edge) ? edge : null,
                attempts,
                elapsedMs: Math.round(performance.now() - started),
              },
              { headers: siteHeaders("application/json") },
            );
          });
        },
      );
      return response;
    },
    audience(request: Request, retain: Retain) {
      if (request.method !== "GET" || new URL(request.url).search !== "")
        return new Response(null, { status: 404 });
      const now = Date.now();
      // share only a bounded observation. a crowd reading it must not send a
      // probe per tab, or keep reporting an old audience after the host stops.
      if (!refreshing && now >= refreshAt) refresh(candidates(now), retain);
      const message = audience?.message;
      const host = message && known.get(message.from.origin);
      if (
        !audience ||
        now >= audience.until ||
        !message?.audience ||
        !host ||
        host.stopped ||
        host.run !== BigInt(message.from.runNumber) ||
        host.endsAt <= now ||
        host.retryAt > now
      )
        return new Response(null, { status: 204, headers: siteHeaders("application/json") });
      return Response.json(
        {
          ...message.audience,
          releaseID: release.id,
          startedAt: message.startedAt,
          host: hostIdentity(message.from),
        },
        { headers: siteHeaders("application/json") },
      );
    },
    async file(request: Request, sharedHost = SHARED_HOST, retain?: Retain) {
      const { pathname, search } = new URL(request.url);
      const asset = assets.get(pathname === "/" ? "/index.html" : pathname);
      if (
        request.method !== "GET" ||
        search !== "" ||
        asset === undefined ||
        pathname.startsWith("/hosting/")
      ) {
        return new Response(null, { status: 404 });
      }
      const started = reportFile === undefined ? undefined : performance.now();
      const selection: FileSelection | undefined =
        started === undefined
          ? undefined
          : {
              knownHosts: 0,
              eligibleHosts: 0,
              attempts: [],
              searchEndsAt: 0,
              result: "no_candidate",
            };
      const read = (origin: string, deadline: AbortSignal, alternate: boolean) => {
        const signal = AbortSignal.any([deadline, AbortSignal.timeout(ASSET_READ_MS)]);
        const selected = known.get(origin);
        return get(
          origin,
          asset.path,
          signal,
          async (response) => {
            const bytes = await readAssetResponse(asset, response, signal);
            signal.throwIfAborted();
            if (selected !== undefined && known.get(origin) === selected)
              selected.seenAt = Date.now();
            const headers = new Headers(siteHeaders(contentType(asset.path)));
            if (asset.path === "/index.html" && selected !== undefined) {
              const path = observePath(
                response.headers,
                release.id,
                selected.runID,
                crypto.randomUUID(),
              );
              headers.set(
                "Server-Timing",
                pagePathTiming(
                  path,
                  request.headers.get("CF-Ray")?.split("-").at(-1) ?? null,
                  response.headers.get("Tnl-Service-Run-Id") === selected.runID
                    ? selected.name
                    : undefined,
                ),
              );
            }
            return new Response(bytes, { headers });
          },
          alternate ? ALTERNATE_AFTER_MS : undefined,
          selection,
        );
      };
      const response = await fromHost(request, sharedHost, retain, read, undefined, selection);
      if (
        started !== undefined &&
        selection &&
        (response.status !== 200 || selection.attempts.some((attempt) => attempt.outcome !== "ok"))
      ) {
        const suppressed = takeFileTrace();
        if (suppressed === undefined) return response;
        reportFile?.({
          knownHosts: selection.knownHosts,
          eligibleHosts: selection.eligibleHosts,
          attempts: selection.attempts,
          result: selection.result,
          discoveryMs:
            selection.attempts.find((attempt) => attempt.kind === "discovery")?.elapsedMs ?? 0,
          suppressed,
          ray: rayID(request.headers.get("CF-Ray")),
          asset: asset.path,
          status: response.status,
          elapsedMs: Math.round(performance.now() - started),
          canceled: request.signal.aborted,
        });
      }
      return response;
    },
    peers(request: Request, sharedHost = SHARED_HOST, retain?: Retain) {
      if (request.method !== "GET" || new URL(request.url).search !== "") {
        return new Response(null, { status: 404 });
      }
      const respond = (message: GossipMessage) =>
        Response.json(message, { headers: siteHeaders("application/json") });
      return fromHost(
        request,
        sharedHost,
        retain,
        async (origin, deadline) => {
          const message = await probe(origin, false, deadline);
          return message === undefined ? undefined : respond(message);
        },
        respond,
      );
    },
  };
}
