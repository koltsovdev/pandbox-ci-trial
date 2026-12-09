import {catalogFixture} from "./catalogFixture.test-utils";
// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { useState } from "react";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MantineProvider } from "@mantine/core";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type Component, type EnvironmentProfile } from "../../api";
import { NewSandboxDialog } from "./NewSandboxDialog";
import { ProfileEditor, startEditor } from "./ProfileEditor";
import { saveAccepted } from "./preferences";

const scrollIntoView = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "scrollIntoView");
const resolution = {
  workspace_image: "image",
  environment_fingerprint: "same",
  valid_until: "2099-01-01T00:00:00Z",
  tools: [{ id: "codex", version: "0.157.0" }],
  services: [],
};
const base: EnvironmentProfile = {
  id: "default", name: "Default", revision: 1, status: "ready",
  definition: { tools: [{ id: "codex", selector: { kind: "latest" } }], services: [] },
  desired: resolution, ready: resolution,
};
const custom: EnvironmentProfile = {
  ...base, id: "custom", name: "Plain Go",
  definition: { tools: [{ id: "go", selector: { kind: "exact", version: "1.19.13" } }], services: [] },
};
const go: Component = {
  kind: "tools", short: "go", name: "Go", description: "Go programming language",
  purpose: "Available in the terminal", symbol: "GO",
};
function StatefulEditor({ profile }: { profile: EnvironmentProfile }) {
  const [editor, setEditor] = useState(startEditor(profile));
  return <ProfileEditor editor={editor} onChange={setEditor} onSave={() => {}}
    saving={false} current={profile} onReload={() => {}} />;
}
function hiddenResultsDoNotAcceptKeys(label: string) {
  const input = screen.getByRole("combobox", { name: label });
  for (const key of ["ArrowDown", "ArrowUp", "Enter"]) fireEvent.keyDown(input, { key });
  expect(input).not.toHaveAttribute("aria-activedescendant");
}
beforeEach(() => {
  Object.defineProperty(HTMLElement.prototype, "scrollIntoView", { configurable: true, value: vi.fn() });
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({
    matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn(),
  }));
  vi.spyOn(api,'recentRepositories').mockResolvedValue({repositories:[]});
  vi.spyOn(api, "environmentProfiles").mockResolvedValue({
    profiles: [base, custom], server_time: new Date().toISOString(),
  });
  vi.spyOn(api, "repositories").mockResolvedValue({ repositories: [], next_page: null });
  vi.spyOn(api, "componentVersions").mockResolvedValue({catalog_revision:1,saved_release_count:0,complete:true,fresh:true,retry_after_ms:2000,server_time:new Date().toISOString(),published_at:new Date().toISOString(),latest:null,refresh:{phase:"idle" as const,generation:1,attempts:1},
    versions: [], latest_version: "1.26.2", next_page: null,
  });
});
afterEach(() => {
  cleanup(); localStorage.clear(); vi.restoreAllMocks(); vi.unstubAllGlobals();
  if (scrollIntoView) Object.defineProperty(HTMLElement.prototype, "scrollIntoView", scrollIntoView);
  else Reflect.deleteProperty(HTMLElement.prototype, "scrollIntoView");
});

it.each([false, true])("restores the accepted Codex draft after cancelling a non-Codex profile (full access: %s)", async (fullAccess) => {
  saveAccepted("reviewer", {
    repository: "", launch: "codex", profile: { id: "default", revision: 1 }, agentFullAccess: fullAccess,
  });
  const props = {
    ownerID: "reviewer",
    integrations: { gitlab: false, codex_connection: {can_launch: true,
      state: "connected" as const, generation: "g", revision: 1,
      fresh_for_ms: 120000, client_observed_at: performance.now(),
    } },
    onCancel: vi.fn(), onCreate: vi.fn(),
  };
  const view = render(<MantineProvider><NewSandboxDialog {...props} opened /></MantineProvider>);
  await screen.findByRole("radio", { name: "Plain Go" });
  expect(screen.getByRole("radio", { name: "Harness" })).toBeChecked();
  fireEvent.click(screen.getByRole("radio", { name: "Plain Go" }));
  expect(screen.getByRole("radio", { name: "Terminal" })).not.toBeChecked();
  view.rerender(<MantineProvider><NewSandboxDialog {...props} opened={false} /></MantineProvider>);
  view.rerender(<MantineProvider><NewSandboxDialog {...props} opened /></MantineProvider>);
  await waitFor(() => expect(screen.getByRole("radio", { name: "Default" })).toBeChecked());
  expect(screen.getByRole("radio", { name: "Harness" })).toBeChecked();
  expect(screen.getByRole("radio", { name: fullAccess ? "Full access" : "Standard" })).toBeChecked();
});

