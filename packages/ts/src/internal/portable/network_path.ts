import type { NetworkPath } from "../../network-path.js";

export const requestNetworkPaths = new WeakMap<Request, NetworkPath>();

// portable host data is descriptive, not admission. keep recognized values even when
// another field is missing, new, or has an unsupported type.
export function attachNetworkPath(request: Request, raw: unknown): void {
  if (typeof raw !== "object" || raw === null || Array.isArray(raw)) return;
  const value = raw as Record<string, unknown>;
  const fields = [
    ["ingress_id", "ingressId"],
    ["ingress_run_id", "ingressRunId"],
    ["ingress_region", "ingressRegion"],
    ["relay_service_id", "relayServiceId"],
    ["relay_id", "relayId"],
    ["relay_run_id", "relayRunId"],
    ["relay_region", "relayRegion"],
    ["service_id", "serviceId"],
    ["service_run_id", "serviceRunId"],
    ["publisher_connection_id", "publisherConnectionId"],
    ["visitor_connection_id", "visitorConnectionId"],
    ["connection_assignment_revision", "connectionAssignmentRevision"],
    ["publisher_transport", "publisherTransport"],
    ["traceparent", "traceparent"],
  ] as const;
  const path: { -readonly [K in keyof NetworkPath]: NetworkPath[K] } = {};
  for (const [wire, field] of fields) {
    const text = value[wire];
    if (typeof text === "string" && text !== "") path[field] = text;
  }
  for (const [wire, field] of [
    ["version", "version"],
    ["connection_slot", "connectionSlot"],
  ] as const) {
    const number = value[wire];
    if (typeof number === "number" && Number.isFinite(number)) path[field] = number;
  }
  requestNetworkPaths.set(request, Object.freeze(path));
}
