import "./SegmentedMeter.css";

export type MeterSegment = {
  id: string;
  label: string;
  value: number;
  formattedValue: string;
  color: string;
};

export function SegmentedMeter({ label, segments }: { label: string; segments: readonly MeterSegment[] }) {
  return (
    <div className="ui-segmented-meter">
      <div className="ui-segmented-meter-bar" aria-hidden="true">
        {segments.map(segment => <span key={segment.id} style={{ flexGrow: segment.value, background: segment.color }} />)}
      </div>
      <ul className="ui-segmented-meter-legend" aria-label={label}>
        {segments.map(segment => (
          <li key={segment.id}>
            <span aria-hidden="true" style={{ background: segment.color }} />
            {segment.label} <strong>{segment.formattedValue}</strong>
          </li>
        ))}
      </ul>
    </div>
  );
}
