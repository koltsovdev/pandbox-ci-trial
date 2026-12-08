import { useState } from "react";
import { ConversationHistoryStorage } from "../../ConversationHistoryStorage";
import { ExecutionOutputStorage } from "../../ExecutionOutputStorage";
import { Disclosure } from "../../ui/Disclosure";
import { useDateTime } from "../../ui/DateTime";
import { DiskMeasurement } from "./DiskMeasurement";
import { attributedText, gib } from "./series";
import type { PreparedImageUsage, Statistics, StorageMeasurement, StorageView } from "./types";

const categories = [
  ["sandboxes", "Sandbox data", "Workspace volumes and writable layers, including retained data."],
  ["images", "Prepared images", "Tool and profile images. Shared layers are included in the Engine's image total."],
  ["tool_units", "Tool installations", "Installed versions shared by sandboxes."],
  ["build_cache", "Build cache", "Cache shared by builds on this Docker Engine."],
  ["database", "Database", "The volume holding Pandbox database data."],
  ["logs", "Logs", "Local diagnostics and container logs where measured."],
] as const;
const items: Record<string, string> = {
  writable_layers: "Writable layers", sandbox_volumes: "Sandbox volumes", container_volumes: "Container volumes",
  volumes_of_deleted_sandboxes: "Retained volumes", prepared_images: "Prepared images", sandbox_images: "Sandbox images",
  engine_build_cache: "Engine cache", database_volume: "Database volume", diagnostics: "Diagnostics", container_logs: "Container logs",
  tool_installations: "Shared tool volumes",
};

export function DiskAccounting({ latest, storage, onStorageChange }: {
  latest?: Statistics;
  storage?: StorageView;
  onStorageChange(view: StorageView): void;
}) {
  const { formatDateTime } = useDateTime();
  const [retained, setRetained] = useState(false);
  const unknown = latest?.unknown_disk_objects ?? 0;
  const breakdown = storage?.breakdown;

  return (
    <aside className="statistics-breakdown" aria-label="Disk accounting">
      <DiskMeasurement storage={storage} onStorageChange={onStorageChange} />
      {categories.map(([id, label, help]) => {
        const category = breakdown?.categories.find(item => item.id === id);
        const parts = category?.items?.filter(item => !item.detail && items[item.id]) ?? [];
        const prepared = id === "images" ? breakdown?.usage?.prepared_images : undefined;
        const preparedItem = id === "images" ? parts.find(item => item.id === "prepared_images") : undefined;
        const value = id === "images" ? preparedImageText(prepared, preparedItem) : measurementText(category);
        return (
          <Disclosure key={id} summary={<AccountingSummary label={label} value={value} />}>
            <p>{help}</p>
            {category?.state === "partial" && id !== "images" && <p>Partially measured.</p>}
            {(prepared || parts.length > 0 || id === "sandboxes" && latest?.sandbox_disk.last_good_at) && (
              <dl>
                {prepared && <>
                  <Measurement label="Image count" value={String(prepared.count)} />
                  {prepared.exclusive_bytes !== undefined && <Measurement label="Exclusive size" value={gib(prepared.exclusive_bytes)} />}
                  {prepared.largest_bytes !== undefined && <Measurement label="Largest image, including shared layers" value={gib(prepared.largest_bytes)} />}
                </>}
                {parts.filter(item => item.id !== "prepared_images").map(item => <Measurement key={item.id} label={items[item.id]} value={measurementText(item)} />)}
                {id === "sandboxes" && latest?.sandbox_disk.last_good_at && (
                  <>
                    <Measurement label="Shared sandbox volumes" value={attributedText(latest.shared_disk)} />
                    <Measurement label="Sandbox disk objects with unknown size" value={String(unknown)} />
                    <Measurement label="Sandbox disk sampled" value={formatDateTime(latest.sandbox_disk.last_good_at)} />
                  </>
                )}
              </dl>
            )}
          </Disclosure>
        );
      })}
      <Disclosure summary={<AccountingSummary label="Retained data" />} onToggle={event => setRetained(event.currentTarget.open)}>
        {retained && <div className="statistics-retained"><ExecutionOutputStorage readOnly /><ConversationHistoryStorage readOnly /></div>}
      </Disclosure>
    </aside>
  );
}

function preparedImageText(usage?: PreparedImageUsage, measurement?: StorageMeasurement) {
  if (usage?.exclusive_bytes !== undefined && usage.count > 0) return `${gib(usage.exclusive_bytes)} exclusive`;
  if (usage?.largest_bytes !== undefined) return `Largest ${gib(usage.largest_bytes)}`;
  if (measurement?.bytes !== undefined) return measurementText(measurement);
  const count = usage?.count ?? measurement?.count;
  return count === undefined ? measurementText(measurement) : `${count} ${count === 1 ? "image" : "images"}`;
}

function AccountingSummary({ label, value }: { label: string; value?: string }) {
  return <summary><span>{label}</span><strong>{value}</strong><span className="statistics-chevron" aria-hidden="true" /></summary>;
}

function Measurement({ label, value }: { label: string; value: string }) {
  return <><dt>{label}</dt><dd>{value}</dd></>;
}

function measurementText(measurement?: StorageMeasurement) {
  if (measurement?.state === "not_stored") return "Not stored";
  if (measurement?.bytes === undefined) return "Not measured";
  return `${measurement.state === "partial" ? "≥ " : ""}${gib(measurement.bytes)}`;
}
