import type { ComponentVersions } from "../../api";
export function catalogFixture(overrides: Partial<ComponentVersions> = {}): ComponentVersions {
  return {
    versions: [], latest_version: null, next_page: null, catalog_revision: 0, saved_release_count: 0,
    complete: false, fresh: false, retry_after_ms: 2000,
    server_time: new Date().toISOString(), published_at: null, latest: null,
    refresh: {phase:"idle",generation:0,attempts:0}, ...overrides,
  };
}
