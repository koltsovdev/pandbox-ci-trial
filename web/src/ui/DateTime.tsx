import { createContext, useCallback, useContext, type ReactNode } from "react";

export type DateTimeValue = string | number | Date | null | undefined;
export type DateTimeOptions = {
  style?: "date-time" | "date" | "time" | "axis" | "calendar-day";
  seconds?: boolean;
  inlineOffset?: boolean;
  showZone?: boolean;
};

const unavailable = "—";
const DateTimeContext = createContext<string | null>(null);
const formatters = new Map<string, Intl.DateTimeFormat | null>();
const calendarDays = new Map<string, Intl.DateTimeFormat>();
const isoInstant = /^\d{4}-\d{2}-\d{2}(?:T\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:Z|[+-]\d{2}:\d{2}))?$/i;

// Intl can resolve these IANA names to CLDR legacy aliases. Keep the IANA spelling.
const preferredTimeZoneNames = new Map([
  "Africa/Asmara",
  "America/Argentina/Buenos_Aires", "America/Argentina/Catamarca", "America/Argentina/Cordoba",
  "America/Argentina/Jujuy", "America/Argentina/Mendoza", "America/Atikokan",
  "America/Indiana/Indianapolis", "America/Kentucky/Louisville", "America/Nuuk",
  "Asia/Ho_Chi_Minh", "Asia/Kathmandu", "Asia/Kolkata", "Asia/Yangon",
  "Atlantic/Faroe", "Europe/Kyiv", "Pacific/Chuuk", "Pacific/Kanton", "Pacific/Pohnpei",
].map(name => [name.toLowerCase(), name]));

function toInstant(value: DateTimeValue) {
  // A clock time without an offset would be interpreted in the browser zone.
  if (value == null || (typeof value === "string" && !isoInstant.test(value))) return;
  const instant = value instanceof Date ? value : new Date(value);
  if (Number.isFinite(instant.getTime())) return instant;
}

function getFormatter(timeZone: string) {
  const cached = formatters.get(timeZone);
  if (cached !== undefined) return cached;
  let formatter: Intl.DateTimeFormat | null;
  try {
    formatter = new Intl.DateTimeFormat("en-CA-u-ca-iso8601-nu-latn", {
      timeZone,
      year: "numeric",
      month: "2-digit",
      day: "2-digit",
      hour: "2-digit",
      minute: "2-digit",
      second: "2-digit",
      hourCycle: "h23",
    });
  } catch {
    formatter = null;
  }
  formatters.set(timeZone, formatter);
  return formatter;
}

function localParts(instant: Date, timeZone: string) {
  const formatter = getFormatter(timeZone);
  if (formatter) return Object.fromEntries(formatter.formatToParts(instant).map(({ type, value }) => [type, value]));
}

function offsetAt(instant: Date, parts: Record<string, string>) {
  // Interpret the formatted wall clock as UTC to find its difference from the instant.
  const wall = new Date(0);
  wall.setUTCFullYear(Number(parts.year), Number(parts.month) - 1, Number(parts.day));
  wall.setUTCHours(Number(parts.hour), Number(parts.minute), Number(parts.second));
  const offset = wall.getTime() / 1000 - Math.floor(instant.getTime() / 1000);
  const absolute = Math.abs(offset);
  const hours = Math.floor(absolute / 3600);
  const minutes = Math.floor((absolute % 3600) / 60);
  const seconds = absolute % 60;
  const clock = [hours, minutes, ...(seconds ? [seconds] : [])].map(value => String(value).padStart(2, "0")).join(":");
  return `UTC${offset < 0 ? "-" : "+"}${clock}`;
}

export function resolveTimeZoneName(timeZone: string): string | null {
  const preferred = preferredTimeZoneNames.get(timeZone.toLowerCase());
  const resolved = getFormatter(preferred ?? timeZone)?.resolvedOptions().timeZone;
  return resolved ? preferred ?? resolved : null;
}

export function formatTimeZoneOffset(timeZone: string, value: DateTimeValue = Date.now()): string | null {
  const instant = toInstant(value);
  const parts = instant && localParts(instant, timeZone);
  return instant && parts ? offsetAt(instant, parts) : null;
}

function formatInstant(instant: Date, timeZone: string, options: DateTimeOptions) {
  const { style = "date-time", seconds = style !== "axis", inlineOffset = false, showZone = true } = options;
  if (style === "calendar-day") {
    if (!getFormatter(timeZone)) return unavailable;
    let formatter = calendarDays.get(timeZone);
    if (!formatter) {
      formatter = new Intl.DateTimeFormat("en-US", {
        timeZone, calendar: "gregory", numberingSystem: "latn",
        weekday: "long", month: "long", day: "numeric", year: "numeric",
      });
      calendarDays.set(timeZone, formatter);
    }
    // Chromium builds can use different ICU patterns even for the same locale.
    const { weekday, month, day, year } = Object.fromEntries(
      formatter.formatToParts(instant).map(({ type, value }) => [type, value]),
    );
    return `${weekday}, ${month} ${day}, ${year}`;
  }
  const parts = localParts(instant, timeZone);
  if (!parts) return unavailable;
  const clock = `${parts.hour}:${parts.minute}${seconds ? `:${parts.second}` : ""}`;
  if (style === "axis") return clock;
  const date = `${parts.year.padStart(4, "0")}-${parts.month}-${parts.day}`;
  const label = style === "date" ? date : style === "time" ? clock : `${date} ${clock}`;
  if (!showZone) return label;
  if (timeZone === "UTC") return `${label} UTC`;
  const offset = offsetAt(instant, parts);
  return `${label} ${timeZone} ${inlineOffset ? offset : `(${offset})`}`;
}

export function formatDateTime(value: DateTimeValue, timeZone: string | null, options: DateTimeOptions = {}): string {
  const instant = toInstant(value);
  return instant && timeZone ? formatInstant(instant, timeZone, options) : unavailable;
}

export function DateTimeProvider({ timeZone, children }: { timeZone: string | null; children: ReactNode }) {
  return <DateTimeContext.Provider value={timeZone}>{children}</DateTimeContext.Provider>;
}

export function useDateTime(): {
  timeZone: string | null;
  formatDateTime(value: DateTimeValue, options?: DateTimeOptions): string;
} {
  const timeZone = useContext(DateTimeContext);
  const format = useCallback((value: DateTimeValue, options?: DateTimeOptions) =>
    formatDateTime(value, timeZone, options), [timeZone]);
  return { timeZone, formatDateTime: format };
}

export function DateTime({ value, ...options }: DateTimeOptions & { value: DateTimeValue }) {
  const timeZone = useContext(DateTimeContext);
  const instant = toInstant(value);
  if (!instant || !timeZone) return unavailable;
  const label = formatInstant(instant, timeZone, options);
  if (label === unavailable) return unavailable;
  return <time dateTime={instant.toISOString()}>{label}</time>;
}
