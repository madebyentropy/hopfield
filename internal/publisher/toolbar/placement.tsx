import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import { autoUpdate, computePosition, flip, hide, inline, offset, shift } from "@floating-ui/dom";
import { PixelIcon } from "./icon.tsx";
import { capturePoint, captureRange, type AnchorTarget } from "./anchors.ts";

export function Placement({
  document,
  host,
  picked,
}: {
  document: Document;
  host: Element;
  picked: (target: AnchorTarget) => void;
}) {
  const [point, setPoint] = useState<{ x: number; y: number; rect?: DOMRect }>();
  useEffect(() => {
    const window = document.defaultView;
    if (!window) return;
    const move = (event: MouseEvent): void => {
      if (!event.composedPath().includes(host))
        setPoint({
          x: event.clientX,
          y: event.clientY,
          ...(event.target instanceof Element
            ? { rect: event.target.getBoundingClientRect() }
            : {}),
        });
    };
    const click = (event: MouseEvent): void => {
      const selection = document.getSelection();
      if (
        event.composedPath().includes(host) ||
        !(event.target instanceof Element) ||
        (selection && !selection.isCollapsed)
      )
        return;
      event.preventDefault();
      event.stopImmediatePropagation();
      const target = capturePoint(event.target, event.clientX, event.clientY);
      if (target) picked(target);
    };
    window.addEventListener("mousemove", move, true);
    window.addEventListener("click", click, true);
    return () => {
      window.removeEventListener("mousemove", move, true);
      window.removeEventListener("click", click, true);
    };
  }, [document, host, picked]);
  return point ? (
    <>
      {point.rect && (
        <span
          class="highlight"
          aria-hidden="true"
          style={{
            top: point.rect.top,
            left: point.rect.left,
            width: point.rect.width,
            height: point.rect.height,
          }}
        />
      )}
      <span
        class="placement-cursor"
        aria-hidden="true"
        ref={(node) => {
          if (node) {
            node.style.left = point.x + "px";
            node.style.top = point.y + "px";
          }
        }}
      >
        <PixelIcon name="pick" />
      </span>
    </>
  ) : null;
}

export function SelectionHint({
  document,
  host,
  picked,
  selecting,
}: {
  document: Document;
  host: Element;
  picked: (target: AnchorTarget) => void;
  selecting: () => void;
}) {
  const [selection, setSelection] = useState<Range>();
  const hint = useRef<HTMLButtonElement>(null);
  const pressed = useRef<AnchorTarget | undefined>(undefined);
  const callbacks = useRef({ picked, selecting });
  callbacks.current = { picked, selecting };
  useEffect(() => {
    const window = document.defaultView;
    if (!window) return;
    let frame = 0;
    let selecting = false;
    const update = (): void => {
      frame = 0;
      const active = host.shadowRoot?.activeElement ?? document.activeElement;
      if (pressed.current || active?.closest(".selection-hint")) return;
      const current = document.getSelection();
      const range = current?.rangeCount && !current.isCollapsed ? current.getRangeAt(0) : undefined;
      const start = range?.startContainer;
      const end = range?.endContainer;
      const excluded = (node: Node) => {
        const element = node instanceof Element ? node : node.parentElement;
        return (
          node.getRootNode() !== document ||
          host.contains(node) ||
          !!element?.closest("input,textarea,[contenteditable],script,style")
        );
      };
      if (
        !range ||
        !start ||
        !end ||
        excluded(start) ||
        excluded(end) ||
        !range.toString().trim() ||
        range.toString().length > 2000
      ) {
        selecting = false;
        setSelection(undefined);
        return;
      }
      // copying selectors is expensive while native touch handles are moving.
      // retain the range here and capture its exact anchor only when pressed.
      setSelection(range.cloneRange());
      if (!selecting) callbacks.current.selecting();
      selecting = true;
    };
    const schedule = () => {
      if (!frame) frame = window.requestAnimationFrame(update);
    };
    document.addEventListener("selectionchange", schedule);
    update();
    return () => {
      document.removeEventListener("selectionchange", schedule);
      window.cancelAnimationFrame(frame);
    };
  }, [document, host]);
  useLayoutEffect(() => {
    const button = hint.current;
    const contextElement =
      selection?.commonAncestorContainer instanceof Element
        ? selection.commonAncestorContainer
        : selection?.commonAncestorContainer.parentElement;
    if (!selection || !button || !contextElement) return;
    let disposed = false;
    const reference = {
      contextElement,
      getBoundingClientRect: () => selection.getBoundingClientRect(),
      getClientRects: () => selection.getClientRects(),
    };
    const update = () => {
      void computePosition(reference, button, {
        strategy: "fixed",
        placement: "top",
        middleware: [inline(), offset(8), flip({ padding: 12 }), shift({ padding: 12 }), hide()],
      }).then(({ x, y, placement, middlewareData }) => {
        if (disposed) return;
        button.style.left = x + "px";
        button.style.top = y + "px";
        button.style.visibility = middlewareData.hide?.referenceHidden ? "hidden" : "visible";
        button.dataset.side = placement;
      });
    };
    const cleanup = autoUpdate(reference, button, update);
    return () => {
      disposed = true;
      cleanup();
    };
  }, [selection]);
  if (!selection) return null;
  return (
    <button
      type="button"
      ref={hint}
      class="selection-hint"
      aria-label="Comment on selection"
      onPointerDown={(event) => {
        if (event.button !== 0) return;
        // prevent focus and native touch selection from changing the saved range.
        event.preventDefault();
        event.stopPropagation();
        pressed.current = captureRange(document, selection);
      }}
      onPointerCancel={() => {
        pressed.current = undefined;
      }}
      onMouseDown={(event) => event.preventDefault()}
      onClick={(event) => {
        event.preventDefault();
        event.stopPropagation();
        const target = pressed.current ?? captureRange(document, selection);
        pressed.current = undefined;
        if (target) callbacks.current.picked(target);
        setSelection(undefined);
      }}
    >
      <PixelIcon name="comment" />
    </button>
  );
}
