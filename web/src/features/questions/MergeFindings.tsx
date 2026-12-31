import { useLayoutEffect, useState, type RefObject } from "react";
import type { Finding, MergeQuestion, PipelineJob } from "../../api";
import { formatCount } from "../../ui/formatNumber";
import { ChevronDownIcon } from "../../WorkspaceIcons";
import { isSmallWindow } from "./cardFit";
import { readFinding, type MergeLabels } from "./mergeDecision";
import { findingCount, MergePipeline, PipelineNote } from "./MergePipeline";
import type { PipelineRead } from "./usePipelineJobs";
import { SelectableButton } from "./SelectableButton";

/** GitLab's severities, the worst first, and their marks. */
const levels = new Map([["blocker", "P0"], ["critical", "P1"], ["major", "P2"], ["minor", "P3"], ["info", "Info"]]);
const markOf = (severity: string) => levels.get(severity) ?? "Info";

/** So many findings are seen before the list is opened. */
const firstShown = 3, firstOnPhone = 2;

/** What the user opened in the findings of a job: the whole list, or some rows. */
type OpenList = { all: boolean; rows: readonly number[] };
export type OpenFindings = Readonly<Record<string, OpenList>>;

function Details({ finding, sections }: { finding: Finding; sections: ReturnType<typeof readFinding>["sections"] }) {
  const place = finding.line ? `${finding.path}:${finding.line}` : finding.path;
  return <div className="merge-finding-details">
    {finding.path && (finding.url ? <a href={finding.url} target="_blank" rel="noreferrer">{place} <span aria-hidden="true">↗</span></a> : <span>{place}</span>)}
    {sections.map(({ name, text }, index) => <section key={index} data-evidence={name === "Evidence" || undefined}>
      {name && <h3>{name}</h3>}
      <p dir="auto">{text}</p>
    </section>)}
  </div>;
}

function Row({ finding, open, onToggle }: { finding: Finding; open: boolean; onToggle: () => void }) {
  const { title, sections } = readFinding(finding.description);
  const mark = markOf(finding.severity);
  return <li>
    <SelectableButton className="merge-finding" data-level={mark} aria-expanded={open} onClick={onToggle}>
      <b>{mark}</b><span dir="auto">{title}</span><ChevronDownIcon aria-hidden="true" size={14} />
    </SelectableButton>
    {open && <Details finding={finding} sections={sections} />}
  </li>;
}

/** What a failed job reports about the code. `open` is absent while nothing is opened. */
function MergeFindings({ site, job, open, onOpen }: { site: string; job: PipelineJob; open?: OpenList; onOpen: (open?: OpenList) => void }) {
  const report = job.code_quality;
  if (!report) return null;
  const link = <a href={job.url} target="_blank" rel="noreferrer">{site} <span aria-hidden="true">↗</span></a>;
  if (report.unreadable) return <section className="merge-findings" data-job={job.name}>
    <header><span>The findings of {job.name} could not be read</span>{link}</header>
  </section>;
  const { findings, more } = report;
  if (!findings.length) return null;
  const first = isSmallWindow() ? firstOnPhone : firstShown;
  const { all, rows }: OpenList = open ?? { all: false, rows: [] };
  const shown = all ? findings : findings.slice(0, first);
  const change = (next: OpenList) => onOpen(next.all || next.rows.length ? next : undefined);
  const toggle = (index: number) => change({ all, rows: rows.includes(index) ? rows.filter(other => other !== index) : [...rows, index] });
  return <section className="merge-findings" data-job={job.name}>
    <header>
      <span>{formatCount(findingCount(job), "finding")} in {job.name}</span>
      {[...levels].map(([severity, mark]) => {
        const count = findings.filter(finding => finding.severity === severity).length;
        return count > 0 && <i key={severity} data-level={mark}>{count} {severity}</i>;
      })}
    </header>
    <ul>{shown.map((finding, index) => <Row key={index} finding={finding} open={rows.includes(index)} onToggle={() => toggle(index)} />)}</ul>
    {findings.length > first && <button type="button" className="merge-findings-more" aria-expanded={all}
      onClick={() => change(all ? { all: false, rows: rows.filter(index => index < first) } : { all: true, rows })}>{all ? "Collapse" : `${findingCount(job) - first} more`}</button>}
    {(all || findings.length <= first) && more > 0 && <p className="merge-note">{more} more in {link}</p>}
  </section>;
}

/** Pixels left above the findings the pipeline leads to. */
const gapAbove = 8;

/** Run after the card has applied its expanded width. */
export function useFindingTarget(body: RefObject<HTMLDivElement | null>) {
  // A failed job of the pipeline leads to its findings below.
  const [wanted, setWanted] = useState<string>();
  useLayoutEffect(() => {
    const pane = body.current;
    if (!wanted || !pane) return;
    const section = Array.from(pane.querySelectorAll<HTMLElement>("[data-job]")).find(part => part.dataset.job === wanted);
    if (section) pane.scrollTop = section.offsetTop - pane.offsetTop - gapAbove;
    setWanted(undefined);
  }, [wanted, body]);
  return setWanted;
}

export function MergeReports({ labels, pipeline, expanded, read, findings, onChange, onTarget }: {
  labels: MergeLabels; pipeline: MergeQuestion["merge"]["pipeline"]; expanded: boolean; read: PipelineRead;
  findings: OpenFindings; onChange: (next: OpenFindings) => void; onTarget: (job: string) => void;
}) {
  const reports = read.jobs?.jobs.filter(job => job.code_quality) ?? [];
  const openFindings = (job: string, open?: OpenList) => {
    const { [job]: _, ...others } = findings;
    onChange(open ? { ...others, [job]: open } : others);
  };
  return <>
    {expanded && pipeline && <MergePipeline labels={labels} pipeline={pipeline} read={read}
      onFindings={job => { openFindings(job, { all: true, rows: findings[job]?.rows ?? [] }); onTarget(job); }} />}
    {/* Only a failed job has findings. */}
    {!expanded && !read.jobs && Boolean(pipeline?.optional_failed) && <PipelineNote labels={labels} read={read} />}
    {reports.map(job => <MergeFindings site={labels.site} key={job.name} job={job} open={findings[job.name]} onOpen={open => openFindings(job.name, open)} />)}
  </>;
}
