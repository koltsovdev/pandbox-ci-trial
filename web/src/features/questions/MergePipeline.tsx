import { Fragment } from "react";
import type { MergeQuestion, PipelineJob, PipelineJobs } from "../../api";
import { Button } from "../../ui/Button";
import { DateTime } from "../../ui/DateTime";
import { formatCount } from "../../ui/formatNumber";
import { ChevronDownIcon } from "../../WorkspaceIcons";
import { isSmallWindow } from "./cardFit";
import { jobKind, jobTime, type JobKind, type MergeLabels } from "./mergeDecision";
import type { PipelineRead } from "./usePipelineJobs";
import { SelectableButton } from "./SelectableButton";

const signs: Record<JobKind, string> = { passed: "✓", failed: "✕", optional: "!", manual: "▶", other: "–" };
const minutes = (seconds: number) => `${Math.max(1, Math.round(seconds / 60))} min`;

/** The line of the card about its checks; it opens their jobs. */
export function PipelineLine({ labels, pipeline, open, onToggle }: { labels: MergeLabels; pipeline: MergeQuestion["merge"]["pipeline"]; open: boolean; onToggle: () => void }) {
  if (!pipeline) return <span>No {labels.checks.toLowerCase()}</span>;
  const failed = pipeline.optional_failed ?? 0;
  const manual = pipeline.status === "manual";
  const kind = manual && labels.waitsForApproval ? "manual" : failed ? "optional" : "passed";
  return <button type="button" className="merge-checks" data-kind={kind} aria-expanded={open} onClick={onToggle}>
    <span aria-hidden="true">{signs[kind]}</span>
    {manual ? labels.manual : labels.passed}{failed ? `, ${failed} optional failed` : ""}{pipeline.seconds ? ` · ${minutes(pipeline.seconds)}` : ""}
    <ChevronDownIcon aria-hidden="true" size={14} />
  </button>;
}

export function PipelineNote({ labels, read }: { labels: MergeLabels; read: PipelineRead }) {
  return read.failed ? <p className="merge-note" role="alert">
    Could not read the {labels.checks.toLowerCase()} <Button variant="link" onClick={read.retry}>Retry</Button>
  </p> : <p className="merge-note" role="status">Loading…</p>;
}

function JobNote({ job, kind, findings }: { job: PipelineJob; kind: JobKind; findings: number }) {
  const found = findings ? ` · ${formatCount(findings, "finding")}` : "";
  switch (kind) {
    case "optional": return <small>failed, optional{found}</small>;
    case "failed": return <small>failed{found}</small>;
    case "passed": return job.runs > 1 ? <small>passed on run {job.runs}</small> : null;
    default: return null;
  }
}

/** A long name breaks between its parts. */
function JobName({ name }: { name: string }) {
  return name.split(/([:/_-])/).map((part, index) => <Fragment key={index}>{part}{index % 2 === 1 && <wbr />}</Fragment>);
}

export const findingCount = ({ code_quality: report }: PipelineJob) => report ? report.findings.length + report.more : 0;

function Job({ job, onFindings }: { job: PipelineJob; onFindings: (job: string) => void }) {
  const kind = jobKind(job);
  const findings = findingCount(job);
  const content = <>
    <b aria-hidden="true">{signs[kind]}</b>
    <span><JobName name={job.name} /><JobNote job={job} kind={kind} findings={findings} /></span>
    <span className="merge-job-time">{kind === "manual" ? "manual" : kind === "other" ? job.status.replaceAll("_", " ") : jobTime(job.seconds)}</span>
  </>;
  // The reason of the failure is on the card already.
  return findings ? <SelectableButton className="merge-job" data-kind={kind} onClick={() => onFindings(job.name)}>{content}</SelectableButton>
    : <a draggable={false} className="merge-job" data-kind={kind} href={job.url} target="_blank" rel="noreferrer">{content}</a>;
}

const worst: readonly JobKind[] = ["failed", "optional"];

function Stages({ jobs, waitsForApproval, onFindings }: { jobs: readonly PipelineJob[]; waitsForApproval: boolean; onFindings: (job: string) => void }) {
  const small = isSmallWindow();
  return <div className="merge-stages">
    {[...new Set(jobs.map(job => job.stage))].map(name => {
      const own = jobs.filter(job => job.stage === name);
      const problem = worst.find(kind => own.some(job => jobKind(job) === kind));
      const kind = problem ?? (waitsForApproval && own.some(job => job.status === "manual") ? "manual" : "passed");
      // A phone shows a stage without problems as one line.
      return <details key={name} open={!small || Boolean(problem)}>
        <summary data-kind={kind} tabIndex={small ? undefined : -1} onClick={small ? undefined : event => event.preventDefault()}>
          <b aria-hidden="true">{signs[kind]}</b>{name}<small>{formatCount(own.length, "job")}</small>
          <ChevronDownIcon aria-hidden="true" size={14} />
        </summary>
        {own.map(job => <Job key={`${job.name}:${job.url}`} job={job} onFindings={onFindings} />)}
      </details>;
    })}
  </div>;
}

function counted(jobs: readonly PipelineJob[], kind: JobKind) {
  return jobs.filter(job => jobKind(job) === kind).length;
}

/** The pipeline of the card, stage by stage. */
export function MergePipeline({ labels, pipeline, read, onFindings }: {
  labels: MergeLabels; pipeline: NonNullable<MergeQuestion["merge"]["pipeline"]>; read: PipelineRead; onFindings: (job: string) => void;
}) {
  const list: PipelineJobs | undefined = read.jobs;
  const jobs = list?.jobs ?? [];
  const optional = counted(jobs, "optional"), failed = counted(jobs, "failed"), manual = counted(jobs, "manual");
  return <section className="merge-pipeline" aria-label={labels.checks}>
    <header>
      {list && <span><b>{counted(jobs, "passed")}</b> passed</span>}
      {failed > 0 && <span data-kind="failed"><b>{failed}</b> failed</span>}
      {optional > 0 && <span data-kind="optional"><b>{optional}</b> optional failed</span>}
      {manual > 0 && <span><b>{manual}</b> manual</span>}
      <span>{minutes(pipeline.seconds)}{pipeline.finished_at && <>, finished <DateTime value={pipeline.finished_at} style="time" showZone={false} seconds={false} /></>}</span>
      <a href={pipeline.url} target="_blank" rel="noreferrer">{labels.link(pipeline.id)} <span aria-hidden="true">↗</span></a>
    </header>
    {list ? <Stages jobs={jobs} waitsForApproval={labels.waitsForApproval} onFindings={onFindings} /> : <PipelineNote labels={labels} read={read} />}
    {list?.more && <p className="merge-note">{labels.more}</p>}
  </section>;
}