it.each([false, true])("reopening a saved profile that lost Codex requires an explicit Terminal choice (full access: %s)", async (fullAccess) => {
  saveAccepted("reviewer", {
    repository: "", launch: "codex", profile: { id: "custom", revision: 1 }, agentFullAccess: fullAccess,
  });
  const currentResolution = { ...resolution, tools: [{ id: "go", version: "1.19.13" }] };
  const current = { ...custom, revision: 2, ready: currentResolution, desired: currentResolution };
  vi.mocked(api.environmentProfiles).mockResolvedValue({
    profiles: [base, current], server_time: new Date().toISOString(),
  });
  const props = {
    ownerID: "reviewer",
    integrations: { gitlab: false, codex_connection: {can_launch: true,
      state: "connected" as const, generation: "g", revision: 1,
      fresh_for_ms: 120000, client_observed_at: performance.now(),
    } },
    onCancel: vi.fn(), onCreate: vi.fn(),
  };
  const view = render(<MantineProvider><NewSandboxDialog {...props} opened /></MantineProvider>);
  await waitFor(() => expect(screen.getByRole("radio", { name: "Plain Go" })).toBeChecked());
  expect(screen.getByRole("button", { name: "Create sandbox" })).toBeDisabled();
  for (let reopen = 0; reopen < 2; reopen++) {
    view.rerender(<MantineProvider><NewSandboxDialog {...props} opened={false} /></MantineProvider>);
    view.rerender(<MantineProvider><NewSandboxDialog {...props} opened /></MantineProvider>);
    await waitFor(() => expect(api.environmentProfiles).toHaveBeenCalledTimes(reopen + 2));
    expect(screen.getByRole("radio", { name: "Plain Go" })).toBeChecked();
    expect(screen.getByRole("button", { name: "Create sandbox" })).toBeDisabled();
    fireEvent.click(screen.getByRole("radio", { name: "Terminal" }));
    expect(screen.getByRole("radio", { name: "Harness" })).not.toBeChecked();
    expect(screen.getByRole("radio", { name: "Terminal" })).toBeChecked();
    expect(screen.getByRole("button", { name: "Create sandbox" })).toBeEnabled();
  }
  fireEvent.click(screen.getByRole("button", { name: "Create sandbox" }));
  expect(props.onCreate).toHaveBeenCalledWith({ draft: {
    repository: "", launch: "terminal", profile: { id: "custom", revision: 2 }, agentFullAccess: false,
  } });
});

it.each(["loading", "error"])("does not select hidden components during next-page %s", async (state) => {
  vi.spyOn(api, "components").mockImplementation(async (_q, page) => {
    if (page === 1) return { components: [go], next_page: 2, total_count: 21 };
    if (state === "error") throw new Error("503");
    return new Promise<never>(() => {});
  });
  render(<MantineProvider><StatefulEditor profile={base} /></MantineProvider>);
  fireEvent.click(screen.getByRole("button", { name: "+ Add component" }));
  await screen.findByRole("option", { name: "Go — Go programming language" });
  fireEvent.keyDown(screen.getByRole("combobox", { name: "Search components" }), { key: "ArrowDown" });
  fireEvent.click(screen.getByRole("button", { name: "Show more (20)" }));
  if (state === "error") await screen.findByText("The component catalog could not be loaded.");
  expect(screen.queryByRole("option")).toBeNull();
  hiddenResultsDoNotAcceptKeys("Search components");
  expect(screen.queryByRole("button", { name: "Version for Go: Latest" })).toBeNull();
  expect(screen.getByRole("combobox", { name: "Search components" })).toBeInTheDocument();
});

