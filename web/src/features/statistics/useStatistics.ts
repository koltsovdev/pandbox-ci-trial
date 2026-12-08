import { useEffect, useState } from "react";
import type { WorkspaceCoordinator } from "../../workspaceStream";
import type { Statistics, StatisticsRange, StorageView } from "./types";

export function useStatistics(workspace: WorkspaceCoordinator | undefined, range: StatisticsRange, sandbox?: string) {
  const [active, setActive] = useState<{ data: Statistics; range: StatisticsRange; sandbox?: string; receivedAt: number }>();
  const [storage, setStorage] = useState<StorageView>();
  const [readFailed, setReadFailed] = useState(false);

  useEffect(() => workspace?.subscribeStatistics(range, sandbox, update => {
    setReadFailed(Boolean(update.readFailed));
    if (update.storage) {
      const view = update.storage;
      setStorage(current => olderStorage(view, current) ? current : view);
    }
    if (update.data) {
      setActive({ data: update.data, range, sandbox, receivedAt: performance.now() });
    }
  }), [workspace, range, sandbox]);

  return {
    latest: active?.data,
    receivedAt: active?.receivedAt,
    history: active?.range === range && active.sandbox === sandbox ? active.data : undefined,
    storage,
    readFailed,
    setStorage: (response: StorageView) => setStorage(current => {
      const revision = response.refresh.requested_revision ?? 0;
      if (olderStorage(response, current) || current?.refresh.state === "measuring" &&
        current.refresh.requested_revision === revision && response.refresh.state === "queued") return current;
      return response;
    }),
  };
}

function olderStorage(view: StorageView, current?: StorageView) {
  return (view.refresh.requested_revision ?? 0) < (current?.refresh.requested_revision ?? 0) ||
    (view.refresh.completed_revision ?? 0) < (current?.refresh.completed_revision ?? 0);
}
