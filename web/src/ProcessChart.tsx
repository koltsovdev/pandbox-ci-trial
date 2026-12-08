import { LineChart } from "@mantine/charts";
import { useDateTime } from "./ui/DateTime";

export type ProcessChartPoint = {
  time: number;
  Processes: number | null;
  Limit: number | null;
};

export function ProcessChart({
  data,
  windowStart,
  windowEnd,
}: {
  data: ProcessChartPoint[];
  windowStart: number;
  windowEnd: number;
}) {
  const { timeZone, formatDateTime } = useDateTime();
  return (
    <>
      <LineChart
        h={240}
        data={data}
        dataKey="time"
        series={[
          { name: "Processes", color: "var(--color-chart-ram)" },
          { name: "Limit", color: "var(--color-secondary)", strokeDasharray: "6 4" },
        ]}
        curveType="linear"
        connectNulls={false}
        withLegend
        unit=""
        xAxisProps={{
          type: "number",
          scale: "time",
          domain: [windowStart, windowEnd],
          tickFormatter: (value) => formatDateTime(Number(value), { style: "axis" }),
        }}
        tooltipProps={{
          labelFormatter: (value) => formatDateTime(Number(value), { style: "time" }),
        }}
      />
      {timeZone && <small>Time zone: {timeZone}</small>}
    </>
  );
}
