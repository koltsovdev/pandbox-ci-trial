import { vi } from "vitest";

let virtualTime = 0;

// Exercise the production visibility flush after its real monotonic budget.
// Other application timers remain real so auth and request ordering are tested.
export async function flushDiagnosticBatch() {
  for (let turn = 0; turn < 30; turn++) await Promise.resolve();
  await new Promise<void>((resolve) => setTimeout(resolve, 0));
  virtualTime = Math.max(virtualTime, performance.now()) + 60001;
  const clock = vi.spyOn(performance, "now").mockReturnValue(virtualTime);
  const visibility = vi
    .spyOn(document, "visibilityState", "get")
    .mockReturnValue("hidden");
  try {
    document.dispatchEvent(new Event("visibilitychange"));
    for (let turn = 0; turn < 30; turn++) await Promise.resolve();
  } finally {
    visibility.mockRestore();
    clock.mockRestore();
  }
}
