import type { Context, RefCallback as PreactRefCallback, VNode, ComponentType } from "preact";
import type { ElementType, ElementRef, lazy } from "preact/compat";
import type { FunctionComponent } from "preact";
import "preact/compat";

declare module "preact/compat" {
  // react-query names the provider type; preact exposes it through Context.
  export type Provider<T> = Context<T>["Provider"];
  export type RefCallback<T> = PreactRefCallback<T>;
  export type ComponentRef<T extends ElementType> = ElementRef<T>;
  export type ReactPortal = VNode;
  export type JSXElementConstructor<P> = ComponentType<P>;
  export type FunctionComponentElement<P> = VNode<P> & { type: FunctionComponent<P> };
  export type LazyExoticComponent<T> = ReturnType<typeof lazy<T>>;
}

declare module "preact" {
  // ReactElement names the element type separately; preact keeps it
  // on VNode.type. accept that optional type argument without changing runtime.
  interface VNode<P = {}, _T = unknown> {}
}
