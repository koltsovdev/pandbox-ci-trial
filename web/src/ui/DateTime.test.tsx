// @vitest-environment jsdom

import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { DateTime, DateTimeProvider, formatDateTime, formatTimeZoneOffset, resolveTimeZoneName, useDateTime } from "./DateTime";

const instant = "2026-11-20T23:10:23.125Z";

it.each([
  ["us/pacific", "America/Los_Angeles"],
  ["europe/kyiv", "Europe/Kyiv"],
  ["Asia/Kathmandu", "Asia/Kathmandu"],
  ["Asia/Kolkata", "Asia/Kolkata"],
  ["Asia/Ho_Chi_Minh", "Asia/Ho_Chi_Minh"],
  ["America/Nuuk", "America/Nuuk"],
  ["localtime", null],
])("resolves a time zone search for %s to %s", (query, expected) => {
  expect(resolveTimeZoneName(query)).toBe(expected);
});

describe("owner time zone formatting", () => {
  it("formats the same instant to the second in two explicit zones", () => {
    expect(formatDateTime(instant, "UTC")).toBe("2026-11-20 23:10:23 UTC");
    expect(formatDateTime(instant, "Europe/Berlin")).toBe("2026-11-21 00:10:23 Europe/Berlin (UTC+01:00)");
    expect(formatDateTime(instant, "Asia/Kathmandu")).toBe("2026-11-21 04:55:23 Asia/Kathmandu (UTC+05:45)");
  });

  it("distinguishes the two instances of the repeated fall-back hour", () => {
    expect(formatDateTime("2026-10-25T00:30:00Z", "Europe/Berlin"))
      .toBe("2026-10-25 02:30:00 Europe/Berlin (UTC+02:00)");
    expect(formatDateTime("2026-10-25T01:30:00Z", "Europe/Berlin"))
      .toBe("2026-10-25 02:30:00 Europe/Berlin (UTC+01:00)");
  });

  it("labels each local calendar day with its Gregorian month across the fall-back boundary", () => {
    const label = (value: string) => formatDateTime(value, "Europe/Berlin", { style: "calendar-day" });
    expect(label("2026-10-24T21:59:00Z")).toBe("Saturday, October 24, 2026");
    expect(label("2026-10-24T22:01:00Z")).toBe("Sunday, October 25, 2026");
    expect(label("2026-02-24T18:00:00Z")).toBe("Tuesday, February 24, 2026");
    expect(label("2026-11-24T18:00:00Z")).toBe("Tuesday, November 24, 2026");
  });
  it("offers date-only and compact chart labels from the same wall clock", () => {
    const ms = Date.parse(instant);
    expect(formatDateTime(ms, "Europe/Berlin", { style: "date" })).toBe("2026-11-21 Europe/Berlin (UTC+01:00)");
    expect(formatDateTime(ms, "Europe/Berlin", { style: "time", seconds: false })).toBe("00:10 Europe/Berlin (UTC+01:00)");
    expect(formatDateTime(ms, "Europe/Berlin", { style: "axis" })).toBe("00:10");
    expect(formatTimeZoneOffset("America/New_York", ms)).toBe("UTC-05:00");
  });

  it("shows an unavailable value for unsupported zones, missing data and local clock strings", () => {
    expect(formatDateTime(instant, null)).toBe("—");
    expect(formatDateTime(instant, "Unknown/Zone")).toBe("—");
    expect(formatDateTime(undefined, "UTC")).toBe("—");
    expect(formatDateTime("2026-11-20T23:10:23", "UTC")).toBe("—");
    expect(formatDateTime("invalid", "UTC")).toBe("—");
    expect(formatTimeZoneOffset("Unknown/Zone", instant)).toBeNull();
  });

  it("updates component and hook labels together when the provider confirms a zone", () => {
    function ShortLabel() {
      const { formatDateTime: format } = useDateTime();
      return <span>{format(instant, { style: "axis" })}</span>;
    }
    const labels = (timeZone: string | null) => <DateTimeProvider timeZone={timeZone}>
      <DateTime value={instant} />
      <ShortLabel />
    </DateTimeProvider>;
    const view = render(labels(null));
    expect(screen.getAllByText("—")).toHaveLength(2);
    expect(view.container.querySelector("time")).toBeNull();
    view.rerender(labels("UTC"));
    const time = screen.getByText("2026-11-20 23:10:23 UTC");
    expect(time.getAttribute("datetime")).toBe(instant);
    expect(screen.getByText("23:10")).toBeTruthy();
    view.rerender(labels("Europe/Berlin"));
    expect(time.textContent).toBe("2026-11-21 00:10:23 Europe/Berlin (UTC+01:00)");
    expect(screen.getByText("00:10")).toBeTruthy();
  });
});
