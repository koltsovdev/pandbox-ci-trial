import { useState } from "react";
import { api } from "../../api";
import { Button } from "../../ui/Button";
import { useDateTime } from "../../ui/DateTime";
import { isAuthInterruption } from "../auth/authOutcome";
import type { StorageView } from "./types";

export function DiskMeasurement({ storage, onStorageChange }: {
  storage?: StorageView;
  onStorageChange(view: StorageView): void;
}) {
  const refresh = storage?.refresh;
  const breakdown = storage?.breakdown;
  const { formatDateTime } = useDateTime();
  const { measure, requesting, failed } = useStorageMeasurement(refresh, onStorageChange);

  return (
    <>
      <header className="statistics-breakdown-heading">
        <h3>Disk breakdown</h3>
        <Button variant="secondary" appearance="compact" disabled={requesting || refresh?.pending} onClick={() => void measure()}>Measure now</Button>
      </header>
      {breakdown && <p className="statistics-stream-status">Measured {formatDateTime(breakdown.observed_at)}{storage?.breakdown_stale ? " · may be out of date" : ""}</p>}
      <div className="statistics-stream-status" role="status"><MeasurementStatus refresh={refresh} failed={failed} /></div>
    </>
  );
}

function useStorageMeasurement(refresh: StorageView["refresh"] | undefined, onStorageChange: (view: StorageView) => void) {
  const [failedRevision, setFailedRevision] = useState<number>();
  const [requesting, setRequesting] = useState(false);
  const revision = refresh?.requested_revision ?? 0;
  async function measure() {
    setRequesting(true);
    setFailedRevision(undefined);
    try {
      onStorageChange(await api.measureStorage());
    } catch (reason) {
      if (!isAuthInterruption(reason)) setFailedRevision(revision);
    } finally {
      setRequesting(false);
    }
  }
  return { measure, requesting, failed: failedRevision === revision };
}

function MeasurementStatus({ refresh, failed }: { refresh?: StorageView["refresh"]; failed: boolean }) {
  const { formatDateTime } = useDateTime();
  if (refresh?.state === "measuring") return "Measuring disk usage…";
  if (refresh?.pending) return (
    <>Queued{refresh.requested_at ? ` ${formatDateTime(refresh.requested_at)}` : ""} · {queueReason(refresh.reason)}.
      {refresh.not_before && ` Earliest start ${formatDateTime(refresh.not_before)}.`}</>
  );
  if (failed) return "Couldn’t queue the measurement.";
  if (refresh?.last_failure) return `Last measurement failed ${formatDateTime(refresh.last_failure.at)}.`;
  return null;
}

function queueReason(reason?: string) {
  switch (reason) {
    case "stabilizing": return "worker is starting up";
    case "cooldown": return "waiting for the pause between measurements";
    case "measurement_in_progress": return "a full measurement is in progress";
    case "sandbox_disk_in_progress": return "a sandbox disk measurement is in progress";
    default: return "waiting for the measurement worker";
  }
}
