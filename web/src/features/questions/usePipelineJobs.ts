import { useCallback, useState } from "react";
import { api, type MergeQuestion, type PipelineJobs } from "../../api";
import { isAuthInterruption } from "../auth/authOutcome";
import { useProtectedRead } from "../auth/useProtectedRead";

export type PipelineRead = { jobs?: PipelineJobs; failed: boolean; retry: () => void };

/** The jobs and findings behind the card's pipeline. They are read from GitLab
 * once the card is near; the card itself does not need them. */
export function usePipelineJobs({ conversation_id, number, merge }: MergeQuestion, wanted: boolean): PipelineRead {
  const pipeline = merge.pipeline?.id;
  const [read, setRead] = useState<{ pipeline: number; jobs?: PipelineJobs }>();
  const shown = read?.pipeline === pipeline ? read : undefined;
  const missing = wanted && pipeline !== undefined && !shown;
  useProtectedRead(() => {
    if (!missing) return;
    const request = new AbortController();
    api.mergeRequestPipeline(conversation_id, number, request.signal)
      .then(jobs => { if (!request.signal.aborted) setRead({ pipeline, jobs }); })
      .catch(reason => { if (!request.signal.aborted && !isAuthInterruption(reason)) setRead({ pipeline }); });
    return () => request.abort();
  }, [missing, conversation_id, number, pipeline]);
  const retry = useCallback(() => setRead(undefined), []);
  return { jobs: shown?.jobs, failed: shown !== undefined && !shown.jobs, retry };
}
