import { h, type ComponentChildren } from "preact";
import { useLayoutEffect, useMemo } from "preact/hooks";
import { createTheme } from "ssr-themes";
import { bindTheme } from "ssr-themes/react";
import { Switch } from "@base-ui/react/switch";

const preferenceKey = "tnl-toolbar-playground-theme";
const theme = createTheme({
  attribute: "data-theme",
  defaultTheme: "system",
  cookie: { name: preferenceKey, path: "/", sameSite: "lax" },
});
const { ThemeProvider, useTheme } = bindTheme(theme);
type Preference = "light" | "dark";

function MigratePreference({ legacy }: { legacy: Preference | undefined }) {
  const { setSelected } = useTheme();
  useLayoutEffect(() => {
    if (!legacy) return;
    // preserve the demo's earlier local-storage preference when moving to cookies.
    setSelected(legacy);
    try {
      localStorage.removeItem(preferenceKey);
    } catch {
      // a stored cookie takes precedence even if local storage cannot be cleared.
    }
  }, [legacy, setSelected]);
  return null;
}

export function ThemeToggle() {
  const { resolved, setSelected } = useTheme();
  return h(
    Switch.Root,
    {
      className: "theme-toggle",
      render: h("button", { type: "button" }),
      nativeButton: true,
      id: "theme-toggle",
      checked: resolved === "dark",
      onCheckedChange: (checked: boolean) => setSelected(checked ? "dark" : "light"),
    },
    "Dark theme",
    h("span", { class: "switch-track", "aria-hidden": "true" }, h(Switch.Thumb, {})),
  );
}

export function ThemeRoot({ children }: { children: ComponentChildren }) {
  const legacy = useMemo(() => {
    if (!theme.parseThemeCookie(document.cookie)) {
      try {
        const saved = localStorage.getItem(preferenceKey);
        if (saved === "light" || saved === "dark") return saved;
      } catch {
        // ssr-themes can still use cookies and the system preference.
      }
    }
    return undefined;
  }, []);
  return h(
    ThemeProvider,
    { initial: legacy ? { selected: legacy, resolved: legacy } : undefined },
    h(MigratePreference, { legacy }),
    children,
  );
}
