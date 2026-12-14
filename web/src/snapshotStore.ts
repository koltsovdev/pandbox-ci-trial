/** A minimal external store for useSyncExternalStore. */
export class SnapshotStore<Snapshot extends object> {
  private listeners = new Set<() => void>();

  constructor(private snapshot: Snapshot) {}

  subscribe = (listener: () => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  getSnapshot = () => this.snapshot;

  protected update(patch: Partial<Snapshot>) {
    this.snapshot = { ...this.snapshot, ...patch };
    this.listeners.forEach((listener) => listener());
  }
}
