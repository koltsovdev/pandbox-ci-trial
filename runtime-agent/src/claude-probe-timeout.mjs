// Timing failures of the Claude artifact probe: a step missed its fixed window
// or a CLI call was killed by its timer. They are reported with a dedicated
// exit code so verification can classify them as temporary infrastructure
// failures instead of an incompatible Claude version.
export const PROBE_TIMEOUT_EXIT_CODE = 75;
export class ProbeTimeoutError extends Error {
  constructor(message) {
    super(message);
    this.name = "ProbeTimeoutError";
  }
}
