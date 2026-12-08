import { IconBrandGithub, IconBrandGitlab } from "@tabler/icons-react";
import type { IntegrationStatus, RepositorySource } from "../../api";

export const repositorySourceName = (source: RepositorySource) =>
  source === "github" ? "GitHub" : "GitLab";

// A repository's source shown as an icon. Inside an option the icon is
// decorative and the option carries the source as its description, so the
// option's accessible name stays the repository path. A standalone icon
// (the selected repository) is labelled with the source name.
export function RepositorySourceIcon({
  source,
  labelled = false,
}: {
  source: RepositorySource;
  labelled?: boolean;
}) {
  const name = repositorySourceName(source);
  const Icon = source === "github" ? IconBrandGithub : IconBrandGitlab;
  return (
    <span
      className="repository-source"
      data-source={source}
      title={name}
      {...(labelled
        ? { role: "img", "aria-label": name }
        : { "aria-hidden": true })}
    >
      <Icon size={14} stroke={1.75} aria-hidden="true" />
    </span>
  );
}

export const sourceConnected = (
  integrations: Pick<IntegrationStatus, "gitlab" | "github">,
  source: RepositorySource,
) => (source === "github" ? integrations.github === true : integrations.gitlab);

export const anySourceConnected = (
  integrations: Pick<IntegrationStatus, "gitlab" | "github">,
) => integrations.gitlab || integrations.github === true;

export const incompleteSourcesText = (sources: RepositorySource[] = []) =>
  sources.map(
    (source) => `${repositorySourceName(source)} repository results may be incomplete.`,
  );
