import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import { autoUpdate, computePosition, flip, offset, shift } from "@floating-ui/dom";
import { Tooltip } from "@base-ui/react/tooltip";
import type { ComponentChildren } from "preact";
import type { Anchor, Summary } from "./model.ts";
import { anchorPoint, restoreAnchor, supportedAnchor, type ResolvedAnchor } from "./anchors.ts";
import { PixelIcon } from "./icon.tsx";
import { Avatar, CommentMeta } from "./author.tsx";
import { PixelFrame } from "./frame.tsx";

type Location = {
  top: number;
  left: number;
  element: Element;
  changed: boolean;
  text: boolean;
  rectangles: { top: number; left: number; width: number; height: number }[];
};

function Marker({
  position,
  draft,
  children,
}: {
  position: Location;
  draft?: boolean;
  children: ComponentChildren;
}) {
  const marker = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const node = marker.current;
    if (!node) return;
    let disposed = false;
    const reference = {
      contextElement: position.element,
      getBoundingClientRect: () => new DOMRect(position.left, position.top, 0, 0),
    };
    const update = () => {
      void computePosition(reference, node, {
        strategy: "fixed",
        placement: "top-start",
        middleware: [
          offset({ crossAxis: -6 }),
          flip({ padding: 8 }),
          shift({ padding: 8, crossAxis: true }),
        ],
      }).then(({ x, y, placement }) => {
        if (disposed) return;
        node.style.left = x + "px";
        node.style.top = y + "px";
        node.dataset.side = placement.split("-")[0];
      });
    };
    const cleanup = autoUpdate(reference, node, update);
    return () => {
      disposed = true;
      cleanup();
    };
  }, [position]);
  return (
    <div
      ref={marker}
      class={"pin-location" + (draft ? " draft-pin" : "")}
      aria-hidden={draft || undefined}
    >
      {children}
    </div>
  );
}

