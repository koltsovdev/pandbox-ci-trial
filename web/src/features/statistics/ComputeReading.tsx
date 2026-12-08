import { useEffect, useState } from "react";
import { DateTime } from "../../ui/DateTime";
import { Tooltip } from "../../ui/Tooltip";
import type { MetricCoverage } from "./types";

export type ComputeReadingTime = {
  capturedAt: string;
  serverAt: number;
  receivedAt: number;
};

export function ComputeReading({ value, coverage, timing }: {
  value: string;
  coverage?: MetricCoverage;
  timing: ComputeReadingTime;
}) {
  return (
    <Tooltip label={<CoverageDetails coverage={coverage} timing={timing} />}>
      <strong className="statistics-reading statistics-reading-tooltip" tabIndex={0}>{value}</strong>
    </Tooltip>
  );
}

function CoverageDetails({ coverage, timing }: { coverage?: MetricCoverage; timing: ComputeReadingTime }) {
  const [now, setNow] = useState(() => performance.now());
  useEffect(() => {
    const timer = window.setInterval(() => setNow(performance.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);

  const oldest = oldestObservation(coverage, timing.capturedAt);
  const age = oldest === undefined ? undefined : Math.floor(Math.max(0, timing.serverAt + Math.max(0, now - timing.receivedAt) - oldest) / 1000);
  return (
    <div className="statistics-coverage-tooltip">
      {coverage && coverage.known > 0 && coverage.known < coverage.expected && <div>Partially measured</div>}
      {coverage && <div>{coverage.known} of {coverage.expected} running Docker {coverage.expected === 1 ? "container" : "containers"} measured, including services</div>}
      {coverage?.latest_observed_at ? <div>Latest observation <DateTime value={coverage.latest_observed_at} /></div> :
        <div>Statistics point <DateTime value={timing.capturedAt} /></div>}
      {age !== undefined && <div>Oldest observation <span>{age} s ago</span></div>}
    </div>
  );
}

function oldestObservation(coverage: MetricCoverage | undefined, capturedAt: string) {
  if (coverage?.oldest_observed_at) return Date.parse(coverage.oldest_observed_at);
  if (coverage?.age_seconds !== undefined) return Date.parse(capturedAt) - coverage.age_seconds * 1000;
  return undefined;
}
