// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";

const captured = vi.hoisted(() => ({ props: undefined as any }));

vi.mock("@mantine/charts", () => ({
  LineChart: (props: any) => {
    captured.props = props;
    return <div data-testid="line-chart" />;
  },
}));

import { ProcessChart } from "./ProcessChart";
import { DateTimeProvider } from "./ui/DateTime";

afterEach(() => {
  cleanup();
  captured.props = undefined;
});

it("uses a proportional time axis over the explicit three-hour domain", () => {
  const start = Date.parse("2026-09-15T09:00:00Z");
  const end = Date.parse("2026-09-15T12:00:00Z");
  render(
    <ProcessChart
      windowStart={start}
      windowEnd={end}
      data={[
        { time: start, Processes: 10, Limit: 512 },
        { time: start + 5_000, Processes: 12, Limit: 512 },
        { time: start + 60 * 60 * 1_000, Processes: 20, Limit: 512 },
      ]}
    />,
  );
  expect(captured.props.data.map((point: { time: number }) => point.time)).toEqual([
    start,
    start + 5_000,
    start + 60 * 60 * 1_000,
  ]);
  expect(captured.props.xAxisProps).toMatchObject({
    type: "number",
    scale: "time",
    domain: [start, end],
  });
  expect(captured.props.xAxisProps.tickFormatter(start)).toEqual(
    expect.any(String),
  );
  expect(captured.props.tooltipProps.labelFormatter(start)).toEqual(
    expect.any(String),
  );
});

it("labels compact ticks with a zone legend and disambiguates the tooltip time", () => {
  const before = Date.parse("2026-10-25T00:30:00Z");
  const after = Date.parse("2026-10-25T01:30:00Z");
  render(<DateTimeProvider timeZone="Europe/Berlin"><ProcessChart data={[]} windowStart={before} windowEnd={after} /></DateTimeProvider>);
  expect(captured.props.xAxisProps.tickFormatter(before)).toBe("02:30");
  expect(screen.getByText("Time zone: Europe/Berlin")).toBeTruthy();
  expect(captured.props.tooltipProps.labelFormatter(before)).toBe("02:30:00 Europe/Berlin (UTC+02:00)");
  expect(captured.props.tooltipProps.labelFormatter(after)).toBe("02:30:00 Europe/Berlin (UTC+01:00)");
});
