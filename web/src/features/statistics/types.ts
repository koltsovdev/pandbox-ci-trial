export const statisticsRanges = ["1h", "6h", "24h", "7d", "30d"] as const;
export type StatisticsRange = typeof statisticsRanges[number];

export const rangeMilliseconds: Record<StatisticsRange, number> = {
  "1h": 3_600_000,
  "6h": 21_600_000,
  "24h": 86_400_000,
  "7d": 604_800_000,
  "30d": 2_592_000_000,
};

export interface StatisticsSeries<T> {
  state: "live" | "stale" | "unavailable";
  last_good_at?: string;
  cadence_seconds: number;
  step_seconds: number;
  points: T[];
}

export interface ComputePoint {
  captured_at: string;
  cpu_percent: number | null;
  cpus: number;
  memory_bytes: number | null;
  memory_total_bytes: number;
  sandbox_vcpu?: number;
  sandbox_memory_bytes?: number;
  cpu_coverage?: MetricCoverage;
  memory_coverage?: MetricCoverage;
  sandbox_cpu_coverage?: MetricCoverage;
  sandbox_memory_coverage?: MetricCoverage;
  inventory_at?: string;
  manager_generation?: number;
  collector_shutdown?: boolean;
  unusable?: boolean;
  sandbox_unusable?: boolean;
}

export interface MetricCoverage {
  known: number;
  expected: number;
  age_seconds?: number;
  oldest_observed_at?: string;
  latest_observed_at?: string;
}

export interface FilesystemUsage {
  used_bytes: number;
  total_bytes: number;
  available_bytes: number;
}

export interface AttributedUsage {
  bytes?: number;
  unknown_objects: number;
}

export interface DiskPoint {
  captured_at: string;
  filesystem?: FilesystemUsage;
  sandbox?: AttributedUsage;
}

export interface SandboxReading {
  id: string;
  compute?: {
    vcpu: number | null;
    memory_bytes: number | null;
    cpu_coverage?: MetricCoverage;
    memory_coverage?: MetricCoverage;
    uptime_seconds: number;
  };
  disk?: AttributedUsage;
}

export interface Statistics {
  from: string;
  to: string;
  compute: StatisticsSeries<ComputePoint>;
  filesystem: StatisticsSeries<DiskPoint>;
  sandbox_disk: StatisticsSeries<DiskPoint>;
  current_compute?: ComputePoint;
  current_disk?: FilesystemUsage;
  sandboxes: SandboxReading[];
  shared_disk: AttributedUsage;
  unknown_disk_objects: number;
}

export interface StorageMeasurement {
  id: string;
  state: "measured" | "partial" | "not_measured" | "not_stored";
  bytes?: number;
  count?: number;
}

export interface PreparedImageUsage {
  count: number;
  largest_bytes?: number;
  exclusive_bytes?: number;
}

export interface DiskUsage {
  parts: { id: string; bytes: number }[];
  prepared_images?: PreparedImageUsage;
}

export interface StorageView {
  breakdown?: {
    revision: number;
    observed_at: string;
    usage?: DiskUsage;
    categories: (StorageMeasurement & { items?: (StorageMeasurement & { detail?: boolean })[] })[];
  };
  breakdown_stale?: boolean;
  refresh: {
    pending: boolean;
    state?: "queued" | "measuring";
    reason?: string;
    requested_at?: string;
    not_before?: string;
    requested_revision?: number;
    completed_revision?: number;
    last_failure?: { at: string; reason: string };
  };
}

export interface StatisticsUpdate {
  data?: Statistics;
  storage?: StorageView;
  readFailed?: boolean;
}
