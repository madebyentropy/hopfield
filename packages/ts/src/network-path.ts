/** the accepted public visitor connection carrying this request. */
export interface NetworkPath {
  readonly version?: number;
  readonly ingressId?: string;
  readonly ingressRunId?: string;
  readonly ingressRegion?: string;
  readonly relayServiceId?: string;
  readonly relayId?: string;
  readonly relayRunId?: string;
  readonly relayRegion?: string;
  readonly serviceId?: string;
  readonly serviceRunId?: string;
  readonly publisherConnectionId?: string;
  readonly connectionSlot?: number;
  readonly connectionAssignmentRevision?: string;
  /** actual relay-to-publisher carrier, not a transport preference. */
  readonly publisherTransport?: string;
  readonly visitorConnectionId?: string;
  readonly traceparent?: string;
}

import { requestNetworkPaths } from "./internal/portable/network_path.js";

/**
 * trusted tunnel metadata supplied by the portable publisher runtime.
 * missing metadata stays undefined. HTTP headers never populate this accessor.
 * clones retain the observation; unrelated Requests and native local listeners do not.
 */
export function networkPath(request: Request): NetworkPath | undefined {
  return requestNetworkPaths.get(request);
}
