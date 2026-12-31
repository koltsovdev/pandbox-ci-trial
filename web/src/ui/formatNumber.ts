const numberFormat = new Intl.NumberFormat("en-US", { maximumFractionDigits: 1 });
const binaryUnits = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];

export function formatNumber(value: number) {
  return numberFormat.format(value);
}

/** A short token count: "950", "66k", "1.2M". */
export function compactNumber(value: number) {
  if (value < 1000) return formatNumber(Math.round(value));
  return value < 999_500 ? `${Math.round(value / 1000)}k` : `${formatNumber(value / 1_000_000)}M`;
}

/** A count with its noun, "1 sandbox" or "2 sandboxes". */
export function formatCount(value: number, one: string, many = one + "s") {
  return `${value} ${value === 1 ? one : many}`;
}

export function binarySize(bytes: number) {
  let magnitude = 0;
  while (bytes >= 1024 && magnitude < binaryUnits.length - 1) {
    bytes /= 1024;
    magnitude++;
  }
  return `${formatNumber(bytes)} ${binaryUnits[magnitude]}`;
}
