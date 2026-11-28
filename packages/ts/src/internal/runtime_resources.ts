import * as z from "zod";

const count = z.number().int().positive().max(2147483647);

export const connectorResourcesSchema = z.strictObject({
  streams: count.exactOptional(),
  receiveBytes: z.number().int().positive().exactOptional(),
});

export const publisherResourcesSchema = z.strictObject({
  streams: count.max(1048576).exactOptional(),
  connectorPeers: count.exactOptional(),
  connectorWorkers: count.exactOptional(),
  connectorPending: count.exactOptional(),
  httpPending: count.exactOptional(),
  httpPendingRelay: count.exactOptional(),
  httpPendingSource: count.exactOptional(),
  connector: connectorResourcesSchema.exactOptional(),
});

export type ConnectorResources = z.input<typeof connectorResourcesSchema>;
export type PublisherResources = z.input<typeof publisherResourcesSchema>;

export function connectorResourceSelection(value: ConnectorResources) {
  return {
    ...(value.streams === undefined ? {} : { streams: value.streams }),
    ...(value.receiveBytes === undefined ? {} : { receive_bytes: value.receiveBytes }),
  };
}

export function publisherResourceSelection(value: PublisherResources) {
  return {
    ...(value.streams === undefined ? {} : { streams: value.streams }),
    ...(value.connectorPeers === undefined ? {} : { connector_peers: value.connectorPeers }),
    ...(value.connectorWorkers === undefined ? {} : { connector_workers: value.connectorWorkers }),
    ...(value.connectorPending === undefined ? {} : { connector_pending: value.connectorPending }),
    ...(value.httpPending === undefined ? {} : { http_pending: value.httpPending }),
    ...(value.httpPendingRelay === undefined ? {} : { http_pending_relay: value.httpPendingRelay }),
    ...(value.httpPendingSource === undefined
      ? {}
      : { http_pending_source: value.httpPendingSource }),
    ...(value.connector === undefined
      ? {}
      : { connector: connectorResourceSelection(value.connector) }),
  };
}

export function publisherResourceEnvironment(value: PublisherResources): Record<string, string> {
  const result: Record<string, string> = {};
  for (const [name, selected] of Object.entries(publisherResourceSelection(value))) {
    if (typeof selected === "number") {
      result[`TNL_PUBLISHER_${name.toUpperCase()}`] = String(selected);
    } else {
      for (const [part, amount] of Object.entries(selected)) {
        result[`TNL_PUBLISHER_CONNECTOR_${part.toUpperCase()}`] = String(amount);
      }
    }
  }
  return result;
}
