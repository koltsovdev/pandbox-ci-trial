import { SegmentedMeter } from "../../ui/SegmentedMeter";
import { gib } from "./series";
import type { DiskUsage } from "./types";

const diskParts: Record<string, { label: string; color: string }> = {
  sandbox_data: { label: "Sandbox data", color: "var(--color-chart-ram)" },
  tool_units: { label: "Tool installations", color: "var(--statistics-selection-color)" },
  build_cache: { label: "Build cache", color: "var(--color-chart-disk)" },
  prepared_images: { label: "Prepared images", color: "var(--statistics-selection-color)" },
  images: { label: "Images and shared layers", color: "var(--color-chart-cpu)" },
  database: { label: "Database", color: "var(--color-success)" },
  other: { label: "Other Docker data", color: "var(--statistics-muted)" },
};

export function DiskUsageMeter({ usage }: { usage?: DiskUsage }) {
  if (!usage?.parts.length) return null;
  const segments = usage.parts.flatMap(part => {
    const appearance = diskParts[part.id];
    return appearance && part.bytes > 0 ? [{ ...appearance, id: part.id, value: part.bytes, formattedValue: gib(part.bytes) }] : [];
  });
  const total = segments.reduce((sum, segment) => sum + segment.value, 0);
  if (total === 0) return null;
  return (
    <div className="statistics-disk-composition">
      <p>Docker accounting · {gib(total)}</p>
      <SegmentedMeter label="Docker disk usage breakdown" segments={segments} />
      {usage.prepared_images && usage.prepared_images.count > 0 && usage.prepared_images.exclusive_bytes === undefined &&
        <p>Images and shared layers include prepared images.</p>}
    </div>
  );
}
