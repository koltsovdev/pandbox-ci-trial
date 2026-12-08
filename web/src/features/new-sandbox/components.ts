import type {
  Component,
  ComponentKind,
  EnvironmentDefinition,
  EnvironmentSelector,
} from "../../api";
import { AGENTS, isAgentKind } from "../../agents";
export type Choice = {
  id: string;
  selector: EnvironmentSelector;
  mongo_mode?: "standalone" | "replica_set";
};
export type OrderedComponent = {
  kind: ComponentKind;
  choice: Choice;
  key: string;
};
export function components(
  definition: EnvironmentDefinition,
): OrderedComponent[] {
  const items: OrderedComponent[] = [
    ...definition.tools.map((choice) => ({
      kind: "tools" as const,
      choice,
      key: "tools:" + choice.id,
    })),
    ...definition.services.map((choice) => ({
      kind: "services" as const,
      choice,
      key: "services:" + choice.id,
    })),
    ...(definition.browser
      ? [
          {
            kind: "browser" as const,
            choice: definition.browser,
            key: "browser:" + definition.browser.id,
          },
        ]
      : []),
  ];
  const order = definition.componentOrder ?? items.map((item) => item.key);
  const index = (key: string) =>
    order.includes(key) ? order.indexOf(key) : order.length;
  return items.sort((a, b) => index(a.key) - index(b.key));
}
const known: Record<string, Partial<Component>> = {
  "tools:codex": {
    name: "Codex",
    symbol: "CX",
    description: "Coding agent for your terminal",
  },
  "tools:gitlab-cli": {
    name: "GitLab CLI",
    symbol: "GL",
    description: "Work with GitLab from the terminal",
  },
  "tools:github-cli": {
    name: "GitHub CLI",
    symbol: "GH",
    description: "Work with GitHub from the terminal",
  },
  "tools:go": {
    name: "Go",
    symbol: "GO",
    description: "Go programming language",
  },
  "tools:node": {
    name: "Node.js",
    symbol: "JS",
    description: "JavaScript runtime",
  },
  "tools:python": {
    name: "Python",
    symbol: "Py",
    description: "Python programming language",
  },
  "tools:ruby": {
    name: "Ruby",
    symbol: "Rb",
    description: "Ruby programming language",
  },
  "tools:rust": { name: "Rust", symbol: "Rs", description: "Rust toolchain" },
  "tools:java": {
    name: "Java",
    symbol: "Ja",
    description: "Java development kit",
  },
  "tools:bun": {
    name: "Bun",
    symbol: "Bn",
    description: "JavaScript runtime and package manager",
  },
  "tools:deno": {
    name: "Deno",
    symbol: "Dn",
    description: "JavaScript and TypeScript runtime",
  },
  "tools:psql": {
    name: "psql",
    symbol: "PG",
    description: "PostgreSQL client · connect to a database from the terminal",
  },
  "services:postgres": {
    name: "PostgreSQL",
    symbol: "PG",
    description: "Database server · starts with your sandbox",
    purpose: "Starts with your sandbox",
  },
  "services:mongo": {
    name: "MongoDB",
    symbol: "MG",
    description: "Database server · standalone or replica set",
    purpose: "Starts with your sandbox",
  },
  "services:redis": {
    name: "Redis",
    symbol: "RD",
    description: "In-memory database · starts with your sandbox",
    purpose: "Starts with your sandbox",
  },
  "browser:playwright-chromium": {
    name: "Chromium + Playwright",
    symbol: "PW",
    description: "Playwright CLI and Chromium. Install project dependencies from its lockfile.",
    purpose: "Browser automation with Chromium",
  },
};
export function metadata(
  id: string,
  kind: ComponentKind,
  catalog: Component[] = [],
): Component {
  return {
    kind,
    short: id,
    name: id,
    symbol: id.slice(0, 2).toUpperCase(),
    description: "",
    purpose: "Available in the terminal",
    ...catalog.find((item) => item.short === id && item.kind === kind),
    ...known[
      kind +
        ":" +
        (kind === "tools" && (id === "postgres" || id === "postgresql")
          ? "psql"
          : id)
    ],
  };
}
export function profileComponentName(component: Component) {
  return component.kind === "tools" && isAgentKind(component.short)
    ? AGENTS[component.short].label : component.name;
}
export const composition = (definition: EnvironmentDefinition) =>
  components(definition)
    .map(({ choice, kind }) => profileComponentName(metadata(choice.id, kind)))
    .join(" · ") || "Empty environment";
export const selectionLabel = (choice: Choice) =>
  choice.selector.kind === "latest" ? "Latest" : choice.selector.version;
export function changeComponent(
  definition: EnvironmentDefinition,
  kind: ComponentKind,
  choice: Choice | null,
  id: string,
): EnvironmentDefinition {
  const next = structuredClone(definition);
  const key = kind + ":" + id;
  next.componentOrder = components(definition)
    .map((item) => item.key)
    .filter((item) => item !== key || choice);
  if (choice && !next.componentOrder.includes(key))
    next.componentOrder.push(key);
  if (kind === "tools")
    next.tools = [
      ...next.tools.filter((item) => item.id !== id),
      ...(choice ? [choice] : []),
    ];
  else if (kind === "services")
    next.services = [
      ...next.services.filter((item) => item.id !== id),
      ...(choice ? [choice as EnvironmentDefinition["services"][number]] : []),
    ];
  else
    next.browser = choice
      ? (choice as EnvironmentDefinition["browser"])
      : undefined;
  return next;
}
