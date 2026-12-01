import type { Context, RefCallback as PreactRefCallback, VNode, ComponentType } from "preact";
import type { ElementType, ElementRef } from "preact/compat";
import "preact/compat";

declare module "preact/compat" {
  // react-query names the provider type; preact exposes it through Context.
  export type Provider<T> = Context<T>["Provider"];
  export type RefCallback<T> = PreactRefCallback<T>;
  export type ComponentRef<T extends ElementType> = ElementRef<T>;
  export type ReactPortal = VNode;
  export type JSXElementConstructor<P> = ComponentType<P>;
}

declare module "preact" {
  // radix's ReactElement names the element type separately; preact keeps it
  // on VNode.type. accept that optional type argument without changing runtime.
  interface VNode<P = {}, _T = unknown> {}
}
