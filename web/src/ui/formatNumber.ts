const numberFormat = new Intl.NumberFormat("en-US", { maximumFractionDigits: 1 });
const binaryUnits = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];

export function formatNumber(value: number) {
  return numberFormat.format(value);
}

export function binarySize(bytes: number) {
  let magnitude = 0;
  while (bytes >= 1024 && magnitude < binaryUnits.length - 1) {
    bytes /= 1024;
    magnitude++;
  }
  return `${formatNumber(bytes)} ${binaryUnits[magnitude]}`;
}
