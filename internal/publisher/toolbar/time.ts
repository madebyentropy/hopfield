const relative = new Intl.RelativeTimeFormat(undefined, { numeric: "auto", style: "narrow" });
export function relativeTime(at: string): string {
  const seconds = Math.round((Date.parse(at) - Date.now()) / 1000);
  if (Math.abs(seconds) < 60) return "just now";
  if (Math.abs(seconds) < 3600) return relative.format(Math.round(seconds / 60), "minute");
  if (Math.abs(seconds) < 86400) return relative.format(Math.round(seconds / 3600), "hour");
  return relative.format(Math.round(seconds / 86400), "day");
}