export function Pins({
  document,
  threads,
  select,
  selectedId,
  draft,
}: {
  document: Document;
  threads: Summary[];
  select: (ids: string[]) => void;
  selectedId?: string | undefined;
  draft?: Anchor | undefined;
}) {
  const cache = useRef(new Map<string, ResolvedAnchor>());
  const layer = useRef<HTMLDivElement>(null);
  const [preview, setPreview] = useState<string>();
  const [positions, setPositions] = useState<(Location & { thread: Summary })[]>([]);
  const [draftPosition, setDraftPosition] = useState<Location>();
  useEffect(() => {
    const window = document.defaultView;
    if (!window) return;
    const ids = new Set(threads.map((thread) => thread.id));
    if (draft) ids.add("draft");
    cache.current.delete("draft");
    for (const id of cache.current.keys()) if (!ids.has(id)) cache.current.delete(id);
    let frame = 0;
    const tracking = new Map<Element, () => void>();
    const update = (): void => {
      frame = 0;
      const elements = new Set<Element>();
      const locate = (id: string, anchor: Anchor): Location | undefined => {
        const restored = restoreAnchor(document, anchor, cache.current.get(id));
        if (!restored) return;
        elements.add(restored.element);
        cache.current.set(id, restored);
        const point = anchorPoint(document, anchor, restored);
        if (!point) return;
        const rect = restored.element.getBoundingClientRect();
        const rectangles = restored.range
          ? Array.from(restored.range.getClientRects())
              .slice(0, 64)
              .map((rect) => ({
                top: rect.top,
                left: rect.left,
                width: rect.width,
                height: rect.height,
              }))
          : anchor.selection
            ? []
            : [{ top: rect.top, left: rect.left, width: rect.width, height: rect.height }];
        return {
          // the stepped tail below the avatar points at the saved location.
          top: point.y,
          left: point.x,
          element: restored.element,
          changed: restored.textChanged,
          text: !!anchor.selection,
          rectangles,
        };
      };
      setPositions(
        threads.flatMap((thread) => {
          const anchor = supportedAnchor(thread.anchor);
          if ((thread.state === "resolved" && thread.id !== selectedId) || !anchor) return [];
          const location = locate(thread.id, anchor);
          return location ? [{ thread, ...location }] : [];
        }),
      );
      setDraftPosition(draft ? locate("draft", draft) : undefined);
      for (const [element, cleanup] of tracking)
        if (!elements.has(element)) {
          cleanup();
          tracking.delete(element);
        }
      if (layer.current)
        for (const element of elements)
          if (!tracking.has(element))
            tracking.set(
              element,
              autoUpdate(element, layer.current, schedule, {
                elementResize: typeof ResizeObserver !== "undefined",
                layoutShift: typeof IntersectionObserver !== "undefined",
              }),
            );
    };
    const schedule = (): void => {
      if (!frame) frame = window.requestAnimationFrame(update);
    };
    const observer = new MutationObserver(schedule);
    observer.observe(document.body, {
      childList: true,
      subtree: true,
      characterData: true,
      attributes: true,
    });
    update();
    return () => {
      observer.disconnect();
      for (const cleanup of tracking.values()) cleanup();
      window.cancelAnimationFrame(frame);
    };
  }, [document, threads, selectedId, draft]);
  const groups: (typeof positions)[] = [];
  for (const position of positions) {
    const overlapping = groups.filter((group) =>
      group.some(
        (other) =>
          Math.abs(other.left - position.left) < 48 && Math.abs(other.top - position.top) < 48,
      ),
    );
    for (const group of overlapping) groups.splice(groups.indexOf(group), 1);
    groups.push([...overlapping.flat(), position]);
  }
  return (
    <div ref={layer} class="annotations">
      {positions.map((position) => (
        <div key={position.thread.id}>
          {(position.text || preview === position.thread.id || selectedId === position.thread.id) &&
            position.rectangles.map((rect, index) => (
              <span
                key={index}
                class={
                  (preview === position.thread.id || selectedId === position.thread.id
                    ? "highlight"
                    : "annotation-underline") + (position.changed ? " changed" : "")
                }
                aria-hidden="true"
                ref={(node) => {
                  if (node) {
                    node.style.top = rect.top + "px";
                    node.style.left = rect.left + "px";
                    node.style.width = rect.width + "px";
                    node.style.height = rect.height + "px";
                  }
                }}
              />
            ))}
        </div>
      ))}
      {groups.map((group) => {
        const position = group[0];
        if (!position) return null;
        const selected = group.some((position) => position.thread.id === selectedId);
        const showing = preview === position.thread.id && !selected;
        const previewId = "preview-" + position.thread.id;
        const root =
          position.element.ownerDocument.querySelector("[data-tnl-feedback]")?.shadowRoot;
        return (
          <Tooltip.Root
            key={position.thread.id}
            open={showing}
            disabled={selected}
            onOpenChange={(open) => {
              setPreview(open ? position.thread.id : undefined);
            }}
          >
            <Marker position={position}>
              <Tooltip.Trigger
                className="pin"
                delay={150}
                closeDelay={100}
                data-feedback-ids={group.map((position) => position.thread.id).join(" ")}
                aria-label={
                  group.length > 1
                    ? `Show ${group.length} comments at this location`
                    : "Show pinned feedback: " + position.thread.report.text
                }
                aria-pressed={selected}
                aria-describedby={showing ? previewId : undefined}
                onClick={() => {
                  setPreview(undefined);
                  select(group.map((position) => position.thread.id));
                }}
              >
                <span class={"pin-mark" + (group.length > 1 ? " pin-stack" : "")}>
                  <PixelFrame />
                  <Avatar author={position.thread.report.author} />
                  {group.length > 1 ? (
                    <span class="pin-count" aria-hidden="true">
                      {group.length}
                    </span>
                  ) : position.thread.state === "resolved" ? (
                    <span class="pin-count">
                      <PixelIcon name="check" />
                    </span>
                  ) : null}
                </span>
              </Tooltip.Trigger>
            </Marker>
            <Tooltip.Portal container={root ?? document.body}>
              <Tooltip.Positioner
                positionMethod="fixed"
                side="right"
                align="start"
                sideOffset={10}
                collisionPadding={12}
              >
                <Tooltip.Popup className="pin-preview surface" role="tooltip" id={previewId}>
                  {group.length > 1 && (
                    <div class="preview-label">{group.length} comments here</div>
                  )}
                  {group.slice(0, 3).map(({ thread }) => (
                    <div class="preview-comment" key={thread.id}>
                      <CommentMeta author={thread.report.author} at={thread.report.created_at} />
                      <p>{thread.report.text}</p>
                    </div>
                  ))}
                  {group.length > 3 && <div class="preview-label">+{group.length - 3} more</div>}
                  {position.changed && (
                    <div class="preview-label">Text changed · original quote saved</div>
                  )}
                </Tooltip.Popup>
              </Tooltip.Positioner>
            </Tooltip.Portal>
          </Tooltip.Root>
        );
      })}
      {draftPosition && (
        <>
          {draftPosition.rectangles.map((rect, index) => (
            <span
              key={index}
              class="highlight"
              aria-hidden="true"
              ref={(node) => {
                if (node) {
                  node.style.top = rect.top + "px";
                  node.style.left = rect.left + "px";
                  node.style.width = rect.width + "px";
                  node.style.height = rect.height + "px";
                }
              }}
            />
          ))}
          <Marker position={draftPosition} draft>
            <span class="pin-mark">
              <PixelFrame />+
            </span>
          </Marker>
        </>
      )}
    </div>
  );
}
