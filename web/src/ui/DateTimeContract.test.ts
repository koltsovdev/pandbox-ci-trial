import { expect, it } from "vitest";

const sources = import.meta.glob<string>(
  ["../**/*.{ts,tsx}", "!../**/*.test*", "!./DateTime.tsx"],
  { eager: true, query: "?raw", import: "default" },
);

it("routes calendar dates through DateTime while allowing wire timestamps and number formatting", () => {
  const adHocDate = /\bIntl\.DateTimeFormat\s*\(|\.toLocale(?:Date|Time)String\s*\(|\bnew Date\s*\([^\n;]*\)\.toLocaleString\s*\(|\bmeasuredAt\.toLocaleString\s*\(|\.toISOString\s*\(\s*\)\.(?:slice|split|substring)\s*\(|<time\b/;
  const violations: string[] = [];
  for (const [path, source] of Object.entries(sources)) {
    const match = adHocDate.exec(source);
    if (match) violations.push(`${path}: ${match[0]}`);
  }
  expect(violations).toEqual([]);
});
