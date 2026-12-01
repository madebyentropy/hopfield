import * as Primitive from "@radix-ui/react-popover";
import * as Dialog from "@radix-ui/react-dialog";
import { X } from "lucide-preact";
import { useEffect, useRef, useState } from "preact/hooks";
import type { ComponentChildren } from "preact";
import { restoreAnchor, supportedAnchor, type ResolvedAnchor } from "./anchors.ts";
import type { AnchorData } from "./model.ts";

export function Popover({
  document,
  anchor,
  fallback,
  title,
  close,
  children,
}: {
  document: Document;
  anchor?: AnchorData | undefined;
  fallback: Element;
  title: string;
  close: () => void;
  children: ComponentChildren;
}) {
  const [mobile, setMobile] = useState(
    () => document.defaultView?.matchMedia?.("(max-width: 600px)").matches ?? false,
  );
  const cached = useRef<ResolvedAnchor | undefined>(undefined);
  const previousAnchor = useRef(anchor);
  if (previousAnchor.current !== anchor) {
    previousAnchor.current = anchor;
    cached.current = undefined;
  }
  const reference = useRef({
    getBoundingClientRect: (): DOMRect => fallback.getBoundingClientRect(),
  });
  const returnFocus = useRef(
    anchor
      ? (document.activeElement?.shadowRoot?.activeElement ?? document.activeElement)
      : fallback,
  );
  reference.current.getBoundingClientRect = () => {
    const current = supportedAnchor(anchor);
    const restored = current ? restoreAnchor(document, current, cached.current) : undefined;
    if (!restored) return fallback.getBoundingClientRect();
    cached.current = restored;
    const range = restored.range?.getClientRects()[0];
    if (range) return range;
    const rect = restored.element.getBoundingClientRect();
    return new DOMRect(
      rect.left + (current?.x ?? 0) * rect.width,
      rect.top + (current?.y ?? 0) * rect.height,
      1,
      1,
    );
  };
  useEffect(() => {
    const media = document.defaultView?.matchMedia?.("(max-width: 600px)");
    const changed = () => setMobile(media?.matches ?? false);
    media?.addEventListener("change", changed);
    return () => media?.removeEventListener("change", changed);
  }, [document]);
  const restoreFocus = (event: Event) => {
    event.preventDefault();
    // an account change or menu handoff may already have opened another surface.
    const root = fallback.getRootNode();
    if (
      (root instanceof Document || root instanceof ShadowRoot) &&
      root.querySelector('[role="menu"], [role="dialog"]')
    )
      return;
    const previous = returnFocus.current;
    if (previous instanceof HTMLElement && previous.isConnected) previous.focus();
    else if (fallback instanceof HTMLElement) fallback.focus();
  };
  const header = (
    <header class="surface-header">
      <span>{title}</span>
      <button type="button" class="icon-button" aria-label="Close feedback" onClick={close}>
        <X size={16} />
      </button>
    </header>
  );
  // content stays in the shadow tree; body portals would lose style isolation.
  if (mobile)
    return (
      <Dialog.Root
        open
        onOpenChange={(open) => {
          if (!open) close();
        }}
      >
        <Dialog.Overlay className="sheet-overlay" />
        <Dialog.Content
          className="sheet surface"
          aria-describedby={undefined}
          onCloseAutoFocus={restoreFocus}
        >
          <Dialog.Title className="sr-only">{title}</Dialog.Title>
          {header}
          <div class="panel-body">{children}</div>
        </Dialog.Content>
      </Dialog.Root>
    );
  return (
    <Primitive.Root
      open
      onOpenChange={(open) => {
        if (!open) close();
      }}
    >
      <Primitive.Anchor virtualRef={reference} />
      <Primitive.Content
        className="popover surface"
        aria-label={title}
        side={anchor ? "right" : "top"}
        align="end"
        sideOffset={12}
        collisionPadding={12}
        updatePositionStrategy="always"
        onCloseAutoFocus={restoreFocus}
      >
        {header}
        <div class="panel-body">{children}</div>
      </Primitive.Content>
    </Primitive.Root>
  );
}
