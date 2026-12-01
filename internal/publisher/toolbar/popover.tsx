import { Popover as Primitive } from "@base-ui/react/popover";
import { Drawer } from "@base-ui/react/drawer";
import { PixelIcon } from "./icon.tsx";
import { useEffect, useRef, useState } from "preact/hooks";
import type { ComponentChildren } from "preact";
import { anchorPoint, restoreAnchor, type ResolvedAnchor } from "./anchors.ts";
import type { Anchor } from "./model.ts";

export function Popover({
  document,
  fallback,
  title,
  close,
  actions,
  back,
  layout = "compact",
  anchor,
  pinId,
  children,
}: {
  document: Document;
  fallback: Element;
  title: string;
  close: () => void;
  actions?: ComponentChildren;
  back?: (() => void) | undefined;
  layout?: "list" | "compact";
  anchor?: Anchor | undefined;
  pinId?: string | undefined;
  children: ComponentChildren;
}) {
  const [mobile, setMobile] = useState(
    () => document.defaultView?.matchMedia?.("(max-width: 600px)").matches ?? false,
  );
  const content = useRef<HTMLDivElement>(null);
  const reference = useRef({
    contextElement: fallback,
    getBoundingClientRect: () => fallback.getBoundingClientRect(),
  });
  const cached = useRef<{ anchor: Anchor; restored: ResolvedAnchor } | undefined>(undefined);
  const pin = () => {
    const root = fallback.getRootNode();
    return pinId && (root instanceof Document || root instanceof ShadowRoot)
      ? root.querySelector<HTMLElement>(`.pin[data-feedback-ids~="${pinId}"]`)
      : null;
  };
  reference.current.getBoundingClientRect = () => {
    const marker = pin();
    if (marker) return marker.getBoundingClientRect();
    if (anchor) {
      const restored = restoreAnchor(
        document,
        anchor,
        cached.current?.anchor === anchor ? cached.current.restored : undefined,
      );
      if (restored) {
        cached.current = { anchor, restored };
        const point = anchorPoint(document, anchor, restored);
        if (point) return new DOMRect(point.x, point.y, 0, 0);
      }
    }
    return fallback.getBoundingClientRect();
  };
  reference.current.contextElement =
    pin() ?? (anchor ? restoreAnchor(document, anchor)?.element : undefined) ?? fallback;
  useEffect(() => {
    const media = document.defaultView?.matchMedia?.("(max-width: 600px)");
    const changed = () => setMobile(media?.matches ?? false);
    media?.addEventListener("change", changed);
    return () => media?.removeEventListener("change", changed);
  }, [document]);
  const restoreFocus = () => {
    const root = fallback.getRootNode();
    if (
      (root instanceof Document || root instanceof ShadowRoot) &&
      root.querySelector('[role="dialog"], .placement-instruction')
    )
      return false;
    const target = pin() ?? fallback;
    return document.getSelection()?.isCollapsed !== false && target instanceof HTMLElement
      ? target
      : false;
  };
  const focusPanel = () =>
    content.current?.querySelector<HTMLElement>("[data-autofocus]") ?? content.current;
  const Close = mobile ? Drawer.Close : Primitive.Close;
  const root = fallback.getRootNode();
  const container = root instanceof ShadowRoot ? root : document.body;
  const header = (
    <header class="surface-header">
      <div class="surface-heading">
        {back && (
          <button
            type="button"
            class="icon-button back-button"
            aria-label="Back to list"
            onClick={back}
          >
            <PixelIcon name="back" />
          </button>
        )}
        <span>{title}</span>
      </div>
      <div class="header-actions">
        {actions}
        <Close className="icon-button" aria-label="Close feedback">
          <PixelIcon name="close" />
        </Close>
      </div>
    </header>
  );
  // content stays in the shadow tree; body portals would lose style isolation.
  if (mobile)
    return (
      <Drawer.Root
        open
        modal={false}
        disablePointerDismissal
        onOpenChange={(open) => {
          if (!open) close();
        }}
      >
        <Drawer.VirtualKeyboardProvider>
          <Drawer.Portal container={container}>
            <Drawer.Viewport className="sheet-viewport">
              <Drawer.Popup
                ref={content}
                className="sheet surface"
                data-layout={layout}
                initialFocus={focusPanel}
                finalFocus={restoreFocus}
              >
                <Drawer.Title className="sr-only">{title}</Drawer.Title>
                {header}
                <div class="panel-body">{children}</div>
              </Drawer.Popup>
            </Drawer.Viewport>
          </Drawer.Portal>
        </Drawer.VirtualKeyboardProvider>
      </Drawer.Root>
    );
  return (
    <Primitive.Root
      open
      onOpenChange={(open, details) => {
        if (open) return;
        // account changes can replace the panel before its close event is delivered.
        if (!content.current?.isConnected) {
          details.cancel();
          return;
        }
        // portaled account actions and annotation navigation belong to feedback.
        if (
          details.reason === "outside-press" &&
          details.event
            .composedPath()
            .some(
              (node) =>
                node instanceof Element && node.matches(".pin, .launcher, .selection-hint, .menu"),
            )
        )
          details.cancel();
        else close();
      }}
    >
      <Primitive.Portal container={container}>
        <Primitive.Positioner
          anchor={reference.current}
          positionMethod="fixed"
          side={anchor || pinId ? "right" : "top"}
          align={anchor || pinId ? "start" : "end"}
          sideOffset={12}
          collisionPadding={12}
        >
          <Primitive.Popup
            ref={content}
            className="popover surface"
            data-layout={layout}
            data-anchored={!!(anchor || pinId)}
            aria-label={title}
            initialFocus={focusPanel}
            finalFocus={restoreFocus}
          >
            {header}
            <div class="panel-body">{children}</div>
          </Primitive.Popup>
        </Primitive.Positioner>
      </Primitive.Portal>
    </Primitive.Root>
  );
}
