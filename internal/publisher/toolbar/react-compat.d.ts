import type * as Compat from "preact/compat";
import type * as Preact from "preact";

// preact/compat uses `export =`, so its namespace must be forwarded explicitly.
export type {
  AriaAttributes,
  ButtonHTMLAttributes,
  ChangeEvent,
  ChangeEventHandler,
  ComponentClass,
  ComponentProps,
  ComponentPropsWithRef,
  ComponentPropsWithoutRef,
  ComponentRef,
  ComponentType,
  Context,
  CSSProperties,
  Dispatch,
  ElementRef,
  ElementType,
  ErrorInfo,
  EventHandler,
  FC,
  FocusEvent,
  FocusEventHandler,
  FormEvent,
  ForwardedRef,
  ForwardRefExoticComponent,
  FunctionComponent,
  FunctionComponentElement,
  InputHTMLAttributes,
  JSX,
  JSXElementConstructor,
  KeyboardEventHandler,
  LazyExoticComponent,
  MemoExoticComponent,
  MutableRefObject,
  PropsWithChildren,
  PropsWithoutRef,
  Provider,
  ReactElement,
  ReactNode,
  ReactPortal,
  Ref,
  RefAttributes,
  RefCallback,
  RefObject,
  SetStateAction,
  SVGProps,
} from "preact/compat";
export { Component, useEffect } from "preact/compat";

// react libraries use these names and default event targets; runtime events
// still come from preact/compat and the browser.
export type DependencyList = readonly unknown[];
export type AriaRole = Preact.AriaRole;
export type HTMLAttributes<T = Element> = Compat.HTMLAttributes<T & EventTarget>;
export type HTMLProps<T = Element> = HTMLAttributes<T> & Compat.RefAttributes<T>;
export type SyntheticEvent<T = Element, E extends Event = Event> = Preact.TargetedEvent<
  T & EventTarget,
  E
>;
export type MouseEvent<T = Element> = Preact.TargetedMouseEvent<T & EventTarget>;
export type KeyboardEvent<T = Element> = Preact.TargetedKeyboardEvent<T & EventTarget>;
export type PointerEvent<T = Element> = Preact.TargetedPointerEvent<T & EventTarget>;
export type TouchEvent<T = Element> = Preact.TargetedTouchEvent<T & EventTarget>;
export interface NamedExoticComponent<P = {}> {
  (props: P): Preact.VNode | null;
  displayName?: string;
}