it.each(["loading", "error"])("keeps Exact after version next-page %s and keyboard input", async (state) => {
  vi.mocked(api.componentVersions).mockImplementation(async (_kind, _id, _q, page) => {
    if (page === 1) return {catalog_revision:1,saved_release_count:22,complete:true,fresh:true,retry_after_ms:2000,server_time:new Date().toISOString(),published_at:new Date().toISOString(),latest:null,refresh:{phase:"idle" as const,generation:1,attempts:1},
      versions: [{ version: "1.26.2" }, { version: "1.19.13" }],
      latest_version: "1.26.2", next_page: 2, total_count: 22,
    };
    if (state === "error") throw new Error("503");
    return new Promise<never>(() => {});
  });
  render(<MantineProvider><StatefulEditor profile={custom} /></MantineProvider>);
  fireEvent.click(screen.getByRole("button", { name: "Version for Go: 1.19.13" }));
  await screen.findByRole("option", { name: "Latest" });
  fireEvent.keyDown(screen.getByRole("combobox", { name: "Search versions for Go" }), { key: "ArrowDown" });
  fireEvent.click(screen.getByRole("button", { name: "Show more (20)" }));
  if (state === "error") await screen.findByText("Versions could not be loaded. Your selection is unchanged.");
  expect(screen.queryByRole("option")).toBeNull();
  hiddenResultsDoNotAcceptKeys("Search versions for Go");
  expect(screen.getByRole("button", { name: "Version for Go: 1.19.13" })).toBeInTheDocument();
  expect(screen.getByRole("combobox", { name: "Search versions for Go" })).toBeInTheDocument();
  if (state === "error") {
    vi.spyOn(api, "refreshComponentVersions").mockResolvedValue(catalogFixture({refresh:{phase:"queued",generation:2,attempts:0}}));
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    await screen.findByRole("option", { name: "1.26.2" });
    fireEvent.click(screen.getByRole("option", { name: "1.26.2" }));
    expect(screen.getByRole("button", { name: "Version for Go: 1.26.2" })).toBeInTheDocument();
  }
});

it("changing Mongo version preserves the mode changed while the picker was open", async () => {
  const mongo: EnvironmentProfile = {
    ...base, definition: { tools: [], services: [{
      id: "mongo", selector: { kind: "exact", version: "4.4.29" }, mongo_mode: "standalone",
    }] },
  };
  vi.mocked(api.componentVersions).mockResolvedValue({catalog_revision:1,saved_release_count:1,complete:true,fresh:true,retry_after_ms:2000,server_time:new Date().toISOString(),published_at:new Date().toISOString(),latest:null,refresh:{phase:"idle" as const,generation:1,attempts:1},
    versions: [{ version: "8.0.1" }], latest_version: "8.0.1", next_page: null, total_count: 1,
  });
  render(<MantineProvider><StatefulEditor profile={mongo} /></MantineProvider>);
  fireEvent.click(screen.getByRole("button", { name: "Settings for MongoDB" }));
  fireEvent.click(screen.getByRole("button", { name: "Version for MongoDB: 4.4.29" }));
  await screen.findByRole("option", { name: "8.0.1" });
  fireEvent.change(screen.getByRole("combobox", { name: "Mongo mode" }), { target: { value: "replica_set" } });
  fireEvent.click(screen.getByRole("option", { name: "8.0.1" }));
  expect(screen.getByRole("combobox", { name: "Mongo mode" })).toHaveValue("replica_set");
  expect(screen.getByRole("button", { name: "Version for MongoDB: 8.0.1" })).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Settings for MongoDB" })).toHaveTextContent("Replica set");
});
